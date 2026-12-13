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
	"sync"
	"testing"

	"github.com/cloud-bulldozer/go-commons/v2/indexers"
	"github.com/kube-burner/kube-burner/v2/pkg/config"
	"github.com/kube-burner/kube-burner/v2/pkg/measurements"
)

type stageRecorder struct {
	stages []config.JobStage
}

func (r *stageRecorder) Start(*sync.WaitGroup) error               { return nil }
func (r *stageRecorder) Stop() error                               { return nil }
func (r *stageRecorder) Collect(*sync.WaitGroup)                   {}
func (r *stageRecorder) IsCompatible() bool                        { return true }
func (r *stageRecorder) Index(string, map[string]indexers.Indexer) {}
func (r *stageRecorder) GetMetrics() *sync.Map                     { return &sync.Map{} }
func (r *stageRecorder) OnJobStage(stage config.JobStage)          { r.stages = append(r.stages, stage) }

// TestNewMidPointTracker verifies the number of objects the create phase creates
func TestNewMidPointTracker(t *testing.T) {
	tests := []struct {
		name          string
		objects       []*object
		jobIterations int
		expected      int
	}{
		{
			name:          "runOnce",
			objects:       []*object{{Object: config.Object{Replicas: 2, RunOnce: true, RepeatEveryNIterations: 1}}},
			jobIterations: 5,
			expected:      2,
		},
		{
			name:          "everyIteration",
			objects:       []*object{{Object: config.Object{Replicas: 2, RepeatEveryNIterations: 1}}},
			jobIterations: 5,
			expected:      10,
		},
		{
			name:          "repeatEveryNIterations",
			objects:       []*object{{Object: config.Object{Replicas: 1, RepeatEveryNIterations: 3}}},
			jobIterations: 9,
			expected:      3,
		},
		{
			name:          "repeatEveryNIterationsPartialIteration",
			objects:       []*object{{Object: config.Object{Replicas: 1, RepeatEveryNIterations: 3}}},
			jobIterations: 10,
			expected:      4,
		},
		{
			name:          "repeatEveryNIterationsReplicas",
			objects:       []*object{{Object: config.Object{Replicas: 2, RepeatEveryNIterations: 3}}},
			jobIterations: 10,
			expected:      8,
		},
		{
			name:          "runOnceRepeatEveryNIterations",
			objects:       []*object{{Object: config.Object{Replicas: 2, RunOnce: true, RepeatEveryNIterations: 3}}},
			jobIterations: 9,
			expected:      2,
		},
		{
			name: "multipleObjects",
			objects: []*object{
				{Object: config.Object{Replicas: 1, RunOnce: true, RepeatEveryNIterations: 1}},
				{Object: config.Object{Replicas: 2, RepeatEveryNIterations: 3}},
			},
			jobIterations: 9,
			expected:      7,
		},
		{
			name: "multiDocumentTemplate",
			objects: []*object{
				{Object: config.Object{Replicas: 1, RepeatEveryNIterations: 1}, documentIndex: 0},
				{Object: config.Object{Replicas: 1, RepeatEveryNIterations: 1}, documentIndex: 1},
			},
			jobIterations: 5,
			expected:      10,
		},
		{
			name:          "zeroReplicas",
			objects:       []*object{{Object: config.Object{Replicas: 0, RepeatEveryNIterations: 1}}},
			jobIterations: 5,
			expected:      0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tracker := newMidPointTracker(tt.objects, tt.jobIterations)
			if tracker.totalReplicas != tt.expected {
				t.Fatalf("expected totalReplicas=%d, got %d", tt.expected, tracker.totalReplicas)
			}
		})
	}
}

// TestMidPointFiresWithRepeatEveryNIterations verifies MidPoint fires halfway
// through a job that creates its objects every Nth iteration
func TestMidPointFiresWithRepeatEveryNIterations(t *testing.T) {
	recorder := &stageRecorder{}
	ex := &JobExecutor{
		midPoint:      newMidPointTracker([]*object{{Object: config.Object{Replicas: 1, RepeatEveryNIterations: 2}}}, 10),
		stageNotifier: &measurements.Measurements{MeasurementsMap: map[string]measurements.Measurement{"recorder": recorder}},
	}
	// The object is created at iterations 0, 2, 4, 6 and 8
	ex.notifyMidpoint()
	if len(recorder.stages) != 0 {
		t.Fatalf("expected no stage after 1 of 5 creates, got %d", len(recorder.stages))
	}
	ex.notifyMidpoint()
	if len(recorder.stages) != 1 || recorder.stages[0] != config.MidPoint {
		t.Fatalf("expected the midPoint stage after 2 of 5 creates, got %v", recorder.stages)
	}
	for i := 0; i < 3; i++ {
		ex.notifyMidpoint()
	}
	if len(recorder.stages) != 1 {
		t.Fatalf("expected the midPoint stage once, got %d stages", len(recorder.stages))
	}
}
