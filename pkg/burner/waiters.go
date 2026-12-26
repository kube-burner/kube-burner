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
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/itchyny/gojq"
	log "github.com/sirupsen/logrus"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/kube-burner/kube-burner/v2/pkg/burner/types"
	"github.com/kube-burner/kube-burner/v2/pkg/config"
)

var (
	waitersConditionPaths = map[string]ConditionCheckConfig{
		Job: {
			conditionType:        conditionTypeComplete,
			conditionCheckParams: []ConditionCheckParam{conditionCheckParamStatusTrue},
			timeGreaterThan:      false,
		},
		VirtualMachine: {
			conditionType:        conditionTypeReady,
			conditionCheckParams: []ConditionCheckParam{conditionCheckParamStatusTrue},
			timeGreaterThan:      false,
		},
		VirtualMachineInstance: {
			conditionType:        conditionTypeReady,
			conditionCheckParams: []ConditionCheckParam{conditionCheckParamStatusTrue},
			timeGreaterThan:      false,
		},
		DataVolume: {
			conditionType:        conditionTypeReady,
			conditionCheckParams: []ConditionCheckParam{conditionCheckParamStatusTrue},
			timeGreaterThan:      false,
		},
		DataSource: {
			conditionType:        conditionTypeReady,
			conditionCheckParams: []ConditionCheckParam{conditionCheckParamStatusTrue},
			timeGreaterThan:      false,
		},
	}
)

func (ex *JobExecutor) waitForObjects(ctx context.Context, ns string, groupNumber ...int) []error {
	var errs []error
	for _, obj := range ex.objects {
		if len(groupNumber) > 0 && obj.Group.ID != groupNumber[0] {
			continue
		}
		if err := ex.waitForObject(ctx, ns, obj); err != nil {
			errs = append(errs, err)
		}
	}
	if ns != "" {
		log.Infof("Actions in namespace %v completed", ns)
	} else {
		log.Info("Actions completed")
	}
	return errs
}

func (ex *JobExecutor) waitForObject(ctx context.Context, ns string, obj *object) error {
	if !obj.Wait || obj.ready {
		return nil
	}
	// When the object has defined its own namespace, we use it
	if obj.namespace != "" {
		ns = obj.namespace
	}

	labelSelector := map[string]string{config.KubeBurnerLabelRunID: ex.runid}
	maps.Copy(labelSelector, obj.WaitOptions.LabelSelector)
	labelSelectorString := labels.Set(labelSelector).String()

	var err error
	if len(obj.WaitOptions.CustomStatusPaths) > 0 {
		err = ex.verifyCondition(ctx, ns, obj, labelSelectorString)
	} else {
		kind := obj.Kind
		if obj.WaitOptions.Kind != "" {
			kind = obj.WaitOptions.Kind
			ns = corev1.NamespaceAll
		}
		if waiterConditionPath, ok := waitersConditionPaths[kind]; ok {
			obj.WaitOptions.CustomStatusPaths = waiterConditionPath.toStatusPaths(0)
			err = ex.verifyCondition(ctx, ns, obj, labelSelectorString)
		} else {
			switch kind {
			case Deployment, ReplicaSet, ReplicationController, StatefulSet, DaemonSet, VirtualMachineInstanceReplicaSet:
				err = ex.waitForReplicas(ctx, ns, obj, waitStatusMap[kind], labelSelectorString)
			case Pod:
				err = ex.waitForPod(ctx, ns, labelSelectorString)
			case Build, BuildConfig:
				err = ex.waitForBuild(ctx, ns, obj, labelSelectorString)
			case PersistentVolumeClaim:
				err = ex.waitForPVC(ctx, ns, labelSelectorString)
			case VolumeSnapshot:
				err = ex.waitForVolumeSnapshot(ctx, ns, obj, labelSelectorString)
			}
		}
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("timeout occurred while waiting for objects in namespace %s: %v", ns, err)
		} else {
			return fmt.Errorf("error waiting for objects in namespace %s: %v", ns, err)
		}
	}
	if obj.namespace != "" || obj.RunOnce {
		obj.ready = true
	}
	return nil
}

func (ex *JobExecutor) waitForReplicas(ctx context.Context, ns string, obj *object, waitPath statusPath, labelSelector string) error {
	err := wait.PollUntilContextTimeout(ctx, time.Second, ex.MaxWaitTimeout, true, func(ctx context.Context) (done bool, err error) {
		ex.waitLimiter.Wait(ctx)
		resources, err := ex.dynamicClient.Resource(obj.gvr).Namespace(ns).List(ctx, metav1.ListOptions{
			LabelSelector: labelSelector,
		})
		if err != nil {
			log.Errorf("Error listing %s in %s: %v", obj.Kind, ns, err)
			return false, nil
		}
		for _, resource := range resources.Items {
			replicas, _, err := unstructured.NestedFieldCopy(resource.Object, waitPath.expectedReplicasPath...)
			if err != nil {
				return false, err
			}
			readyReplicas, _, err := unstructured.NestedFieldCopy(resource.Object, waitPath.readyReplicasPath...)
			if err != nil {
				return false, err
			}
			// The API omits a zero ready count.
			if readyReplicas == nil {
				readyReplicas = int64(0)
			}
			if replicas != readyReplicas {
				log.Debugf("Waiting for replicas from %s in ns %s to be ready", obj.Kind, ns)
				return false, nil
			}
		}
		return true, nil
	})
	return err
}

func (ex *JobExecutor) waitForPVC(ctx context.Context, ns string, labelSelector string) error {
	err := wait.PollUntilContextTimeout(ctx, time.Second, ex.MaxWaitTimeout, true, func(ctx context.Context) (done bool, err error) {
		ex.limiter.Wait(ctx)
		pvcs, err := ex.clientSet.CoreV1().PersistentVolumeClaims(ns).List(ctx, metav1.ListOptions{
			LabelSelector: labelSelector,
		})
		if err != nil {
			log.Errorf("Error listing PVCs in %s: %v", ns, err)
			return false, nil
		}
		for _, pvc := range pvcs.Items {
			if pvc.Status.Phase != corev1.ClaimBound {
				log.Debugf("Waiting for pvcs in ns %s to be Bound", ns)
				return false, nil
			}
		}
		return true, nil
	})
	return err
}

func (ex *JobExecutor) waitForPod(ctx context.Context, ns string, labelSelector string) error {
	err := wait.PollUntilContextTimeout(ctx, time.Second, ex.MaxWaitTimeout, true, func(ctx context.Context) (done bool, err error) {
		// We need to paginate these requests to ensure we don't miss any pods
		listOptions := metav1.ListOptions{
			Limit:         1000,
			LabelSelector: labelSelector,
		}
		for {
			ex.limiter.Wait(ctx)
			pods, err := ex.clientSet.CoreV1().Pods(ns).List(ctx, listOptions)
			if err != nil {
				log.Errorf("Error listing pods in %s: %v", ns, err)
				return false, nil
			}
			listOptions.Continue = pods.GetContinue()
			for _, pod := range pods.Items {
				if pod.Status.Phase != corev1.PodRunning {
					return false, nil
				}
				for _, c := range pod.Status.Conditions {
					if c.Type == corev1.PodReady && c.Status == corev1.ConditionFalse {
						return false, nil
					}
				}
			}
			if listOptions.Continue == "" {
				break
			}
		}
		return true, nil
	})
	return err
}

func (ex *JobExecutor) waitForBuild(ctx context.Context, ns string, obj *object, labelSelector string) error {
	buildStatus := []string{"New", "Pending", "Running"}
	var build types.UnstructuredContent
	err := wait.PollUntilContextTimeout(ctx, time.Second, ex.MaxWaitTimeout, true, func(ctx context.Context) (done bool, err error) {
		ex.limiter.Wait(ctx)
		builds, err := ex.dynamicClient.Resource(obj.gvr).Namespace(ns).List(ctx, metav1.ListOptions{
			LabelSelector: labelSelector,
		})
		if err != nil {
			log.Errorf("Error listing Builds in %s: %v", ns, err)
			return false, nil
		}
		if len(builds.Items) < obj.Replicas {
			log.Debugf("Waiting for Builds in ns %s to be completed", ns)
			return false, err
		}
		for _, b := range builds.Items {
			jsonBuild, err := b.MarshalJSON()
			if err != nil {
				log.Errorf("Error decoding Build object: %s", err)
			}
			_ = json.Unmarshal(jsonBuild, &build)
			for _, bs := range buildStatus {
				if build.Status.Phase == "" || build.Status.Phase == bs {
					log.Debugf("Waiting for Builds in ns %s to be completed", ns)
					return false, err
				}
			}
		}
		return true, nil
	})
	return err
}

func (ex *JobExecutor) verifyCondition(ctx context.Context, ns string, obj *object, labelSelector string) error {
	gvr := obj.gvr
	if obj.waitGVR != nil {
		gvr = *obj.waitGVR
	}
	err := wait.PollUntilContextTimeout(ctx, time.Second, ex.MaxWaitTimeout, true, func(ctx context.Context) (done bool, err error) {
		var objs *unstructured.UnstructuredList
		ex.limiter.Wait(ctx)
		if obj.namespaced {
			objs, err = ex.dynamicClient.Resource(gvr).Namespace(ns).List(ctx, metav1.ListOptions{
				LabelSelector: labelSelector,
			})
		} else {
			objs, err = ex.dynamicClient.Resource(gvr).List(ctx, metav1.ListOptions{
				LabelSelector: labelSelector,
			})
		}
		if err != nil {
			if ns != "" {
				log.Errorf("Error listing %s in %s: %v", obj.Kind, ns, err)
			} else {
				log.Errorf("Error listing %s: %v", obj.Kind, err)
			}
			return false, nil
		}
	VERIFY:
		for _, item := range objs.Items {
			isVerified := true
			for _, statusPath := range obj.WaitOptions.CustomStatusPaths {
				status, found, err := unstructured.NestedMap(item.Object, "status")
				if err != nil {
					log.Errorf("Error extracting status from object %s/%s: %v", item.GetKind(), item.GetName(), err)
					return false, err
				}
				if !found {
					log.Debugf("Status not yet available for %s/%s, retrying", item.GetKind(), item.GetName())
					return false, nil
				}
				isStatusValid := false
				if len(status) != 0 {
					// Compile and execute the jq query
					query, err := gojq.Parse(statusPath.Key)
					if err != nil {
						log.Errorf("Error parsing jq path: %s", statusPath.Key)
						return false, err
					}
					iter := query.Run(status)
					for {
						v, ok := iter.Next()
						if !ok {
							break
						}
						if err, ok := v.(error); ok {
							log.Warnf("Error evaluating jq path: [%s]: %s", statusPath.Key, err)
							break
						}
						if v == statusPath.Value {
							isStatusValid = true
							break
						}
					}
				}
				isVerified = isVerified && isStatusValid
			}
			if obj.namespaced {
				log.Debugf("Waiting for %s in ns %s to be ready", obj.gvr.Resource, ns)
			} else {
				log.Debugf("Waiting for %s to be ready", obj.gvr.Resource)
			}
			if isVerified {
				log.Debugf("Status verified for object %s/%s", item.GetKind(), item.GetName())
				continue VERIFY
			}
			return false, err
		}
		return true, nil
	})
	return err
}

func (ex *JobExecutor) waitForVolumeSnapshot(ctx context.Context, ns string, obj *object, labelSelector string) error {
	if len(obj.WaitOptions.CustomStatusPaths) == 0 {
		obj.WaitOptions.CustomStatusPaths = []config.StatusPath{
			{
				Key:   ".readyToUse | tostring | ascii_downcase",
				Value: "true",
			},
		}
	}
	return ex.verifyCondition(ctx, ns, obj, labelSelector)
}
