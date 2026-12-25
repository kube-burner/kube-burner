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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kube-burner/kube-burner/v2/pkg/config"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func TestVerifyRetriesFromFirstPage(t *testing.T) {
	failed := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("continue") == "" {
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"PodList","metadata":{"continue":"page2"},"items":[{"apiVersion":"v1","kind":"Pod","metadata":{"name":"pod-1"}}]}`))
			return
		}
		if !failed {
			failed = true
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"PodList","metadata":{},"items":[{"apiVersion":"v1","kind":"Pod","metadata":{"name":"pod-2"}}]}`))
	}))
	defer server.Close()

	ex := JobExecutor{
		Job:           config.Job{JobIterations: 1},
		dynamicClient: dynamic.NewForConfigOrDie(&rest.Config{Host: server.URL}),
		objects: []*object{{
			Object: config.Object{Replicas: 2},
			gvr:    corev1.SchemeGroupVersion.WithResource("pods"),
		}},
	}
	if !ex.Verify(t.Context(), nil) {
		t.Error("expected both pods to be counted after a failed page")
	}
}
