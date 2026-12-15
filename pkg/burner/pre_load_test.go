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
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kube-burner/kube-burner/v2/pkg/config"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func TestPreloadCleanupOnDaemonSetFailure(t *testing.T) {
	ctx := context.Background()
	client := fake.NewClientset()
	other := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "other-preload",
		Labels: map[string]string{
			config.KubeBurnerLabelJob: "preload", config.KubeBurnerLabelUUID: "run-b",
		},
	}}
	if _, err := client.CoreV1().Namespaces().Create(ctx, other, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	client.PrependReactor("create", "daemonsets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("daemonset creation failed")
	})
	job := JobExecutor{
		Job:     config.Job{PreLoadPeriod: time.Minute},
		uuid:    "run-a",
		objects: []*object{{objectSpec: []byte("apiVersion: v1\nkind: Pod\nspec:\n  containers:\n  - name: test\n    image: test")}},
	}
	err := preLoadImages(ctx, job, client)
	if err == nil || !strings.Contains(err.Error(), "daemonset creation failed") {
		t.Fatalf("expected DaemonSet creation error, got %v", err)
	}
	if _, err := client.CoreV1().Namespaces().Get(ctx, preLoadNs, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected preload namespace to be deleted, got %v", err)
	}
	if _, err := client.CoreV1().Namespaces().Get(ctx, other.Name, metav1.GetOptions{}); err != nil {
		t.Fatalf("expected other run's namespace to remain: %v", err)
	}
}
