// Copyright 2027 The Kube-burner Authors.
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

package measurements

import (
	"sync"
	"testing"
	"time"

	"github.com/kube-burner/kube-burner/v2/pkg/config"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

func TestNodeLatencyCollectOnlyReadyNodes(t *testing.T) {
	created := metav1.NewTime(time.Unix(1700000000, 0))
	node := func(name string, status corev1.ConditionStatus) *corev1.Node {
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), CreationTimestamp: created},
			Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionFalse, LastTransitionTime: created},
				{Type: corev1.NodeDiskPressure, Status: corev1.ConditionFalse, LastTransitionTime: created},
				{Type: corev1.NodePIDPressure, Status: corev1.ConditionFalse, LastTransitionTime: created},
				{Type: corev1.NodeReady, Status: status, LastTransitionTime: metav1.NewTime(created.Add(5 * time.Second))},
			}},
		}
	}
	n := &nodeLatency{}
	n.JobConfig = &config.Job{}
	n.ClientSet = fake.NewClientset(
		node("ready", corev1.ConditionTrue),
		node("not-ready", corev1.ConditionFalse),
		node("unknown", corev1.ConditionUnknown),
	)

	var wg sync.WaitGroup
	wg.Add(1)
	n.Collect(&wg)
	n.normalizeLatencies()

	if len(n.NormLatencies) != 1 {
		t.Fatalf("expected one ready node, got %d latency samples", len(n.NormLatencies))
	}
	got := n.NormLatencies[0].(NodeMetric)
	if got.Name != "ready" || got.NodeReadyLatency != 5000 {
		t.Fatalf("expected ready node with 5000 ms latency, got %s with %d ms", got.Name, got.NodeReadyLatency)
	}
}
