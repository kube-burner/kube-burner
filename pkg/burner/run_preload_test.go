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
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloud-bulldozer/go-commons/v2/indexers"
	"github.com/kube-burner/kube-burner/v2/pkg/config"
	"github.com/kube-burner/kube-burner/v2/pkg/util/metrics"
)

func TestRunReturnsPreloadError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// The namespace can be created, the DaemonSet cannot.
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/namespaces" {
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"kind":"Namespace","apiVersion":"v1","metadata":{"name":"preload"}}`)
			return
		}
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","message":"forbidden","code":403}`)
			return
		}
		switch r.URL.Path {
		case "/version":
			io.WriteString(w, `{"major":"1","minor":"34"}`)
		case "/api":
			io.WriteString(w, `{"kind":"APIVersions","versions":["v1"]}`)
		case "/api/v1":
			io.WriteString(w, `{"kind":"APIResourceList","groupVersion":"v1","resources":[{"name":"pods","kind":"Pod","namespaced":true,"verbs":["create"]}]}`)
		case "/apis":
			io.WriteString(w, `{"kind":"APIGroupList","groups":[]}`)
		default:
			io.WriteString(w, `{"kind":"List","apiVersion":"v1","items":[]}`)
		}
	}))
	defer server.Close()

	dir := t.TempDir()
	kubeconfig := filepath.Join(dir, "kubeconfig")
	pod := filepath.Join(dir, "pod.yml")
	for path, content := range map[string]string{
		kubeconfig: "apiVersion: v1\nkind: Config\ncurrent-context: c\nclusters: [{name: c, cluster: {server: " + server.URL + "}}]\nusers: [{name: u, user: {}}]\ncontexts: [{name: c, context: {cluster: c, user: u}}]\n",
		pod:        "apiVersion: v1\nkind: Pod\nmetadata:\n  name: p\nspec:\n  containers:\n  - name: c\n    image: test\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	spec := config.Spec{
		GlobalConfig: config.GlobalConfig{Timeout: 20 * time.Second, RequestTimeout: 5 * time.Second},
		Jobs: []config.Job{{
			Name: "j", JobType: config.CreationJob, JobIterations: 1, Namespace: "ns", QPS: 5, Burst: 5,
			PreLoadImages: true, PreLoadPeriod: time.Second,
			Objects: []config.Object{{ObjectTemplate: pod, Replicas: 1}},
		}},
	}
	start := time.Now()
	rc, err := Run(spec, config.NewKubeClientProvider(kubeconfig, ""), metrics.Scraper{IndexerList: map[string]indexers.Indexer{}}, nil, nil)
	if rc != 1 || err == nil || !strings.Contains(err.Error(), "pre-load") {
		t.Fatalf("want rc 1 with the pre-load error, got rc %d, error %v", rc, err)
	}
	if time.Since(start) >= spec.GlobalConfig.Timeout {
		t.Fatal("Run waited for the global timeout")
	}
}
