// Copyright 2020 The Kube-burner Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package burner

import (
	"context"
	"fmt"
	"io"
	"math"
	"math/rand"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	"gopkg.in/yaml.v3"

	"maps"

	"github.com/kube-burner/kube-burner/v2/pkg/config"
	"github.com/kube-burner/kube-burner/v2/pkg/util"
	"github.com/kube-burner/kube-burner/v2/pkg/util/fileutils"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/utils/ptr"
)

var templatedGVKRegex = regexp.MustCompile(`(?m)^\s*(kind|apiVersion)\s*:.*\{\{`)

type churnDeletedObject struct {
	object *unstructured.Unstructured
	gvr    schema.GroupVersionResource
}

type objectGroupEntry struct {
	number  int
	objects []*object
}

// groupObjectsByNumber returns a map that groups objects by their group number
func (ex *JobExecutor) groupObjectsByNumber() []objectGroupEntry {
	groupMap := make(map[int][]*object)
	for _, obj := range ex.objects {
		n := obj.Group.ID
		groupMap[n] = append(groupMap[n], obj)
	}
	groups := make([]objectGroupEntry, 0, len(groupMap))
	for num, objs := range groupMap {
		groups = append(groups, objectGroupEntry{number: num, objects: objs})
	}
	sort.Slice(groups, func(i, j int) bool {
		return groups[i].number < groups[j].number
	})
	return groups
}

// getGroupLifecyclePauses returns the max pauseBeforeGC and pauseAfterGC across
// all objects in the group, and whether any object has gc enabled
func (ex *JobExecutor) getGroupLifecyclePauses(grp objectGroupEntry) (pauseBefore, pauseAfter time.Duration, hasGC bool) {
	for _, obj := range grp.objects {
		if obj.Group.GC {
			hasGC = true
		}
		if obj.Group.PauseBeforeGC > pauseBefore {
			pauseBefore = obj.Group.PauseBeforeGC
		}
		if obj.Group.PauseAfterGC > pauseAfter {
			pauseAfter = obj.Group.PauseAfterGC
		}
	}
	return
}

// gcGroupObjects deletes objects in the group that have group.gc=true
func (ex *JobExecutor) gcGroupObjects(ctx context.Context, grp objectGroupEntry) {
	selectorLabels := labels.Set{
		config.KubeBurnerLabelJob:   ex.Name,
		config.KubeBurnerLabelGroup: strconv.Itoa(grp.number),
		config.KubeBurnerLabelUUID:  ex.uuid,
	}
	if ex.runid != "" {
		selectorLabels[config.KubeBurnerLabelRunID] = ex.runid
	}
	labelSelector := selectorLabels.String()
	for _, obj := range grp.objects {
		if !obj.Group.GC {
			continue
		}
		if obj.namespaced {
			for ns, created := range ex.createdNamespaces {
				if !created {
					continue
				}
				CleanupNamespacedResourcesByLabel(ctx, *ex, obj, ns, labelSelector)
			}
			// Also clean up objects with a fixed namespace
			if obj.namespace != "" {
				CleanupNamespacedResourcesByLabel(ctx, *ex, obj, obj.namespace, labelSelector)
			}
		} else {
			CleanupClusterScopedResourcesByLabel(ctx, *ex, obj, labelSelector)
		}
	}
	// Wait for deletion to complete
	if ex.WaitForDeletion {
		for _, obj := range grp.objects {
			if !obj.Group.GC {
				continue
			}
			if obj.namespaced {
				for ns, created := range ex.createdNamespaces {
					if !created {
						continue
					}
					if err := waitForDeleteResourceInNamespace(ctx, *ex, obj, ns, labelSelector); err != nil {
						log.Errorf("Error waiting for %s deletion in %s: %v", obj.Kind, ns, err)
					}
				}
			}
		}
	}
}

// clusterScopedObjectCache holds pre-loaded cluster-scoped objects grouped by iteration
type clusterScopedObjectCache struct {
	obj              *object
	itemsByIteration map[int][]unstructured.Unstructured
}

// preloadClusterScopedObjects lists all cluster-scoped objects once and groups them by iteration.
// This avoids repeated List calls during each churn cycle.
func (ex *JobExecutor) preloadClusterScopedObjects(ctx context.Context) []clusterScopedObjectCache {
	caches := make([]clusterScopedObjectCache, 0)

	for _, obj := range ex.objects {
		if obj.namespaced {
			continue
		}

		labelSelector := fmt.Sprintf("%s=%s,%s=%s",
			config.KubeBurnerLabelJob, ex.Name,
			config.KubeBurnerLabelUUID, ex.uuid)

		resources, err := ex.dynamicClient.Resource(obj.gvr).List(ctx, metav1.ListOptions{LabelSelector: labelSelector})
		if err != nil {
			log.Errorf("Error listing cluster-scoped objects %s: %v", obj.ObjectTemplate, err)
			continue
		}

		// Group by job-iteration label (handles replicas automatically)
		itemsByIteration := make(map[int][]unstructured.Unstructured)
		for _, item := range resources.Items {
			iterLabel := item.GetLabels()[config.KubeBurnerLabelJobIteration]
			iter, _ := strconv.Atoi(iterLabel)
			itemsByIteration[iter] = append(itemsByIteration[iter], item)
		}

		caches = append(caches, clusterScopedObjectCache{
			obj:              obj,
			itemsByIteration: itemsByIteration,
		})
	}

	return caches
}

// deleteClusterScopedObjects marks cluster-scoped objects in the given iteration range
// with a deletion label, deletes them using CleanupClusterScopedResourcesByLabel,
// and returns the list of deleted objects for verification.
func (ex *JobExecutor) deleteClusterScopedObjects(ctx context.Context, caches []clusterScopedObjectCache, iterationStart, iterationEnd int) []churnDeletedObject {
	delPatch := []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":""}}}`, config.KubeBurnerLabelChurnDelete))
	var deletedObjects []churnDeletedObject

	for _, cache := range caches {
		resourceInterface := ex.dynamicClient.Resource(cache.obj.gvr)

		for i := iterationStart; i < iterationEnd; i++ {
			if cache.obj.RepeatEveryNIterations <= 1 || i%cache.obj.RepeatEveryNIterations == 0 {
				items, exists := cache.itemsByIteration[i]
				if !exists {
					continue
				}
				for idx := range items {
					item := &items[idx]
					_, err := resourceInterface.Patch(ctx, item.GetName(), types.MergePatchType, delPatch, metav1.PatchOptions{})
					if err != nil {
						log.Errorf("Error applying deletion label to %s %s: %v", cache.obj.Kind, item.GetName(), err)
					} else {
						deletedObjects = append(deletedObjects, churnDeletedObject{
							object: item,
							gvr:    cache.obj.gvr,
						})
					}
				}
			}
		}

		CleanupClusterScopedResourcesByLabel(ctx, *ex, cache.obj, config.KubeBurnerLabelChurnDelete)
	}
	return deletedObjects
}

func hasTemplatedGVK(rawTemplate []byte) bool {
	return templatedGVKRegex.Match(rawTemplate)
}

// resolveDynamicObjects refreshes the REST mapper and probes dynamic-GVK objects
// to determine namespace requirements. Called once before the iteration loop
// so that CRDs created by earlier jobs are visible.
func (ex *JobExecutor) resolveDynamicObjects(iterationStart int) {
	hasDynamic := false
	for _, obj := range ex.objects {
		if obj.dynamicGVK {
			hasDynamic = true
			break
		}
	}
	if !hasDynamic {
		return
	}
	ex.mapper.Reset()
	for _, obj := range ex.objects {
		if !obj.dynamicGVK {
			continue
		}
		templateData := ex.buildTemplateData(obj, iterationStart, 1)
		templateOption := util.MissingKeyError
		if ex.DefaultMissingKeysWithZero {
			templateOption = util.MissingKeyZero
		}
		rendered, err := util.RenderTemplate(obj.objectSpec, templateData, templateOption, ex.functionTemplates)
		if err != nil {
			log.Warnf("Could not probe dynamic-kind object %s: %v", obj.ObjectTemplate, err)
			continue
		}
		_, probeGVKs := yamlToUnstructuredMultiple(obj.ObjectTemplate, rendered)
		if obj.documentIndex >= len(probeGVKs) {
			continue
		}
		probeMapping, err := ex.mapper.RESTMapping(probeGVKs[obj.documentIndex].GroupKind())
		if err != nil {
			log.Debugf("Dynamic-kind object %s: REST mapping not yet available for %v, will retry per-replica", obj.ObjectTemplate, probeGVKs[obj.documentIndex].GroupKind())
			continue
		}
		obj.gvr = probeMapping.Resource
		obj.namespaced = probeMapping.Scope.Name() == meta.RESTScopeNameNamespace
		obj.Kind = probeGVKs[obj.documentIndex].Kind
		if obj.namespaced && obj.namespace == "" {
			ex.nsRequired = true
		}
		log.Debugf("Dynamic-kind object %s: probed as namespaced=%v (gvr=%v)", obj.ObjectTemplate, obj.namespaced, obj.gvr)
	}
}

func (ex *JobExecutor) setupCreateJob() {
	var f io.ReadCloser
	var err error
	log.Debugf("Preparing create job: %s", ex.Name)
	ex.midPoint = &midPointTracker{}
	for _, o := range ex.Objects {
		if o.Replicas < 1 {
			log.Warnf("Object template %s has replicas %d < 1, skipping", o.ObjectTemplate, o.Replicas)
			continue
		}
		if o.RunOnce {
			ex.midPoint.totalReplicas += o.Replicas
		} else {
			ex.midPoint.totalReplicas += o.Replicas * ex.JobIterations
		}
		log.Debugf("Rendering template: %s", o.ObjectTemplate)
		f, err = fileutils.GetWorkloadReader(o.ObjectTemplate, ex.embedCfg)
		if err != nil {
			log.Fatalf("Error reading template %s: %s", o.ObjectTemplate, err)
		}
		defer f.Close()
		t, err := io.ReadAll(f)
		if err != nil {
			log.Fatalf("Error reading template %s: %s", o.ObjectTemplate, err)
		}
		// Deserialize YAML
		cleanTemplate, err := util.CleanupTemplate(t)
		if err != nil {
			log.Fatalf("Error cleaning up template %s: %s", o.ObjectTemplate, err)
		}
		unsList, gvks := yamlToUnstructuredMultiple(o.ObjectTemplate, cleanTemplate)

		// Get GVK for this specific object and Process if multi yaml document
		for i, gvk := range gvks {
			mapping, err := ex.mapper.RESTMapping(gvk.GroupKind())
			// Set Kind on the embedded Object before creating the object struct
			o.Kind = gvk.Kind
			obj := &object{
				objectSpec:    t,
				Object:        o,
				namespace:     unsList[i].GetNamespace(),
				gvk:           gvk,
				documentIndex: i,
			}
			if err == nil {
				obj.gvr = mapping.Resource
				obj.namespaced = mapping.Scope.Name() == meta.RESTScopeNameNamespace
			} else {
				obj.gvr = schema.GroupVersionResource{}
				if hasTemplatedGVK(t) {
					obj.dynamicGVK = true
					log.Debugf("Object template %s has templated kind %q, GVR will be resolved at creation time", o.ObjectTemplate, gvk.Kind)
				}
			}
			// Job requires namespaces when one of the objects is namespaced and doesn't have any namespace specified
			if obj.namespaced && obj.namespace == "" {
				ex.nsRequired = true
			}
			log.Debugf("Job %s: %d iterations with %d %s replicas (object %d/%d from template)",
				ex.Name, ex.JobIterations, obj.Replicas, gvk.Kind, i+1, len(gvks))
			ex.objects = append(ex.objects, obj)

		}
	}
}

// RunCreateJob executes a creation job
func (ex *JobExecutor) RunCreateJob(ctx context.Context, iterationStart, iterationEnd int) []error {
	if config.IsGroupedEnabled(ex.Job) {
		return ex.runCreateJobGrouped(ctx, iterationStart, iterationEnd)
	}
	return ex.runCreateJobDefault(ctx, iterationStart, iterationEnd)
}

func (ex *JobExecutor) runCreateJobDefault(ctx context.Context, iterationStart, iterationEnd int) []error {
	nsAnnotations := make(map[string]string)
	nsLabels := map[string]string{
		config.KubeBurnerLabelJob:   ex.Name,
		config.KubeBurnerLabelUUID:  ex.uuid,
		config.KubeBurnerLabelRunID: ex.runid,
	}
	var wg sync.WaitGroup
	var ns string
	var waitErrors []error
	var namespacesWaited = make(map[string]bool)
	var hookErrors []error
	maps.Copy(nsLabels, ex.NamespaceLabels)
	maps.Copy(nsAnnotations, ex.NamespaceAnnotations)
	ex.resolveDynamicObjects(iterationStart)
	if ex.nsRequired {
		if ex.PreCreateNamespaces {
			ex.preCreateNamespaces(iterationStart, iterationEnd, nsLabels, nsAnnotations)
		}
		if !ex.NamespacedIterations {
			ns = ex.createNamespace(ex.Namespace, nsLabels, nsAnnotations)
		}
	}
	// We have to sum 1 since the iterations start from 1
	iterationProgress := (iterationEnd - iterationStart) / 10
	percent := 1
	for i := iterationStart; i < iterationEnd; i++ {
		// Execute onEachIteration hooks
		if ex.executeHooksForJobStage(config.OnEachIteration, &hookErrors, nil); len(hookErrors) > 0 {
			log.Errorf("%v", hookErrors)
		}
		if ctx.Err() != nil {
			return []error{ctx.Err()}
		}
		if ex.JobIterations > 1 && i == iterationStart+iterationProgress*percent {
			log.Infof("%v/%v iterations completed", i-iterationStart, iterationEnd-iterationStart)
			percent++
		}
		if ex.nsRequired && ex.NamespacedIterations {
			ns = ex.createNamespace(ex.generateNamespace(i), nsLabels, nsAnnotations)
		}
		log.Debugf("Creating object replicas from iteration %d", i)
		for objectIndex, obj := range ex.objects {
			if obj.gvr == (schema.GroupVersionResource{}) && !obj.dynamicGVK {
				ex.resolveObjectMapping(obj)
				if ex.nsRequired {
					nsName := ex.Namespace
					if ex.NamespacedIterations {
						nsName = ex.generateNamespace(i)
					}
					ns = ex.createNamespace(nsName, nsLabels, nsAnnotations)
				}
			}
			kbLabels := map[string]string{
				config.KubeBurnerLabelUUID:         ex.uuid,
				config.KubeBurnerLabelJob:          ex.Name,
				config.KubeBurnerLabelIndex:        strconv.Itoa(objectIndex),
				config.KubeBurnerLabelRunID:        ex.runid,
				config.KubeBurnerLabelJobIteration: strconv.Itoa(i),
			}
			ex.objects[objectIndex].LabelSelector = kbLabels
			if obj.RunOnce {
				if i == 0 {
					// this executes only once during the first iteration of an object
					log.Debugf("RunOnce set to %s, so creating object once", obj.ObjectTemplate)
					ex.replicaHandler(ctx, kbLabels, obj, ns, i, &wg)
				}
			} else if obj.RepeatEveryNIterations > 1 {
				// Only create when iteration is a multiple of RepeatEveryNIterations
				if i%obj.RepeatEveryNIterations == 0 {
					log.Debugf("RepeatEveryNIterations=%d: creating %s at iteration %d",
						obj.RepeatEveryNIterations, obj.ObjectTemplate, i)
					ex.replicaHandler(ctx, kbLabels, obj, ns, i, &wg)
				}
			} else {
				ex.replicaHandler(ctx, kbLabels, obj, ns, i, &wg)
			}
		}
		if !ex.WaitWhenFinished && ex.PodWait {
			if !ex.NamespacedIterations || !namespacesWaited[ns] {
				log.Infof("Waiting up to %s for actions to be completed in namespace %s", ex.MaxWaitTimeout, ns)
				wg.Wait()
				if errs := ex.waitForObjects(ctx, ns); errs != nil {
					waitErrors = append(waitErrors, errs...)
				}
				namespacesWaited[ns] = true
			}
		}
		if ex.JobIterationDelay > 0 {
			log.Infof("Sleeping for %v", ex.JobIterationDelay)
			time.Sleep(ex.JobIterationDelay)
		}
	}
	// Wait for all replicas to be created
	wg.Wait()
	if ex.WaitWhenFinished {
		if errs := ex.waitForCompletion(ctx, iterationStart, iterationEnd, ns, namespacesWaited); len(errs) > 0 {
			waitErrors = append(waitErrors, errs...)
		}
	}
	return waitErrors
}

// runCreateJobGrouped executes a creation job with grouped object ordering.
// Objects are grouped by group number and all iterations of group N complete
// before group N+1 begins. Namespaces are created upfront, then each group
// iterates iteration-first so that namespace assignment matches the iteration.
func (ex *JobExecutor) runCreateJobGrouped(ctx context.Context, iterationStart, iterationEnd int) []error {
	nsAnnotations := make(map[string]string)
	nsLabels := map[string]string{
		config.KubeBurnerLabelJob:   ex.Name,
		config.KubeBurnerLabelUUID:  ex.uuid,
		config.KubeBurnerLabelRunID: ex.runid,
	}
	var wg sync.WaitGroup
	var waitErrors []error
	var hookErrors []error
	maps.Copy(nsLabels, ex.NamespaceLabels)
	maps.Copy(nsAnnotations, ex.NamespaceAnnotations)

	ex.resolveDynamicObjects(iterationStart)

	// Phase 1: Create all namespaces upfront (grouped execution always pre-creates namespaces)
	if ex.nsRequired {
		ex.preCreateNamespaces(iterationStart, iterationEnd, nsLabels, nsAnnotations)
	}

	groups := ex.groupObjectsByNumber()
	iterationProgress := (iterationEnd - iterationStart) / 10

	// Phase 2: Execute each group in order
	for _, grp := range groups {
		if ctx.Err() != nil {
			return []error{ctx.Err()}
		}

		log.Infof("Starting group %d with %d object template(s)", grp.number, len(grp.objects))
		groupStart := time.Now().UTC()
		groupCreatedNamespaces := make(map[string]bool)
		percent := 1

		// Create all objects for all iterations in this group (iteration-first)
		for i := iterationStart; i < iterationEnd; i++ {
			if ex.executeHooksForJobStage(config.OnEachIteration, &hookErrors, nil); len(hookErrors) > 0 {
				log.Errorf("%v", hookErrors)
			}
			if ctx.Err() != nil {
				ex.recordGroupWindow(grp.number, groupStart)
				return []error{ctx.Err()}
			}
			if ex.JobIterations > 1 && iterationProgress > 0 && i == iterationStart+iterationProgress*percent {
				log.Infof("Group %d: %v/%v iterations completed", grp.number, i-iterationStart, iterationEnd-iterationStart)
				percent++
			}

			ns := ex.resolveGroupIterationNamespace(i, groupCreatedNamespaces)

			log.Debugf("Group %d: Creating object replicas from iteration %d", grp.number, i)
			for objectIndex, obj := range grp.objects {
				if obj.gvr == (schema.GroupVersionResource{}) && !obj.dynamicGVK {
					ex.resolveObjectMapping(obj)
				}
				// If namespace requirements become known only after resolving the REST mapping.
				if ns == "" && obj.namespaced && obj.namespace == "" {
					if ex.NamespacedIterations {
						ns = ex.createNamespace(ex.generateNamespace(i), nsLabels, nsAnnotations)
					} else {
						ns = ex.createNamespace(ex.Namespace, nsLabels, nsAnnotations)
					}
					groupCreatedNamespaces[ns] = true
				}
				globalIndex := ex.findGlobalObjectIndex(obj, objectIndex)
				kbLabels := map[string]string{
					config.KubeBurnerLabelUUID:         ex.uuid,
					config.KubeBurnerLabelJob:          ex.Name,
					config.KubeBurnerLabelIndex:        strconv.Itoa(globalIndex),
					config.KubeBurnerLabelRunID:        ex.runid,
					config.KubeBurnerLabelJobIteration: strconv.Itoa(i),
				}
				obj.LabelSelector = kbLabels
				if obj.RunOnce {
					if i == 0 {
						log.Debugf("RunOnce set to %s, so creating object once", obj.ObjectTemplate)
						ex.replicaHandler(ctx, kbLabels, obj, ns, i, &wg)
					}
				} else if obj.RepeatEveryNIterations > 1 {
					if i%obj.RepeatEveryNIterations == 0 {
						log.Debugf("RepeatEveryNIterations=%d: creating %s at iteration %d", obj.RepeatEveryNIterations, obj.ObjectTemplate, i)
						ex.replicaHandler(ctx, kbLabels, obj, ns, i, &wg)
					}
				} else {
					ex.replicaHandler(ctx, kbLabels, obj, ns, i, &wg)
				}
			}

			if ex.JobIterationDelay > 0 {
				log.Infof("Sleeping for %v", ex.JobIterationDelay)
				time.Sleep(ex.JobIterationDelay)
			}
		}

		// Wait for all replicas in this group to be created
		wg.Wait()

		// Wait for object readiness if configured
		if ex.PodWait || ex.WaitWhenFinished {
			log.Infof("Group %d: Waiting for objects to be ready", grp.number)
			for ns := range groupCreatedNamespaces {
				if errs := ex.waitForObjects(ctx, ns, grp.number); errs != nil {
					waitErrors = append(waitErrors, errs...)
				}
			}
		}

		// Handle group lifecycle (GC and pauses)
		pauseBeforeGC, pauseAfterGC, hasGC := ex.getGroupLifecyclePauses(grp)

		if pauseBeforeGC > 0 {
			log.Infof("Group %d: pausing for %v before GC", grp.number, pauseBeforeGC)
			time.Sleep(pauseBeforeGC)
		}

		if hasGC {
			log.Infof("Group %d: garbage collecting objects", grp.number)
			ex.gcGroupObjects(ctx, grp)
			if pauseAfterGC > 0 {
				log.Infof("Group %d: pausing for %v after GC", grp.number, pauseAfterGC)
				time.Sleep(pauseAfterGC)
			}
		}

		log.Infof("Group %d completed", grp.number)
		ex.recordGroupWindow(grp.number, groupStart)
	}

	return waitErrors
}

func (ex *JobExecutor) recordGroupWindow(groupID int, groupStart time.Time) {
	if ex.GroupWindows != nil {
		*ex.GroupWindows = append(*ex.GroupWindows, config.GroupWindow{
			ID:    groupID,
			Start: groupStart,
			End:   time.Now().UTC(),
		})
	}
}

// resolveGroupIterationNamespace determines the namespace for a given iteration in grouped execution.
// Namespaces are pre-created in Phase 1, so this only resolves the name.
func (ex *JobExecutor) resolveGroupIterationNamespace(i int, groupCreatedNamespaces map[string]bool) string {
	if ex.nsRequired {
		var ns string
		if ex.NamespacedIterations {
			ns = ex.generateNamespace(i)
		} else {
			ns = ex.Namespace
		}
		groupCreatedNamespaces[ns] = true
		return ns
	}
	return ""
}

// findGlobalObjectIndex returns the index of obj in ex.objects to keep kube-burner.io/index
// stable across grouped and non-grouped execution. Falls back to localIndex if not found.
func (ex *JobExecutor) findGlobalObjectIndex(obj *object, localIndex int) int {
	for idx, o := range ex.objects {
		if o == obj {
			return idx
		}
	}
	return localIndex
}

// preCreateNamespaces creates all required namespaces upfront before object creation begins.
func (ex *JobExecutor) preCreateNamespaces(iterationStart, iterationEnd int, nsLabels, nsAnnotations map[string]string) {
	if ex.NamespacedIterations {
		for i := iterationStart; i < iterationEnd; i++ {
			ex.createNamespace(ex.generateNamespace(i), nsLabels, nsAnnotations)
		}
	} else {
		ex.createNamespace(ex.Namespace, nsLabels, nsAnnotations)
	}
}

// Simple integer division on the iteration allows us to batch iterations into
// namespaces. Division means namespaces are populated to their desired number
// of iterations before the next namespace is created.
func (ex *JobExecutor) generateNamespace(iteration int) string {
	nsIndex := iteration / ex.IterationsPerNamespace
	return fmt.Sprintf("%s-%d", ex.Namespace, nsIndex)
}

func (ex *JobExecutor) replicaHandler(ctx context.Context, labels map[string]string, obj *object, ns string, iteration int, replicaWg *sync.WaitGroup) {
	var wg sync.WaitGroup

	for r := 1; r <= obj.Replicas; r++ {
		if ctx.Err() != nil {
			return
		}
		// make a copy of the labels map for each goroutine to prevent panic from concurrent read and write
		copiedLabels := make(map[string]string)
		maps.Copy(copiedLabels, labels)
		copiedLabels[config.KubeBurnerLabelReplica] = strconv.Itoa(r)
		copiedLabels[config.KubeBurnerLabelGroup] = strconv.Itoa(obj.Group.ID)

		if err := ex.limiter.Wait(ctx); err != nil {
			return
		}
		wg.Add(1)
		go func(r int) {
			defer wg.Done()
			newObjects, gvks := ex.renderTemplateForObjectMultiple(obj, iteration, r)
			newObject := newObjects[obj.documentIndex]
			gvk := gvks[obj.documentIndex]

			objectLabels := make(map[string]string)
			maps.Copy(objectLabels, copiedLabels)
			maps.Copy(objectLabels, newObject.GetLabels())
			newObject.SetLabels(objectLabels)
			updateChildLabels(newObject, objectLabels)

			gvr := obj.gvr
			namespaced := obj.namespaced

			mapping, err := ex.mapper.RESTMapping(gvk.GroupKind())
			if err != nil && obj.dynamicGVK {
				ex.mapper.Reset()
				mapping, err = ex.mapper.RESTMapping(gvk.GroupKind())
			}
			if err != nil {
				log.Errorf("Error getting REST Mapping for %v: %v", gvk, err)
				return
			}

			if obj.dynamicGVK {
				gvr = mapping.Resource
				namespaced = mapping.Scope.Name() == meta.RESTScopeNameNamespace
			}

			replicaWg.Add(1)
			go func(n string) {
				defer replicaWg.Done()
				if !namespaced {
					n = ""
				}
				ex.createRequest(ctx, gvr, n, newObject, ex.MaxWaitTimeout)
			}(ns)
		}(r)
	}
	wg.Wait()
}

func (ex *JobExecutor) notifyMidPoint() {
	if ex.stageNotifier == nil || ex.midPoint == nil {
		return
	}
	ex.midPoint.once.Do(func() {
		ex.stageNotifier.NotifyJobStage(config.MidPoint)
	})
}

// notifyMidpoint counts a successful create from the initial create phase and
// fires MidPoint exactly once when createdReplicas reaches totalReplicas/2.
func (ex *JobExecutor) notifyMidpoint() {
	if ex.midPoint == nil || ex.stageNotifier == nil || ex.midPoint.totalReplicas <= 0 {
		return
	}
	created := ex.midPoint.createdReplicas.Add(1)
	if created >= int64(ex.midPoint.totalReplicas)/2 {
		ex.notifyMidPoint()
	}
}

// waitForCompletion waits for objects to be ready across the relevant namespaces
func (ex *JobExecutor) waitForCompletion(ctx context.Context, iterationStart, iterationEnd int, ns string, namespacesWaited map[string]bool) []error {
	log.Infof("Waiting up to %s for actions to be completed", ex.MaxWaitTimeout)
	// This semaphore limits the maximum number of concurrent goroutines
	sem := make(chan int, int(ex.restConfig.QPS))
	errChan := make(chan []error, 1)
	var wg sync.WaitGroup
	for i := iterationStart; i < iterationEnd; i++ {
		if ex.nsRequired && ex.NamespacedIterations {
			ns = ex.generateNamespace(i)
			if namespacesWaited[ns] {
				continue
			}
			namespacesWaited[ns] = true
		}
		sem <- 1
		wg.Add(1)
		go func(namespace string) {
			defer func() {
				<-sem
				wg.Done()
			}()
			if err := ex.waitForObjects(ctx, namespace); err != nil {
				select {
				case errChan <- err:
				default:
				}
			}
		}(ns)
		// Wait for all namespaces to be ready
		if !ex.NamespacedIterations {
			break
		}
	}
	wg.Wait()
	close(errChan)

	select {
	case err := <-errChan:
		return err
	default:
		return nil
	}
}

func (ex *JobExecutor) createRequest(ctx context.Context, gvr schema.GroupVersionResource, ns string, obj *unstructured.Unstructured, timeout time.Duration) {
	var uns *unstructured.Unstructured
	var err error
	if log.GetLevel() == log.TraceLevel {
		out, _ := yaml.Marshal(obj)
		log.Trace(string(out))
	}
	util.RetryWithExponentialBackOff(func() (bool, error) {
		if ctx.Err() != nil {
			return true, err
		}
		// When the object has a namespace already specified, use it
		if objNs := obj.GetNamespace(); objNs != "" {
			ns = objNs
		}
		if ns != "" {
			uns, err = ex.dynamicClient.Resource(gvr).Namespace(ns).Create(ctx, obj, metav1.CreateOptions{})
		} else {
			uns, err = ex.dynamicClient.Resource(gvr).Create(ctx, obj, metav1.CreateOptions{})
		}
		if err != nil {
			if kerrors.IsAlreadyExists(err) {
				if ns != "" {
					log.Errorf("%s/%s in namespace %s already exists", obj.GetKind(), obj.GetName(), ns)
				} else {
					log.Errorf("%s/%s already exists", obj.GetKind(), obj.GetName())
				}
				ex.notifyMidpoint()
				return true, nil
			} else if kerrors.IsNotFound(err) {
				log.Errorf("Error creating object %s/%s: %v", obj.GetKind(), obj.GetName(), err.Error())
				return true, nil
			}
			if ns != "" {
				log.Errorf("Error creating object %s/%s in namespace %s: %s", obj.GetKind(), obj.GetName(), ns, err)
			} else {
				log.Errorf("Error creating object %s/%s: %s", obj.GetKind(), obj.GetName(), err)
			}
			log.Error("Retrying object creation")
			return false, nil
		}
		if ns != "" {
			log.Debugf("Created %s/%s in namespace %s", uns.GetKind(), uns.GetName(), ns)
		} else {
			log.Debugf("Created %s/%s", uns.GetKind(), uns.GetName())
		}
		ex.notifyMidpoint()
		return true, err
	}, 1*time.Second, 3, 0, timeout)
}

func (ex *JobExecutor) createNamespace(ns string, nsLabels, nsAnnotations map[string]string) string {
	if ex.createdNamespaces[ns] {
		return ns
	}
	if err := util.CreateNamespace(ex.clientSet, ns, nsLabels, nsAnnotations); err != nil {
		log.Error(err.Error())
	}
	ex.createdNamespaces[ns] = true
	return ns
}

type iterationRange struct {
	start int
	end   int
}

func parseNamespaceIndex(name string) (int, bool) {
	sep := strings.LastIndex(name, "-")
	if sep < 0 || sep+1 >= len(name) {
		return 0, false
	}
	idx, err := strconv.Atoi(name[sep+1:])
	if err != nil || idx < 0 {
		return 0, false
	}
	return idx, true
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// churnedIterationRanges maps deleted churn namespaces to merged [start, end)
// iteration intervals matching RunCreateJob and generateNamespace semantics.
func (ex *JobExecutor) churnedIterationRanges(churnedNamespaces []corev1.Namespace) []iterationRange {
	if ex.JobIterations <= 0 {
		return nil
	}
	if !ex.NamespacedIterations {
		return []iterationRange{{start: 0, end: ex.JobIterations}}
	}
	iterPerNs := ex.IterationsPerNamespace
	if iterPerNs <= 0 {
		iterPerNs = 1
	}
	ranges := make([]iterationRange, 0, len(churnedNamespaces))
	for _, ns := range churnedNamespaces {
		nsIdx, ok := parseNamespaceIndex(ns.Name)
		if !ok {
			continue
		}
		start := nsIdx * iterPerNs
		if start >= ex.JobIterations {
			continue
		}
		end := min((nsIdx+1)*iterPerNs, ex.JobIterations)
		if len(ranges) > 0 && ranges[len(ranges)-1].end == start {
			ranges[len(ranges)-1].end = end
			continue
		}
		ranges = append(ranges, iterationRange{start: start, end: end})
	}
	return ranges
}

// RunCreateJobWithChurn executes a churn creation job
func (ex *JobExecutor) RunCreateJobWithChurn(ctx context.Context) []error {
	if ex.ChurnConfig.Mode == config.ChurnNamespaces && !ex.nsRequired {
		log.Info("No namespaces were created in this job, skipping churning stage")
		return nil
	}
	// MidPoint only tracks the initial create phase
	// Cleanup namespaces based on the labels we added to the objects
	log.Infof("Churning mode: %s", ex.ChurnConfig.Mode)
	var errs []error
	// Execute beforeChurn hooks
	if ex.executeHooksForJobStage(config.BeforeChurn, &errs, nil); len(errs) > 0 {
		log.Errorf("%v", errs)
	}
	switch ex.ChurnConfig.Mode {
	case config.ChurnNamespaces:
		ex.nsChurning = true // Enable namespace churning flag to prevent non namespaced objects to be churned
		errs = append(errs, ex.churnNamespaces(ctx)...)
	case config.ChurnObjects:
		ex.churnObjects(ctx)
	}
	// Execute afterChurn hooks
	var afterHookErrs []error
	if ex.executeHooksForJobStage(config.AfterChurn, &afterHookErrs, nil); len(afterHookErrs) > 0 {
		log.Errorf("%v", afterHookErrs)
		errs = append(errs, afterHookErrs...)
	}
	return errs
}

func (ex *JobExecutor) churnNamespaces(ctx context.Context) []error {
	var errs []error
	delPatch := fmt.Sprintf(`{"metadata": {"labels": {"%s": ""}}}`, config.KubeBurnerLabelChurnDelete)
	cyclesCount := 0
	now := time.Now().UTC()
	var timerC <-chan time.Time
	if ex.ChurnConfig.Duration > 0 {
		timer := time.NewTimer(ex.ChurnConfig.Duration)
		defer timer.Stop()
		timerC = timer.C
	}
	nsLabels := labels.Set{
		config.KubeBurnerLabelJob:   ex.Name,
		config.KubeBurnerLabelUUID:  ex.uuid,
		config.KubeBurnerLabelRunID: ex.runid,
	}
	// List namespace to churn
	jobNamespaces, err := ex.clientSet.CoreV1().Namespaces().List(ctx, metav1.ListOptions{LabelSelector: labels.SelectorFromSet(nsLabels).String()})
	if err != nil {
		return []error{fmt.Errorf("unable to list namespaces: %w", err)}
	}
	nsList := jobNamespaces.Items
	if len(nsList) == 0 {
		log.Warn("No namespaces found matching job labels, skipping namespace churning")
		return errs
	}
	if ex.NamespacedIterations {
		// Perform natural sort by namespace suffix so randStart aligns with iteration ranges.
		sort.Slice(nsList, func(i, j int) bool {
			numI, okI := parseNamespaceIndex(nsList[i].Name)
			numJ, okJ := parseNamespaceIndex(nsList[j].Name)
			if okI != okJ {
				return okI
			}
			if numI == numJ {
				return nsList[i].Name < nsList[j].Name
			}
			return numI < numJ
		})
	}
	numToChurn := int(math.Max(float64(ex.ChurnConfig.Percent*len(nsList)/100), 1))
	numToChurn = min(numToChurn, len(nsList))

	// Pre-load cluster-scoped objects once before the churn loop
	clusterScopedCaches := ex.preloadClusterScopedObjects(ctx)
	repeatEveryNIterations := 1
	for _, obj := range ex.objects {
		if obj.RepeatEveryNIterations > repeatEveryNIterations {
			repeatEveryNIterations = obj.RepeatEveryNIterations
			break
		}
	}
	// Align numToChurn to RepeatEveryNIterations boundary.
	if repeatEveryNIterations > 1 {
		numToChurn = ((numToChurn + repeatEveryNIterations - 1) / repeatEveryNIterations) * repeatEveryNIterations
		if numToChurn > len(nsList) {
			numToChurn = (len(nsList) / repeatEveryNIterations) * repeatEveryNIterations
		}
		if numToChurn == 0 {
			numToChurn = min(len(nsList), 1)
		}
		log.Debugf("Aligned numToChurn to %d (maxRepeatEveryNIterations=%d)", numToChurn, repeatEveryNIterations)
	}

	for {
		if ctx.Err() != nil {
			return errs
		}
		var randStart int
		if ex.ChurnConfig.Duration > 0 {
			select {
			case <-ctx.Done():
				return errs
			case <-timerC:
				log.Info("Churn job complete")
				return errs
			default:
				log.Debugf("Next churn iteration, workload churning started %v ago", time.Since(now))
			}
		}
		// Exit if churn cycles are completed
		if ex.ChurnConfig.Cycles > 0 && cyclesCount >= ex.ChurnConfig.Cycles {
			log.Infof("Reached specified number of churn cycles (%d)", ex.ChurnConfig.Cycles)
			return errs
		}

		// Align randStart to repeatEveryNIterations boundaries for proper shared object handling.
		if repeatEveryNIterations > 1 {
			// Calculate number of valid starting positions (aligned to repeatEveryNIterations)
			maxValidStart := len(nsList) - numToChurn
			numValidPositions := (maxValidStart / repeatEveryNIterations) + 1
			if numValidPositions > 0 {
				randStart = rand.Intn(numValidPositions) * repeatEveryNIterations
			}
		} else if len(nsList)-numToChurn+1 > 0 {
			randStart = rand.Intn(len(nsList) - numToChurn + 1)
		}

		cycleErrs, cont := ex.executeChurnNamespacesCycle(ctx, nsList[randStart:numToChurn+randStart], clusterScopedCaches, delPatch)
		errs = append(errs, cycleErrs...)
		if !cont {
			return errs
		}
		cyclesCount++
	}
}

func (ex *JobExecutor) executeChurnNamespacesCycle(
	ctx context.Context,
	churned []corev1.Namespace,
	clusterScopedCaches []clusterScopedObjectCache,
	delPatch string,
) ([]error, bool) {
	var errs []error
	// Add label to namespaces to use label selector for deletion
	for _, ns := range churned {
		_, err := ex.clientSet.CoreV1().Namespaces().
			Patch(ctx, ns.Name, types.StrategicMergePatchType, []byte(delPatch), metav1.PatchOptions{})
		if err != nil {
			log.Errorf("Error applying label to namespace %s: %v", ns.Name, err)
			errs = append(errs, err)
		}
		ex.createdNamespaces[ns.Name] = false
	}

	iterRanges := ex.churnedIterationRanges(churned)
	// Bound cleanup and re-creation to at most 1 hour while still honoring parent ctx cancellation.
	cleanupCtx, cancel := context.WithTimeout(ctx, time.Hour)
	defer cancel()

	// Delete shared cluster-scoped objects that serve the churned namespaces.
	// Some cluster-scoped objects need to be deleted in parallel with the namespaces, so we verify them only after namespace deletion.
	var deletedObjects []churnDeletedObject
	for _, r := range iterRanges {
		deletedObjects = append(deletedObjects, ex.deleteClusterScopedObjects(cleanupCtx, clusterScopedCaches, r.start, r.end)...)
	}
	if err := util.CleanupNamespacesByLabel(cleanupCtx, ex.clientSet, config.KubeBurnerLabelChurnDelete); err != nil {
		log.Errorf("Error deleting churn namespaces: %v", err)
		errs = append(errs, err)
	}
	ex.verifyDelete(cleanupCtx, deletedObjects)
	if ex.ChurnConfig.DeleteDelay > 0 {
		log.Infof("Sleeping for %v after deletion", ex.ChurnConfig.DeleteDelay)
		if !sleepWithContext(ctx, ex.ChurnConfig.DeleteDelay) {
			return errs, false
		}
	}
	if ctx.Err() != nil {
		return errs, false
	}
	// Re-create objects that were deleted
	log.Infof("Re-creating %d deleted namespaces", len(churned))
	for _, r := range iterRanges {
		if jobErrs := ex.RunCreateJob(cleanupCtx, r.start, r.end); jobErrs != nil {
			errs = append(errs, jobErrs...)
		}
	}
	if ex.ChurnConfig.Delay > 0 {
		log.Infof("Sleeping for %v", ex.ChurnConfig.Delay)
		if !sleepWithContext(ctx, ex.ChurnConfig.Delay) {
			return errs, false
		}
	}
	return errs, true
}

func (ex *JobExecutor) churnObjects(ctx context.Context) {
	cyclesCount := 0
	var timerC <-chan time.Time
	if ex.ChurnConfig.Duration > 0 {
		timer := time.NewTimer(ex.ChurnConfig.Duration)
		defer timer.Stop()
		timerC = timer.C
	}
	now := time.Now().UTC()
	var objectList *unstructured.UnstructuredList
	var err error
	var wg sync.WaitGroup
	for {
		if ctx.Err() != nil {
			return
		}
		deletedObjects := []churnDeletedObject{}
		if ex.ChurnConfig.Duration > 0 {
			select {
			case <-ctx.Done():
				return
			case <-timerC:
				log.Info("Churn job complete")
				return
			default:
				log.Debugf("Next churn iteration, workload churning started %v ago", time.Since(now))
			}
		}
		// Exit if churn cycles are completed
		if ex.ChurnConfig.Cycles > 0 && cyclesCount >= ex.ChurnConfig.Cycles {
			log.Infof("Reached specified number of churn cycles (%d), stopping churn job", ex.ChurnConfig.Cycles)
			return
		}
		log.Infof("Deleting objects in churn cycle %d", cyclesCount)
		for _, obj := range ex.objects {
			// if churning is enabled for the object
			if obj.Churn {
				labelSelector := obj.LabelSelector
				// Remove these labels to list all objects
				delete(labelSelector, config.KubeBurnerLabelJobIteration)
				delete(labelSelector, config.KubeBurnerLabelReplica)
				log.Debugf("Listing %s with label selector: %s", obj.gvr.Resource, labels.FormatLabels(labelSelector))
				objectList, err = ex.dynamicClient.Resource(obj.gvr).List(ctx, metav1.ListOptions{LabelSelector: labels.FormatLabels(labelSelector)})
				if err != nil {
					log.Errorf("Error listing objects: %v", err)
					continue
				}
				// Sort objects by creation timestamp so that always the oldest are deleted first during churn
				sort.Slice(objectList.Items, func(i, j int) bool {
					timeI := objectList.Items[i].GetCreationTimestamp()
					timeJ := objectList.Items[j].GetCreationTimestamp()
					return timeI.Before(&timeJ)
				})
				log.Debugf("Total %s listed: %d, churning %d%%", obj.gvr.Resource, len(objectList.Items), ex.ChurnConfig.Percent)
				if len(objectList.Items) == 0 {
					log.Warnf("No %s found with label selector %s, skipping churn cycle", obj.gvr.Resource, labels.FormatLabels(labelSelector))
					continue
				}
				percent := int(math.Max(float64(ex.ChurnConfig.Percent*len(objectList.Items)/100), 1))
				if percent < 0 {
					percent = 0
				}
				if percent > len(objectList.Items) {
					percent = len(objectList.Items)
				}
				objectsToDelete := objectList.Items[:percent]
				log.Infof("Deleting %d %s", len(objectsToDelete), obj.gvr.Resource)
				for _, objToDelete := range objectsToDelete {
					trimObject(&objToDelete)
					// Store the deleted objects to re-create them later
					deletedObjects = append(deletedObjects, churnDeletedObject{
						object: &objToDelete,
						gvr:    obj.gvr,
					})
					ex.limiter.Wait(ctx)
					wg.Add(1)
					go func(object unstructured.Unstructured, obj object) {
						var err error
						defer wg.Done()
						resource := ex.dynamicClient.Resource(obj.gvr)
						var dr dynamic.ResourceInterface = resource
						if obj.namespaced {
							dr = resource.Namespace(object.GetNamespace())
						}
						log.Debugf("Deleting %s/%s/%s", object.GetKind(), object.GetNamespace(), object.GetName())
						err = dr.Delete(ctx, object.GetName(), metav1.DeleteOptions{
							PropagationPolicy: ptr.To(metav1.DeletePropagationForeground),
						})
						if err != nil {
							log.Errorf("Error deleting object %s/%s: %v", object.GetKind(), object.GetName(), err)
						}
					}(objToDelete, *obj)
				}
			}
			wg.Wait()
		}
		sort.Slice(deletedObjects, func(i, j int) bool {
			timeI := deletedObjects[i].object.GetCreationTimestamp()
			timeJ := deletedObjects[j].object.GetCreationTimestamp()
			return timeI.Before(&timeJ)
		})
		ex.verifyDelete(ctx, deletedObjects)
		if ex.ChurnConfig.DeleteDelay > 0 {
			log.Infof("Sleeping for %v after deletion", ex.ChurnConfig.DeleteDelay)
			if !sleepWithContext(ctx, ex.ChurnConfig.DeleteDelay) {
				return
			}
		}
		if ctx.Err() != nil {
			return
		}
		ex.reCreateDeletedObjects(ctx, deletedObjects)
		if ex.ChurnConfig.Delay > 0 {
			log.Infof("Sleeping for %v", ex.ChurnConfig.Delay)
			if !sleepWithContext(ctx, ex.ChurnConfig.Delay) {
				return
			}
		}
		cyclesCount++
	}
}

// reCreateDeletedObjects re-creates the deleted objects
func (ex *JobExecutor) reCreateDeletedObjects(ctx context.Context, deletedObjects []churnDeletedObject) {
	var affectedNamespaces = make(map[string]bool)
	log.Infof("Re-creating %d deleted objects", len(deletedObjects))
	var wg sync.WaitGroup
	for _, objectToCreate := range deletedObjects {
		if objectToCreate.object.GetNamespace() != "" {
			affectedNamespaces[objectToCreate.object.GetNamespace()] = true
		}
		ex.limiter.Wait(ctx)
		wg.Add(1)
		go func() {
			defer wg.Done()
			ex.createRequest(ctx, objectToCreate.gvr, objectToCreate.object.GetNamespace(), objectToCreate.object, ex.MaxWaitTimeout)
		}()
	}
	wg.Wait()
	for namespace := range affectedNamespaces {
		ex.waitForObjects(ctx, namespace)
	}
}

// verifyDelete verifies if the object has been deleted
func (ex *JobExecutor) verifyDelete(ctx context.Context, deletedObjects []churnDeletedObject) {
	var wg sync.WaitGroup
	log.Debugf("Verifying deletion of %d objects", len(deletedObjects))
	for _, obj := range deletedObjects {
		wg.Add(1)
		go func(o churnDeletedObject) {
			defer wg.Done()
			wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (done bool, err error) {
				if err = ex.limiter.Wait(ctx); err != nil {
					return false, err
				}
				if o.object.GetNamespace() != "" {
					_, err = ex.dynamicClient.Resource(o.gvr).Namespace(o.object.GetNamespace()).Get(ctx, o.object.GetName(), metav1.GetOptions{})
				} else {
					_, err = ex.dynamicClient.Resource(o.gvr).Get(ctx, o.object.GetName(), metav1.GetOptions{})
				}
				if kerrors.IsNotFound(err) {
					return true, nil
				}
				return false, nil
			})
		}(obj)
	}
	wg.Wait()
}

// trimObject trims the object to remove the fields that conflict with the object recreation
func trimObject(obj *unstructured.Unstructured) {
	obj.SetResourceVersion("")
	obj.SetUID("")
	obj.SetSelfLink("")
	obj.SetGeneration(0)
	obj.SetDeletionTimestamp(nil)
	obj.SetDeletionGracePeriodSeconds(nil)
	obj.SetFinalizers(nil)
	obj.SetOwnerReferences(nil)
	obj.SetManagedFields(nil)
	unstructured.RemoveNestedField(obj.Object, "spec", "template", "template", "labels", "controller-uid")
	unstructured.RemoveNestedField(obj.Object, "spec", "selector", "matchLabels", "batch.kubernetes.io/controller-uid")
	unstructured.RemoveNestedField(obj.Object, "spec", "template", "metadata", "labels", "batch.kubernetes.io/controller-uid")
	unstructured.RemoveNestedField(obj.Object, "spec", "template", "metadata", "labels", "controller-uid")
}
