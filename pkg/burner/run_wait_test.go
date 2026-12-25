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

func TestRunFailsOnGlobalWaitTimeout(t *testing.T) {
	// A Deployment that never gets a ready replica.
	const deployment = `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"d","namespace":"ns"},"spec":{"replicas":1},"status":{}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
			if strings.HasSuffix(r.URL.Path, "/deployments") {
				io.WriteString(w, deployment)
			} else {
				io.WriteString(w, `{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"ns"},"status":{"phase":"Active"}}`)
			}
			return
		}
		switch r.URL.Path {
		case "/version":
			io.WriteString(w, `{"major":"1","minor":"34"}`)
		case "/api":
			io.WriteString(w, `{"kind":"APIVersions","versions":["v1"]}`)
		case "/api/v1":
			io.WriteString(w, `{"kind":"APIResourceList","groupVersion":"v1","resources":[{"name":"namespaces","kind":"Namespace","verbs":["create"]}]}`)
		case "/apis":
			io.WriteString(w, `{"kind":"APIGroupList","groups":[{"name":"apps","versions":[{"groupVersion":"apps/v1","version":"v1"}],"preferredVersion":{"groupVersion":"apps/v1","version":"v1"}}]}`)
		case "/apis/apps/v1":
			io.WriteString(w, `{"kind":"APIResourceList","groupVersion":"apps/v1","resources":[{"name":"deployments","kind":"Deployment","namespaced":true,"verbs":["create","list"]}]}`)
		case "/api/v1/namespaces/ns":
			io.WriteString(w, `{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"ns"},"status":{"phase":"Active"}}`)
		default:
			if strings.HasSuffix(r.URL.Path, "/deployments") {
				io.WriteString(w, `{"apiVersion":"apps/v1","kind":"DeploymentList","items":[`+deployment+`]}`)
			} else {
				io.WriteString(w, `{"kind":"List","apiVersion":"v1","items":[]}`)
			}
		}
	}))
	defer server.Close()

	dir := t.TempDir()
	kubeconfig := filepath.Join(dir, "kubeconfig")
	template := filepath.Join(dir, "deployment.yml")
	for path, content := range map[string]string{
		kubeconfig: "apiVersion: v1\nkind: Config\ncurrent-context: c\nclusters: [{name: c, cluster: {server: " + server.URL + "}}]\nusers: [{name: u, user: {}}]\ncontexts: [{name: c, context: {cluster: c, user: u}}]\n",
		template:   "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: d\nspec:\n  replicas: 1\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	spec := config.Spec{
		GlobalConfig: config.GlobalConfig{Timeout: 30 * time.Second, RequestTimeout: 5 * time.Second, WaitWhenFinished: true},
		Jobs: []config.Job{{
			Name: "j", JobType: config.CreationJob, JobIterations: 1, Namespace: "ns", QPS: 5, Burst: 5,
			MaxWaitTimeout: 2 * time.Second,
			Objects:        []config.Object{{ObjectTemplate: template, Replicas: 1, Wait: true, RepeatEveryNIterations: 1}},
		}},
	}
	rc, err := Run(spec, config.NewKubeClientProvider(kubeconfig, ""), metrics.Scraper{IndexerList: map[string]indexers.Indexer{}}, nil, nil)
	if rc != 1 || err == nil || !strings.Contains(err.Error(), "timeout occurred") {
		t.Fatalf("want rc 1 with the wait timeout, got rc %d, error %v", rc, err)
	}
}
