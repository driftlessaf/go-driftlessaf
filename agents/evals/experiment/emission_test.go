/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package experiment_test

import (
	"context"
	"fmt"
	"sync"
	"testing"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/cloudevents/sdk-go/v2/protocol"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/evals/experiment"
)

// recordingClient is a cloudevents.Client that captures every event sent
// through it, so a test can assert what PrepareCaseContext emitted.
type recordingClient struct {
	mu     sync.Mutex
	events []cloudevents.Event
}

func (c *recordingClient) Send(_ context.Context, ev cloudevents.Event) protocol.Result {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, ev)
	return cloudevents.ResultACK
}

func (c *recordingClient) Request(context.Context, cloudevents.Event) (*cloudevents.Event, protocol.Result) {
	panic("Request not used")
}

func (c *recordingClient) StartReceiver(context.Context, any) error {
	panic("StartReceiver not used")
}

func (c *recordingClient) byType(eventType string) []cloudevents.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []cloudevents.Event
	for _, e := range c.events {
		if e.Type() == eventType {
			out = append(out, e)
		}
	}
	return out
}

// driveCaseTrace runs one case's worth of tracing through whatever tracer
// PrepareCaseContext installed on ctx: start a trace, record one turn that
// carries a payload (so a per-turn span is produced), and complete it.
func driveCaseTrace(t *testing.T, ctx context.Context) *agenttrace.Trace[string] {
	t.Helper()
	ctx = agenttrace.WithPayloadsEnabled(ctx, true)
	trace, done := agenttrace.StartTrace[string](ctx, "prompt")
	turn := trace.BeginTurn(0, "anthropic", "claude-haiku-5-5")
	if err := turn.RecordRequest([]map[string]string{{"role": "user", "content": "hi"}}); err != nil {
		// Errorf (not Fatalf) so this helper is safe to call from a spawned
		// goroutine in the concurrent-registration test; the static payload
		// never fails to marshal in practice.
		t.Errorf("RecordRequest: %v", err)
	}
	turn.RecordTokens(10, 5)
	turn.End()
	done("output", nil)
	return trace
}

// TestWithTraceEmission_EmitsTraceAndSpan verifies that when the runner wires a
// broker client via WithTraceEmission, PrepareCaseContext wraps its capture
// tracer so a completed case emits both the per-trace agent.trace.v1 event and
// the per-turn agent.span.v1 event, while still capturing the trace into the
// store for the score-row trace_id denorm. The span assertion is the point:
// emitting from the stored trace after the run would ship the trace event but
// drop every span, since the span emitter is installed at NewTrace time.
func TestWithTraceEmission_EmitsTraceAndSpan(t *testing.T) {
	client := &recordingClient{}
	var store experiment.TraceStore[string]
	input := "case-input"

	ctx, drainer := experiment.WithTraceEmission(t.Context(), client, "eval-test-source")
	ctx = experiment.PrepareCaseContext(ctx, "reviewer-eval", "case-1", &store, &input)

	trace := driveCaseTrace(t, ctx)
	drainer.Drain()

	if got := store.Load(&input); got == nil {
		t.Fatal("capture broken: expected the trace in the store, got nil")
	}

	traceEvents := client.byType(agenttrace.EventType)
	if len(traceEvents) != 1 {
		t.Fatalf("%s events: got = %d, want = 1", agenttrace.EventType, len(traceEvents))
	}
	if ev := traceEvents[0]; ev.ID() != trace.ID {
		t.Errorf("trace event id = %q, want %q", ev.ID(), trace.ID)
	}
	if ev := traceEvents[0]; ev.Source() != "eval-test-source" {
		t.Errorf("trace event source = %q, want %q", ev.Source(), "eval-test-source")
	}
	if want, ev := "eval:reviewer-eval/case-1", traceEvents[0]; ev.Subject() != want {
		t.Errorf("trace event subject = %q, want %q", ev.Subject(), want)
	}

	spanEvents := client.byType(agenttrace.SpanEventType)
	if len(spanEvents) == 0 {
		t.Fatalf("%s events (spans preserved): got = 0, want >= 1", agenttrace.SpanEventType)
	}
	if ev := spanEvents[0]; ev.Subject() != trace.ID {
		t.Errorf("span event subject = %q, want trace id %q", ev.Subject(), trace.ID)
	}
}

// TestWithTraceEmission_NilClientCaptureOnly verifies that a nil client leaves
// ctx unwired and the drainer a no-op, so the file backend (no broker) keeps
// capturing traces without emitting anything.
func TestWithTraceEmission_NilClientCaptureOnly(t *testing.T) {
	var store experiment.TraceStore[string]
	input := "case-input"

	ctx, drainer := experiment.WithTraceEmission(t.Context(), nil, "unused")
	ctx = experiment.PrepareCaseContext(ctx, "reviewer-eval", "case-1", &store, &input)

	trace := driveCaseTrace(t, ctx)
	drainer.Drain() // must not panic on the no-op drainer

	if got := store.Load(&input); got == nil || got.ID != trace.ID {
		t.Fatal("capture-only path broken: expected the trace in the store with a nil client")
	}
}

// TestTraceEmissionDrainerIdempotent pins the documented "a second call drains
// nothing" contract: a second Drain must not panic or re-send already-flushed
// events (which a flush-ordering regression in the runner could trip).
func TestTraceEmissionDrainerIdempotent(t *testing.T) {
	client := &recordingClient{}
	var store experiment.TraceStore[string]
	input := "case-input"

	ctx, drainer := experiment.WithTraceEmission(t.Context(), client, "eval-test-source")
	ctx = experiment.PrepareCaseContext(ctx, "reviewer-eval", "case-1", &store, &input)
	driveCaseTrace(t, ctx)

	drainer.Drain()
	n := len(client.byType(agenttrace.EventType))
	if n != 1 {
		t.Fatalf("after first Drain: %d trace events, want 1", n)
	}
	drainer.Drain() // must not panic
	if got := len(client.byType(agenttrace.EventType)); got != n {
		t.Errorf("second Drain re-sent events: %d, want %d unchanged", got, n)
	}
}

// TestTraceEmissionDrainerConcurrentRegistration pins the documented "safe for
// concurrent registration" contract: many cases registering their emitting
// tracer on the same drainer from separate goroutines must all be flushed by a
// single Drain, with no lost registration. Run under -race to catch a registry
// data race.
func TestTraceEmissionDrainerConcurrentRegistration(t *testing.T) {
	client := &recordingClient{}
	ctx, drainer := experiment.WithTraceEmission(t.Context(), client, "eval-test-source")

	const n = 8
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var store experiment.TraceStore[string]
			input := fmt.Sprintf("case-%d", i)
			cctx := experiment.PrepareCaseContext(ctx, "reviewer-eval", input, &store, &input)
			driveCaseTrace(t, cctx)
		}(i)
	}
	wg.Wait()
	drainer.Drain()

	if got := len(client.byType(agenttrace.EventType)); got != n {
		t.Errorf("got %d trace events, want %d (one per concurrently-registered case)", got, n)
	}
}
