/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package agenttrace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"github.com/chainguard-dev/clog"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

type runKey struct{}

// TestTurnSink pins that a context's sink gets every turn as it ends, with no
// payloads recorded, before the trace completes, and with the context the
// trace was started from.
func TestTurnSink(t *testing.T) {
	type got struct {
		run     string
		traceID string
		turn    RecordedTurn
	}
	var gots []got
	ctx := WithTurnSink(context.WithValue(t.Context(), runKey{}, "run-1"), func(ctx context.Context, traceID string, turn RecordedTurn) error {
		run, _ := ctx.Value(runKey{}).(string)
		gots = append(gots, got{run: run, traceID: traceID, turn: turn})
		return nil
	})
	tracer := &mockTracer[string]{traces: new([]*Trace[string])}
	trace := tracer.NewTrace(ctx, "prompt")

	first := trace.BeginTurn(0, "anthropic", "claude-sonnet-5")
	first.RecordTokens(100, 20)
	first.RecordCacheTokens(5000, 300)
	if len(gots) != 0 {
		t.Fatalf("sink before End: got %d turns, want 0", len(gots))
	}
	first.End()
	first.End()

	second := trace.BeginTurn(1, "anthropic", "claude-sonnet-5")
	second.RecordTokens(7, 3)
	second.Fail(errors.New("overloaded"))
	second.End()

	want := []got{{
		run:     "run-1",
		traceID: trace.ID,
		turn: RecordedTurn{
			Index: 0, Model: "claude-sonnet-5", System: "anthropic",
			InputTokens: 100, OutputTokens: 20, CacheReadTokens: 5000, CacheCreationTokens: 300,
		},
	}, {
		run:     "run-1",
		traceID: trace.ID,
		turn: RecordedTurn{
			Index: 1, Model: "claude-sonnet-5", System: "anthropic",
			InputTokens: 7, OutputTokens: 3, Errors: []string{"overloaded"}, Failed: true,
		},
	}}
	opts := []cmp.Option{
		cmp.AllowUnexported(got{}),
		cmpopts.IgnoreFields(RecordedTurn{}, "StartTime", "EndTime"),
	}
	if diff := cmp.Diff(want, gots, opts...); diff != "" {
		t.Errorf("turns (-want, +got):\n%s", diff)
	}
	for _, g := range gots {
		if g.turn.EndTime.IsZero() || g.turn.EndTime.Before(g.turn.StartTime) {
			t.Errorf("turn %d: end time %s, start time %s", g.turn.Index, g.turn.EndTime, g.turn.StartTime)
		}
	}
}

// TestTurnSinkError pins that a failing sink is called once, logs a warning
// naming the turn, and doesn't stop the turn from being recorded on its trace.
func TestTurnSinkError(t *testing.T) {
	var buf bytes.Buffer
	calls := 0
	ctx := clog.WithLogger(t.Context(), clog.New(slog.NewJSONHandler(&buf, nil)))
	ctx = WithTurnSink(ctx, func(context.Context, string, RecordedTurn) error {
		calls++
		return errors.New("boom")
	})
	tracer := &mockTracer[string]{traces: new([]*Trace[string])}
	trace := tracer.NewTrace(ctx, "prompt")
	trace.BeginTurn(3, "anthropic", "claude-sonnet-5").End()

	if calls != 1 {
		t.Errorf("sink calls: got %d, want 1", calls)
	}
	if got := len(trace.Turns); got != 1 {
		t.Errorf("trace turns: got %d, want 1", got)
	}
	type logLine struct {
		Level     string  `json:"level"`
		Msg       string  `json:"msg"`
		TraceID   string  `json:"trace_id"`
		TurnIndex float64 `json:"turn_index"`
		Error     string  `json:"error"`
	}
	var got logLine
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("decoding the log %q: %v", buf.String(), err)
	}
	want := logLine{Level: "WARN", Msg: "agent turn sink dropped", TraceID: trace.ID, TurnIndex: 3, Error: "boom"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("warning (-want, +got):\n%s", diff)
	}
}

// TestTurnSinkCleared pins that a nil sink clears one set further up.
func TestTurnSinkCleared(t *testing.T) {
	called := false
	ctx := WithTurnSink(t.Context(), func(context.Context, string, RecordedTurn) error {
		called = true
		return nil
	})
	ctx = WithTurnSink(ctx, nil)
	tracer := &mockTracer[string]{traces: new([]*Trace[string])}
	tracer.NewTrace(ctx, "prompt").BeginTurn(0, "anthropic", "claude-sonnet-5").End()
	if called {
		t.Error("sink: called after being cleared")
	}
}
