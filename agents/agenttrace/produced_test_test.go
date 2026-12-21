/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package agenttrace

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestProducedTestInvocation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		tool    string
		result  map[string]any
		want    []ProducedTestInvocation
	}{
		{name: "disabled until schema rollout", tool: "run_test", result: map[string]any{"test_id": 17, "subject": "build", "status": "running"}},
		{name: "running", enabled: true, tool: "run_test", result: map[string]any{"test_id": 17, "subject": "build", "status": "running"}, want: []ProducedTestInvocation{{ToolCallID: "actual-call", TestID: 17, Subject: "build"}}},
		{name: "completed failed job still has identity", enabled: true, tool: "run_test", result: map[string]any{"test_id": 18, "subject": "oracle", "status": "completed", "execution_error": "execution failed"}, want: []ProducedTestInvocation{{ToolCallID: "actual-call", TestID: 18, Subject: "oracle"}}},
		{name: "preallocation error", enabled: true, tool: "run_test", result: map[string]any{"error": "selection failed"}},
		{name: "wait echo", enabled: true, tool: "wait_test", result: map[string]any{"test_id": 17, "subject": "build", "status": "completed"}},
		{name: "kill echo", enabled: true, tool: "kill_test", result: map[string]any{"test_id": 17, "subject": "build", "status": "completed"}},
		{name: "string is not actual native ID", enabled: true, tool: "run_test", result: map[string]any{"test_id": "17", "subject": "build", "status": "running"}},
		{name: "float is not actual native ID", enabled: true, tool: "run_test", result: map[string]any{"test_id": 17.0, "subject": "build", "status": "running"}},
		{name: "zero is not allocated", enabled: true, tool: "run_test", result: map[string]any{"test_id": 0, "subject": "build", "status": "running"}},
		{name: "negative is not allocated", enabled: true, tool: "run_test", result: map[string]any{"test_id": -1, "subject": "build", "status": "running"}},
		{name: "unknown subject", enabled: true, tool: "run_test", result: map[string]any{"test_id": 17, "subject": "other", "status": "running"}},
		{name: "missing status", enabled: true, tool: "run_test", result: map[string]any{"test_id": 17, "subject": "build"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.enabled {
				ctx = WithTestInvocationRecording(ctx, true)
			}
			tr := newTrace[string](ctx, "private prompt")
			turn := tr.BeginTurn(4, SystemOpenAI, "model")
			turn.RecordTokens(13, 7)
			turn.RecordProducedTestInvocation("actual-call", tc.tool, tc.result)
			turn.End()
			got := tr.Turns[0]
			if diff := cmp.Diff(tc.want, got.ProducedTestInvocations); diff != "" {
				t.Errorf("produced identities (-want +got):\n%s", diff)
			}
			if got.Index != 4 || got.InputTokens != 13 || got.OutputTokens != 7 {
				t.Errorf("turn identity/tokens changed: got = %+v", got)
			}
			raw, err := json.Marshal(tr)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := bytes.Contains(raw, []byte("produced_test_invocations")), len(tc.want) > 0; got != want {
				t.Errorf("identity emission: got = %t, want = %t", got, want)
			}
			structural, err := json.Marshal(got.ProducedTestInvocations)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(structural, []byte("execution failed")) || bytes.Contains(structural, []byte("private prompt")) {
				t.Error("structural identity leaked payload content")
			}
		})
	}
}

func TestProducedTestInvocationConcurrentOrder(t *testing.T) {
	tr := newTrace[string](WithTestInvocationRecording(t.Context(), true), "")
	turn := tr.BeginTurn(2, SystemOpenAI, "model")
	var wg sync.WaitGroup
	want := make([]ProducedTestInvocation, 16)
	for i := range 16 {
		id := fmt.Sprintf("call_%02d", i)
		want[i] = ProducedTestInvocation{ToolCallID: id, TestID: i + 1, Subject: "build"}
		wg.Go(func() {
			turn.RecordProducedTestInvocation(id, "run_test", map[string]any{"test_id": i + 1, "subject": "build", "status": "running"})
		})
	}
	wg.Wait()
	turn.End()
	if diff := cmp.Diff(want, tr.Turns[0].ProducedTestInvocations); diff != "" {
		t.Errorf("produced identities (-want +got):\n%s", diff)
	}
}

func TestProducedTestInvocationIsolation(t *testing.T) {
	tr := newTrace[string](WithTestInvocationRecording(t.Context(), true), "")
	result := map[string]any{"test_id": 23, "subject": "build", "status": "running"}
	turn := tr.BeginTurn(7, SystemOpenAI, "model")
	turn.RecordProducedTestInvocation("created", "run_test", result)
	result["test_id"] = 999
	result["subject"] = "oracle"
	turn.End()

	next := tr.BeginTurn(8, SystemOpenAI, "model")
	next.RecordProducedTestInvocation("echo", "wait_test", result)
	next.End()
	want := []ProducedTestInvocation{{ToolCallID: "created", TestID: 23, Subject: "build"}}
	if diff := cmp.Diff(want, tr.Turns[0].ProducedTestInvocations); diff != "" {
		t.Errorf("input-map isolation (-want +got):\n%s", diff)
	}
	if got := len(tr.Turns[1].ProducedTestInvocations); got != 0 {
		t.Errorf("next-turn identities: got = %d, want = 0", got)
	}
	raw, err := json.Marshal(tr.Turns[0])
	if err != nil {
		t.Fatal(err)
	}
	var clone RecordedTurn
	if err := json.Unmarshal(raw, &clone); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(want, clone.ProducedTestInvocations); diff != "" {
		t.Fatalf("identity round trip (-want +got):\n%s", diff)
	}
	clone.ProducedTestInvocations[0].TestID = 456
	if diff := cmp.Diff(want, tr.Turns[0].ProducedTestInvocations); diff != "" {
		t.Errorf("JSON clone isolation (-want +got):\n%s", diff)
	}
}

func TestPayloadOptInDoesNotEnableTestIdentities(t *testing.T) {
	tr := newTrace[string](WithPayloadsEnabled(t.Context(), true), "")
	turn := tr.BeginTurn(0, SystemOpenAI, "model")
	turn.RecordProducedTestInvocation("created", "run_test", map[string]any{"test_id": 23, "subject": "build", "status": "running"})
	turn.End()
	raw, err := json.Marshal(tr)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("produced_test_invocations")) {
		t.Error("payload opt-in enabled schema-gated identities")
	}
}
