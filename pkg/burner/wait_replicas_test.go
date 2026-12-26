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
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"golang.org/x/time/rate"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func TestWaitForZeroReplicas(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// The API leaves readyReplicas out when it is zero.
		io.WriteString(w, `{"apiVersion":"apps/v1","kind":"DeploymentList","items":[{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"d"},"spec":{"replicas":0},"status":{}}]}`)
	}))
	defer server.Close()
	ex := JobExecutor{
		dynamicClient: dynamic.NewForConfigOrDie(&rest.Config{Host: server.URL}),
		waitLimiter:   rate.NewLimiter(rate.Inf, 1),
	}
	ex.MaxWaitTimeout = 2 * time.Second
	obj := &object{gvr: schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}}
	if err := ex.waitForReplicas(context.Background(), "ns", obj, waitStatusMap[Deployment], ""); err != nil {
		t.Fatal(err)
	}
}
