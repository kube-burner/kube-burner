// Copyright 2026 The Kube-burner Authors.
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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kube-burner/kube-burner/v2/pkg/config"
	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const (
	churnTestNamespaceKind      = "Namespace"
	churnTestConfigMapsResource = "configmaps"
	churnTestNamespace          = "bench"
)

func TestParseNamespaceIndex(t *testing.T) {
	tests := []struct {
		name   string
		want   int
		wantOK bool
	}{
		{name: "bench-0", want: 0, wantOK: true},
		{name: "bench-ns-12", want: 12, wantOK: true},
		{name: "single", want: 0, wantOK: false},
		{name: "bench-", want: 0, wantOK: false},
		{name: "bench-abc", want: 0, wantOK: false},
		{name: "-", want: 0, wantOK: false},
	}

	for _, tc := range tests {
		got, ok := parseNamespaceIndex(tc.name)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("parseNamespaceIndex(%q) = (%d, %v), want (%d, %v)", tc.name, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestChurnedIterationRanges(t *testing.T) {
	t.Run("namespaced iterations merges contiguous and preserves partial trailing range", func(t *testing.T) {
		ex := &JobExecutor{
			Job: config.Job{
				JobIterations:          10,
				IterationsPerNamespace: 3,
				NamespacedIterations:   true,
			},
		}

		contiguous := ex.churnedIterationRanges([]corev1.Namespace{
			{ObjectMeta: metav1.ObjectMeta{Name: "job-0"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "job-1"}},
		})
		if want := []iterationRange{{start: 0, end: 6}}; !slices.Equal(contiguous, want) {
			t.Fatalf("contiguous ranges = %+v, want %+v", contiguous, want)
		}

		trailing := ex.churnedIterationRanges([]corev1.Namespace{
			{ObjectMeta: metav1.ObjectMeta{Name: "job-3"}},
		})
		if want := []iterationRange{{start: 9, end: 10}}; !slices.Equal(trailing, want) {
			t.Fatalf("trailing range = %+v, want %+v", trailing, want)
		}

		disjoint := ex.churnedIterationRanges([]corev1.Namespace{
			{ObjectMeta: metav1.ObjectMeta{Name: "job-0"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "job-2"}},
		})
		if want := []iterationRange{{start: 0, end: 3}, {start: 6, end: 9}}; !slices.Equal(disjoint, want) {
			t.Fatalf("disjoint ranges = %+v, want %+v", disjoint, want)
		}
	})

	t.Run("non-namespaced iterations maps single namespace to all iterations", func(t *testing.T) {
		ex := &JobExecutor{
			Job: config.Job{
				JobIterations:        5,
				NamespacedIterations: false,
				Namespace:            "shared",
			},
		}

		ranges := ex.churnedIterationRanges([]corev1.Namespace{
			{ObjectMeta: metav1.ObjectMeta{Name: "shared"}},
		})
		if want := []iterationRange{{start: 0, end: 5}}; !slices.Equal(ranges, want) {
			t.Fatalf("non-namespaced ranges = %+v, want %+v", ranges, want)
		}
	})
}

type fakeChurnAPI struct {
	mu               sync.Mutex
	failListNS       bool
	namespaces       map[string]corev1.Namespace
	configMaps       map[string]map[string]unstructured.Unstructured
	persistentVols   map[string]unstructured.Unstructured
	createdCMSets    []string
	deletedNSCount   int
	deletedCMCount   int
	deletedPVCount   int
	duplicateCreates int
}

func newFakeChurnAPI() *fakeChurnAPI {
	return &fakeChurnAPI{
		namespaces:     make(map[string]corev1.Namespace),
		configMaps:     make(map[string]map[string]unstructured.Unstructured),
		persistentVols: make(map[string]unstructured.Unstructured),
	}
}

func (f *fakeChurnAPI) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.serveHTTP(t, w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeChurnAPI) serveHTTP(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/api":
		_ = json.NewEncoder(w).Encode(metav1.APIVersions{
			Versions: []string{"v1"},
		})
	case r.URL.Path == "/apis":
		_ = json.NewEncoder(w).Encode(metav1.APIGroupList{})
	case r.URL.Path == "/api/v1":
		baseVerbs := []string{"get", "list", "create", "delete", "patch"}
		pvVerbs := append(slices.Clone(baseVerbs), "deletecollection")
		_ = json.NewEncoder(w).Encode(metav1.APIResourceList{
			GroupVersion: "v1",
			APIResources: []metav1.APIResource{
				{Name: "namespaces", SingularName: "namespace", Namespaced: false, Kind: churnTestNamespaceKind, Verbs: baseVerbs},
				{Name: churnTestConfigMapsResource, SingularName: "configmap", Namespaced: true, Kind: "ConfigMap", Verbs: baseVerbs},
				{Name: "persistentvolumes", SingularName: "persistentvolume", Namespaced: false, Kind: "PersistentVolume", Verbs: pvVerbs},
			},
		})
	case r.URL.Path == "/api/v1/namespaces":
		f.handleNamespacesCollection(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/v1/namespaces/"):
		f.handleNamespacedPath(t, w, r)
	case r.URL.Path == "/api/v1/persistentvolumes":
		f.handleClusterCollection(w, r, f.persistentVols, &f.deletedPVCount)
	case strings.HasPrefix(r.URL.Path, "/api/v1/persistentvolumes/"):
		name := strings.TrimPrefix(r.URL.Path, "/api/v1/persistentvolumes/")
		f.handleClusterItem(w, r, name, f.persistentVols, &f.deletedPVCount)
	default:
		t.Logf("unhandled mock request: %s %s", r.Method, r.URL.String())
		http.NotFound(w, r)
	}
}

func (f *fakeChurnAPI) handleNamespacesCollection(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method {
	case http.MethodGet:
		if f.failListNS {
			writeKubeStatus(w, http.StatusInternalServerError, "InternalError", "injected list failure")
			return
		}
		sel, _ := labels.Parse(r.URL.Query().Get("labelSelector"))
		var items []corev1.Namespace
		for _, ns := range f.namespaces {
			if sel.Matches(labels.Set(ns.Labels)) {
				items = append(items, ns)
			}
		}
		_ = json.NewEncoder(w).Encode(corev1.NamespaceList{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "NamespaceList"},
			Items:    items,
		})
	case http.MethodPost:
		var ns corev1.Namespace
		if err := json.NewDecoder(r.Body).Decode(&ns); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if _, exists := f.namespaces[ns.Name]; exists {
			writeKubeStatus(w, http.StatusConflict, "AlreadyExists", "already exists")
			return
		}
		ns.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: churnTestNamespaceKind}
		f.namespaces[ns.Name] = ns
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(ns)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeChurnAPI) handleNamespacedPath(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	restPath := strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/")
	parts := strings.Split(restPath, "/")
	nsName := parts[0]

	if len(parts) == 1 {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			ns, ok := f.namespaces[nsName]
			if !ok {
				writeKubeStatus(w, http.StatusNotFound, "NotFound", "namespace not found")
				return
			}
			_ = json.NewEncoder(w).Encode(ns)
		case http.MethodPatch:
			ns, ok := f.namespaces[nsName]
			if !ok {
				writeKubeStatus(w, http.StatusNotFound, "NotFound", "namespace not found")
				return
			}
			var patch map[string]any
			if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			applyLabelPatch(&ns.ObjectMeta, patch)
			ns.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: churnTestNamespaceKind}
			f.namespaces[nsName] = ns
			_ = json.NewEncoder(w).Encode(ns)
		case http.MethodDelete:
			if _, ok := f.namespaces[nsName]; !ok {
				writeKubeStatus(w, http.StatusNotFound, "NotFound", "namespace not found")
				return
			}
			delete(f.namespaces, nsName)
			f.deletedNSCount++
			f.deletedCMCount += len(f.configMaps[nsName])
			delete(f.configMaps, nsName)
			_ = json.NewEncoder(w).Encode(metav1.Status{
				TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
				Status:   metav1.StatusSuccess,
			})
		default:
			t.Logf("unhandled ns item request: %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
		return
	}

	if len(parts) == 2 && parts[1] == churnTestConfigMapsResource {
		f.handleConfigMapsCollection(w, r, nsName)
		return
	}
	t.Logf("unhandled namespaced path: %s %s", r.Method, r.URL.String())
	http.NotFound(w, r)
}

func (f *fakeChurnAPI) handleConfigMapsCollection(w http.ResponseWriter, r *http.Request, nsName string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var obj unstructured.Unstructured
	if err := json.Unmarshal(body, &obj.Object); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if f.configMaps[nsName] == nil {
		f.configMaps[nsName] = make(map[string]unstructured.Unstructured)
	}
	if _, exists := f.configMaps[nsName][obj.GetName()]; exists {
		f.duplicateCreates++
		writeKubeStatus(w, http.StatusConflict, "AlreadyExists", "already exists")
		return
	}
	f.configMaps[nsName][obj.GetName()] = obj
	f.createdCMSets = append(f.createdCMSets, fmt.Sprintf("%s/%s:iter=%s", nsName, obj.GetName(), obj.GetLabels()[config.KubeBurnerLabelJobIteration]))
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(obj.Object)
}

func (f *fakeChurnAPI) handleClusterCollection(w http.ResponseWriter, r *http.Request, store map[string]unstructured.Unstructured, deleteCount *int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method {
	case http.MethodGet:
		sel, _ := labels.Parse(r.URL.Query().Get("labelSelector"))
		var items []map[string]any
		for _, item := range store {
			if sel.Matches(labels.Set(item.GetLabels())) {
				items = append(items, item.Object)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"apiVersion": "v1",
			"kind":       "PersistentVolumeList",
			"items":      items,
		})
	case http.MethodPost:
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var obj unstructured.Unstructured
		if err := json.Unmarshal(body, &obj.Object); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if _, exists := store[obj.GetName()]; exists {
			f.duplicateCreates++
			writeKubeStatus(w, http.StatusConflict, "AlreadyExists", "already exists")
			return
		}
		store[obj.GetName()] = obj
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(obj.Object)
	case http.MethodDelete:
		sel, _ := labels.Parse(r.URL.Query().Get("labelSelector"))
		for name, item := range store {
			if sel.Matches(labels.Set(item.GetLabels())) {
				delete(store, name)
				*deleteCount++
			}
		}
		_ = json.NewEncoder(w).Encode(metav1.Status{Status: metav1.StatusSuccess})
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeChurnAPI) handleClusterItem(w http.ResponseWriter, r *http.Request, name string, store map[string]unstructured.Unstructured, deleteCount *int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method {
	case http.MethodGet:
		item, ok := store[name]
		if !ok {
			writeKubeStatus(w, http.StatusNotFound, "NotFound", "not found")
			return
		}
		_ = json.NewEncoder(w).Encode(item.Object)
	case http.MethodPatch:
		item, ok := store[name]
		if !ok {
			writeKubeStatus(w, http.StatusNotFound, "NotFound", "not found")
			return
		}
		var patch map[string]any
		if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		lbls := item.GetLabels()
		if lbls == nil {
			lbls = make(map[string]string)
		}
		if metaMap, ok := patch["metadata"].(map[string]any); ok {
			if patchLabels, ok := metaMap["labels"].(map[string]any); ok {
				for k, v := range patchLabels {
					if s, ok := v.(string); ok {
						lbls[k] = s
					}
				}
			}
		}
		item.SetLabels(lbls)
		store[name] = item
		_ = json.NewEncoder(w).Encode(item.Object)
	case http.MethodDelete:
		if _, ok := store[name]; !ok {
			writeKubeStatus(w, http.StatusNotFound, "NotFound", "not found")
			return
		}
		delete(store, name)
		*deleteCount++
		_ = json.NewEncoder(w).Encode(metav1.Status{Status: metav1.StatusSuccess})
	default:
		http.NotFound(w, r)
	}
}

func applyLabelPatch(meta *metav1.ObjectMeta, patch map[string]any) {
	if meta.Labels == nil {
		meta.Labels = make(map[string]string)
	}
	if metaMap, ok := patch["metadata"].(map[string]any); ok {
		if patchLabels, ok := metaMap["labels"].(map[string]any); ok {
			for k, v := range patchLabels {
				if s, ok := v.(string); ok {
					meta.Labels[k] = s
				}
			}
		}
	}
}

func writeKubeStatus(w http.ResponseWriter, code int, reason metav1.StatusReason, msg string) {
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(metav1.Status{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
		Status:   metav1.StatusFailure,
		Message:  msg,
		Reason:   reason,
		Code:     int32(code),
	})
}

func newChurnTestExecutor(t *testing.T, srv *httptest.Server, job config.Job) *JobExecutor {
	t.Helper()
	restCfg := &rest.Config{
		Host: srv.URL,
		ContentConfig: rest.ContentConfig{
			ContentType: "application/json",
		},
	}
	clientSet, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		t.Fatalf("new clientset: %v", err)
	}
	dynClient, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		t.Fatalf("new dynamic client: %v", err)
	}

	cmGVK := schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}
	cmSpec := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm-{{.Iteration}}\n")
	pvGVK := schema.GroupVersionKind{Group: "", Version: "v1", Kind: "PersistentVolume"}
	pvSpec := []byte("apiVersion: v1\nkind: PersistentVolume\nmetadata:\n  name: pv-{{.Iteration}}\n")

	return &JobExecutor{
		Job:               job,
		uuid:              "test-uuid",
		runid:             "test-runid",
		createdNamespaces: make(map[string]bool),
		limiter:           rate.NewLimiter(rate.Inf, 1),
		waitLimiter:       rate.NewLimiter(rate.Inf, 1),
		nsRequired:        true,
		clientSet:         clientSet,
		restConfig:        restCfg,
		dynamicClient:     dynClient,
		mapper:            newRESTMapper(restCfg),
		hookManager:       NewHookManager(context.Background(), len(job.Hooks), nil),
		objects: []*object{
			{
				Object:     config.Object{Replicas: 1, RepeatEveryNIterations: 1, ObjectTemplate: "cm.yaml"},
				objectSpec: cmSpec,
				gvr:        schema.GroupVersionResource{Group: "", Version: "v1", Resource: churnTestConfigMapsResource},
				gvk:        &cmGVK,
				namespaced: true,
			},
			{
				Object:     config.Object{Replicas: 1, RepeatEveryNIterations: 1, ObjectTemplate: "pv.yaml"},
				objectSpec: pvSpec,
				gvr:        schema.GroupVersionResource{Group: "", Version: "v1", Resource: "persistentvolumes"},
				gvk:        &pvGVK,
				namespaced: false,
			},
		},
	}
}

func TestChurnNamespacesRestoresAllIterationsAndRunsAfterChurnHooks(t *testing.T) {
	api := newFakeChurnAPI()
	srv := api.server(t)
	markerFile := filepath.Join(t.TempDir(), "hooks.log")

	job := config.Job{
		Name:                   "churn-multi-iter",
		JobType:                config.CreationJob,
		JobIterations:          4,
		IterationsPerNamespace: 2,
		NamespacedIterations:   true,
		Namespace:              churnTestNamespace,
		MaxWaitTimeout:         5 * time.Second,
		ChurnConfig: config.ChurnConfig{
			Mode:    config.ChurnNamespaces,
			Cycles:  1,
			Percent: 50, // 1 of 2 namespaces (2 iterations)
		},
		Hooks: []config.Hook{
			{When: config.BeforeChurn, Cmd: []string{"/bin/sh", "-c", "echo beforeChurn >> " + markerFile}},
			{When: config.AfterChurn, Cmd: []string{"/bin/sh", "-c", "echo afterChurn >> " + markerFile}},
		},
	}

	ex := newChurnTestExecutor(t, srv, job)
	ctx := context.Background()
	if errs := ex.RunCreateJob(ctx, 0, job.JobIterations); len(errs) > 0 {
		t.Fatalf("initial RunCreateJob errors: %v", errs)
	}
	if errs := ex.RunCreateJobWithChurn(ctx); len(errs) > 0 {
		t.Fatalf("RunCreateJobWithChurn errors: %v", errs)
	}

	api.mu.Lock()
	defer api.mu.Unlock()

	if api.deletedNSCount != 1 {
		t.Fatalf("deletedNSCount = %d, want 1", api.deletedNSCount)
	}
	if api.deletedCMCount != 2 {
		t.Fatalf("deletedCMCount = %d, want 2", api.deletedCMCount)
	}
	if api.deletedPVCount != 2 {
		t.Fatalf("deletedPVCount = %d, want 2 (matching iterations in churned namespace)", api.deletedPVCount)
	}
	if api.duplicateCreates != 0 {
		t.Fatalf("duplicateCreates = %d, want 0", api.duplicateCreates)
	}
	for nsIdx, expectedIters := range map[string][]string{"bench-0": {"0", "1"}, "bench-1": {"2", "3"}} {
		cms := api.configMaps[nsIdx]
		if len(cms) != len(expectedIters) {
			t.Fatalf("namespace %s has %d configmaps, want %d", nsIdx, len(cms), len(expectedIters))
		}
		for _, iter := range expectedIters {
			cm, ok := cms["cm-"+iter]
			if !ok {
				t.Fatalf("namespace %s missing recreated configmap cm-%s", nsIdx, iter)
			}
			if gotIter := cm.GetLabels()[config.KubeBurnerLabelJobIteration]; gotIter != iter {
				t.Fatalf("cm-%s iteration label = %q, want %q", iter, gotIter, iter)
			}
		}
	}
	if len(api.persistentVols) != 4 {
		t.Fatalf("persistentVols count = %d, want 4", len(api.persistentVols))
	}

	hookLog, err := os.ReadFile(markerFile)
	if err != nil {
		t.Fatalf("read hook marker: %v", err)
	}
	if got := strings.Fields(string(hookLog)); !slices.Equal(got, []string{"beforeChurn", "afterChurn"}) {
		t.Fatalf("churn hook execution order = %v, want [beforeChurn afterChurn]", got)
	}
}

func TestChurnNamespacesNonNamespacedRestoresAllIterations(t *testing.T) {
	api := newFakeChurnAPI()
	srv := api.server(t)

	job := config.Job{
		Name:                 "churn-shared-ns",
		JobType:              config.CreationJob,
		JobIterations:        3,
		NamespacedIterations: false,
		Namespace:            "shared-bench",
		MaxWaitTimeout:       5 * time.Second,
		ChurnConfig: config.ChurnConfig{
			Mode:    config.ChurnNamespaces,
			Cycles:  1,
			Percent: 100,
		},
	}

	ex := newChurnTestExecutor(t, srv, job)
	ctx := context.Background()
	if errs := ex.RunCreateJob(ctx, 0, job.JobIterations); len(errs) > 0 {
		t.Fatalf("initial RunCreateJob errors: %v", errs)
	}
	if errs := ex.RunCreateJobWithChurn(ctx); len(errs) > 0 {
		t.Fatalf("RunCreateJobWithChurn errors: %v", errs)
	}

	api.mu.Lock()
	defer api.mu.Unlock()

	if api.deletedNSCount != 1 || api.deletedCMCount != 3 || api.deletedPVCount != 3 {
		t.Fatalf("unexpected delete counts ns=%d cm=%d pv=%d", api.deletedNSCount, api.deletedCMCount, api.deletedPVCount)
	}
	if len(api.configMaps["shared-bench"]) != 3 {
		t.Fatalf("shared-bench configmaps = %d, want 3 recreated iterations", len(api.configMaps["shared-bench"]))
	}
	if len(api.persistentVols) != 3 {
		t.Fatalf("persistentVols = %d, want 3 recreated iterations", len(api.persistentVols))
	}
}

func TestChurnNamespacesHandlesListErrorAndEmptyList(t *testing.T) {
	api := newFakeChurnAPI()
	api.failListNS = true
	srv := api.server(t)

	job := config.Job{
		Name:      "churn-err",
		JobType:   config.CreationJob,
		Namespace: churnTestNamespace,
		ChurnConfig: config.ChurnConfig{
			Mode:    config.ChurnNamespaces,
			Cycles:  1,
			Percent: 50,
		},
	}
	ex := newChurnTestExecutor(t, srv, job)
	if errs := ex.RunCreateJobWithChurn(context.Background()); len(errs) == 0 {
		t.Fatal("expected error when namespace list fails, got nil")
	}

	api.mu.Lock()
	api.failListNS = false
	api.mu.Unlock()
	if errs := ex.RunCreateJobWithChurn(context.Background()); len(errs) != 0 {
		t.Fatalf("expected nil errors on empty namespace list, got %v", errs)
	}
}

func TestChurnNamespacesRespectsContextCancellationDuringDelay(t *testing.T) {
	api := newFakeChurnAPI()
	srv := api.server(t)

	job := config.Job{
		Name:                   "churn-cancel",
		JobType:                config.CreationJob,
		JobIterations:          2,
		IterationsPerNamespace: 1,
		NamespacedIterations:   true,
		Namespace:              churnTestNamespace,
		MaxWaitTimeout:         5 * time.Second,
		ChurnConfig: config.ChurnConfig{
			Mode:        config.ChurnNamespaces,
			Cycles:      1,
			Percent:     50,
			DeleteDelay: 5 * time.Second,
		},
	}

	ex := newChurnTestExecutor(t, srv, job)
	if errs := ex.RunCreateJob(context.Background(), 0, job.JobIterations); len(errs) > 0 {
		t.Fatalf("initial RunCreateJob errors: %v", errs)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	_ = ex.RunCreateJobWithChurn(ctx)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("churnNamespaces ignored context cancellation during DeleteDelay (took %v)", elapsed)
	}

	api.mu.Lock()
	defer api.mu.Unlock()
	if totalNS := len(api.namespaces); totalNS != 1 {
		t.Fatalf("namespaces after cancel during DeleteDelay = %d, want 1 (must not recreate after cancel)", totalNS)
	}
}
