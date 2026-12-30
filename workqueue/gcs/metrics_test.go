/*
Copyright 2024 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package gcs

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestPriorityClass(t *testing.T) {
	tests := []struct {
		priority int64
		want     string
	}{
		{priority: 0, want: "0xx"},
		{priority: 1, want: "0xx"},
		{priority: 99, want: "0xx"},
		{priority: 100, want: "1xx"},
		{priority: 199, want: "1xx"},
		{priority: 200, want: "2xx"},
		{priority: 999, want: "9xx"},
		{priority: 1000, want: "10xx"},
		{priority: -1, want: "0xx"},
		{priority: -100, want: "-1xx"},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("priority_%d", tt.priority), func(t *testing.T) {
			got := priorityClass(tt.priority)
			if got != tt.want {
				t.Errorf("priorityClass(%d) = %q, want %q", tt.priority, got, tt.want)
			}
		})
	}
}

func TestEnumerateMaxAttemptsUsesBoundedGauge(t *testing.T) {
	f := &fakeGCS{handler: func(gcsCall) (int, string) {
		return 200, `{"kind":"storage#objects","items":[
			{"kind":"storage#object","bucket":"test-bucket","name":"queued/low","generation":"1","metageneration":"1","metadata":{"attempts":"7"}},
			{"kind":"storage#object","bucket":"test-bucket","name":"in-progress/high","generation":"1","metageneration":"1","metadata":{"attempts":"25"}},
			{"kind":"storage#object","bucket":"test-bucket","name":"dead-letter/higher","generation":"1","metageneration":"1","metadata":{"attempts":"100"}}
		]}`
	}}
	const queueName = "bounded-max-attempts-test"
	wq := NewWorkQueue(newTestClient(t, f), 10, WithName(queueName))
	if _, _, _, err := wq.Enumerate(t.Context()); err != nil {
		t.Fatalf("Enumerate() = %v", err)
	}

	labels := prometheus.Labels{
		"service_name":  baseServiceName,
		"revision_name": baseRevisionName,
		"queue_name":    queueName,
	}
	if got := testutil.ToFloat64(mMaxAttempts.With(labels)); got != 25 {
		t.Errorf("workqueue_max_attempts = %v, want 25", got)
	}
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("Gather() = %v", err)
	}
	for _, family := range families {
		if family.GetName() == "workqueue_task_max_attempts" {
			t.Fatal("workqueue_task_max_attempts must not be registered")
		}
	}
}

func TestEnumerateQueuedKeysByPriorityClass(t *testing.T) {
	const queueName = "queued-by-priority-class-test"
	labels := prometheus.Labels{
		"service_name":  baseServiceName,
		"revision_name": baseRevisionName,
		"queue_name":    queueName,
	}
	classLabels := func(class string) prometheus.Labels {
		l := maps.Clone(labels)
		l["priority_class"] = class
		return l
	}

	// Only eligible queued keys count: the deferred, in-progress and
	// dead-lettered keys at 5xx must not.
	var items string
	f := &fakeGCS{handler: func(gcsCall) (int, string) {
		return http.StatusOK, `{"kind":"storage#objects","items":[` + items + `]}`
	}}
	items = `
		{"kind":"storage#object","bucket":"b","name":"queued/a","generation":"1","metageneration":"1","metadata":{"priority":"00000500"}},
		{"kind":"storage#object","bucket":"b","name":"queued/b","generation":"1","metageneration":"1","metadata":{"priority":"00000542"}},
		{"kind":"storage#object","bucket":"b","name":"queued/c","generation":"1","metageneration":"1"},
		{"kind":"storage#object","bucket":"b","name":"queued/deferred","generation":"1","metageneration":"1","metadata":{"priority":"00000500","not-before":"2999-01-01T00:00:00Z"}},
		{"kind":"storage#object","bucket":"b","name":"in-progress/d","generation":"1","metageneration":"1","metadata":{"priority":"00000500"}},
		{"kind":"storage#object","bucket":"b","name":"dead-letter/e","generation":"1","metageneration":"1","metadata":{"priority":"00000500"}}`
	wq := NewWorkQueue(newTestClient(t, f), 10, WithName(queueName))
	if _, _, _, err := wq.Enumerate(t.Context()); err != nil {
		t.Fatalf("Enumerate() = %v", err)
	}
	if got := testutil.ToFloat64(mQueuedKeysByPriorityClass.With(classLabels("5xx"))); got != 2 {
		t.Errorf("5xx: got = %v, want = 2", got)
	}
	if got := testutil.ToFloat64(mQueuedKeysByPriorityClass.With(classLabels("0xx"))); got != 1 {
		t.Errorf("0xx: got = %v, want = 1", got)
	}
	if got := testutil.ToFloat64(mQueuedKeys.With(labels)); got != 3 {
		t.Errorf("workqueue_queued_keys: got = %v, want = 3", got)
	}

	// A drained class reads 0 rather than vanishing, so a minimum across
	// replicas cannot fall back to a replica still holding an older count.
	items = `{"kind":"storage#object","bucket":"b","name":"queued/c","generation":"1","metageneration":"1"}`
	if _, _, _, err := wq.Enumerate(t.Context()); err != nil {
		t.Fatalf("Enumerate() = %v", err)
	}
	if got := testutil.ToFloat64(mQueuedKeysByPriorityClass.With(classLabels("5xx"))); got != 0 {
		t.Errorf("5xx after drain: got = %v, want = 0", got)
	}
	if got := queueSeries(t, mQueuedKeysByPriorityClass, queueName); got != 2 {
		t.Errorf("series after drain: got = %d, want = 2", got)
	}
}

func TestNewWorkQueueStartsCompletionsAtZero(t *testing.T) {
	queueName := fmt.Sprintf("test-%d", rand.Int64())
	NewWorkQueue(newTestClient(t, &fakeGCS{}), 10, WithName(queueName))

	want := map[string]float64{"success": 0, "dead-lettered": 0}
	if diff := cmp.Diff(want, gatheredCompletions(t, queueName)); diff != "" {
		t.Errorf("completions by status: (-want, +got) = %s", diff)
	}
}

// checkCompletions compares the completions counted for key's queue. A status
// without a series counts as 0.
func checkCompletions(t *testing.T, key *inProgressKey, wantSuccess, wantDeadLettered float64) {
	t.Helper()
	got := gatheredCompletions(t, key.queueName)
	for status, want := range map[string]float64{"success": wantSuccess, "dead-lettered": wantDeadLettered} {
		if got[status] != want {
			t.Errorf("%s completions: got = %v, want = %v", status, got[status], want)
		}
	}
}

// gatheredCompletions reads workqueue_completions_total by status for one
// queue. It spells out the exported names, because SLO filters select on them.
func gatheredCompletions(t *testing.T, queueName string) map[string]float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("Gather() = %v", err)
	}
	got := make(map[string]float64, 2)
	for _, family := range families {
		if family.GetName() != "workqueue_completions_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := make(map[string]string, len(metric.GetLabel()))
			for _, l := range metric.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["queue_name"] == queueName {
				got[labels["status"]] = metric.GetCounter().GetValue()
			}
		}
	}
	return got
}

// Alerts and SLOs select on these bucket edges, so an edge that disappears
// breaks them without an error.
func TestLatencyHistogramsKeepBucketEdges(t *testing.T) {
	labels := prometheus.Labels{
		"service_name":   baseServiceName,
		"revision_name":  baseRevisionName,
		"queue_name":     "bucket-edges-test",
		"priority_class": "0xx",
	}
	completionLabels := maps.Clone(labels)
	completionLabels["status"] = "success"

	for _, tt := range []struct {
		name     string
		observer prometheus.Observer
		want     []float64
	}{{
		name:     "workqueue_process_latency_seconds",
		observer: mWorkLatency.With(labels),
		want:     []float64{.25, .5, 1, 2.5, 5, 10, 20, 30, 45, 60, 120, 240, 300, 480, 600, 960, 1200, 1800, 2700, 3600, 7200, 14400, 28800, 43200, 86400},
	}, {
		name:     "workqueue_wait_latency_seconds",
		observer: mWaitLatency.With(labels),
		want:     []float64{.25, .5, 1, 2.5, 5, 10, 20, 30, 45, 60, 120, 240, 300, 480, 600, 960, 1200, 1800, 2700, 3600, 7200, 14400, 28800, 43200, 86400},
	}, {
		name:     "workqueue_wait_latency_from_scheduled_seconds",
		observer: mWaitLatencyFromScheduled.With(labels),
		want:     []float64{.25, .5, 1, 2.5, 5, 10, 20, 30, 45, 60, 120, 240, 300, 480, 600, 960, 1200, 1800, 2700, 3600, 7200, 10800, 14400, 18000, 21600, 25200, 28800, 32400, 36000, 39600, 43200, 86400},
	}, {
		name:     "workqueue_time_to_completion_seconds",
		observer: mTimeToCompletion.With(completionLabels),
		want:     []float64{5, 10, 20, 30, 45, 60, 120, 240, 300, 480, 600, 960, 1200, 1800, 2700, 3600, 7200, 14400, 28800, 43200, 86400, 172800, 259200},
	}} {
		t.Run(tt.name, func(t *testing.T) {
			tt.observer.Observe(1)
			got := gatheredBucketEdges(t, tt.name)
			for _, edge := range tt.want {
				if !slices.Contains(got, edge) {
					t.Errorf("edge %v is missing, got = %v", edge, got)
				}
			}
			for i := 1; i < len(got); i++ {
				if got[i] <= got[i-1] {
					t.Errorf("edges are not strictly increasing: got = %v", got)
				}
			}
		})
	}
}

func gatheredBucketEdges(t *testing.T, name string) []float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("Gather() = %v", err)
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		buckets := family.GetMetric()[0].GetHistogram().GetBucket()
		edges := make([]float64, 0, len(buckets))
		for _, b := range buckets {
			edges = append(edges, b.GetUpperBound())
		}
		return edges
	}
	t.Fatalf("histogram %q was not gathered", name)
	return nil
}
