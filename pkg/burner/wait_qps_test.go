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
	"testing"
	"time"

	"k8s.io/client-go/rest"
)

func TestWaitWithQPSBelowOne(t *testing.T) {
	ex := JobExecutor{restConfig: &rest.Config{QPS: 0.5}, createdNamespaces: map[string]bool{"ns": true}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runWaitList(context.Background(), []JobExecutor{ex})
		ex.waitForCompletion(context.Background(), 0, 1, "ns", map[string]bool{})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("wait step deadlocked")
	}
}
