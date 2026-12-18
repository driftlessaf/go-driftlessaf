/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package experiment

import (
	"context"
	"sync"

	cloudevents "github.com/cloudevents/sdk-go/v2"
)

// traceEmissionKey is the context key under which WithTraceEmission stashes the
// broker client + source that PrepareCaseContext reads to emit each case's
// agent trace.
type traceEmissionKey struct{}

// traceEmission carries the wiring PrepareCaseContext needs to emit a case's
// agent trace (and per-turn spans) to the broker as CloudEvents: the broker
// client, the CloudEvent source, and the drainer that collects per-case Drain
// funcs so in-flight sends can be flushed before the process exits.
type traceEmission struct {
	client  cloudevents.Client
	source  string
	drainer *TraceEmissionDrainer
}

// TraceEmissionDrainer collects the Drain funcs of the per-case emitting
// tracers created by [PrepareCaseContext], so a single [TraceEmissionDrainer.Drain]
// flushes every in-flight trace and span CloudEvent send. Safe for concurrent
// registration.
type TraceEmissionDrainer struct {
	mu     sync.Mutex
	drains []func()
}

func (d *TraceEmissionDrainer) register(drain func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.drains = append(d.drains, drain)
}

// Drain flushes every per-case emitting tracer wired since [WithTraceEmission].
// Call it once after all cases have run (and after any other in-flight
// emission has been waited on) before the process exits, so a passing eval run
// does not drop the trace events a downstream sink reads. Idempotent: a second
// call drains nothing.
func (d *TraceEmissionDrainer) Drain() {
	d.mu.Lock()
	drains := d.drains
	d.drains = nil
	d.mu.Unlock()
	for _, drain := range drains {
		drain()
	}
}

// WithTraceEmission wires per-case agent-trace CloudEvent emission into ctx.
// When client is non-nil, each subsequent [PrepareCaseContext] derived from the
// returned context wraps its capture tracer with
// agenttrace.WithCloudEventEmission(client, source), so the case's trace and
// per-turn spans are emitted to the broker, and registers the wrapped tracer's
// Drain with the returned drainer.
//
// A nil client makes this a no-op: ctx is returned unchanged and the drainer's
// Drain does nothing. Callers can therefore wire emission unconditionally and
// let a missing broker (nil client) degrade gracefully to capture-only.
//
// A runner that sends results to a broker calls this on the context it hands
// to each case's Task, then calls drainer.Drain() after the case loop to flush
// in-flight sends.
func WithTraceEmission(ctx context.Context, client cloudevents.Client, source string) (context.Context, *TraceEmissionDrainer) {
	d := &TraceEmissionDrainer{}
	if client == nil {
		return ctx, d
	}
	return context.WithValue(ctx, traceEmissionKey{}, traceEmission{
		client:  client,
		source:  source,
		drainer: d,
	}), d
}

// traceEmissionFrom returns the trace-emission wiring stashed by
// WithTraceEmission, or ok=false when emission was not wired (capture-only).
func traceEmissionFrom(ctx context.Context) (traceEmission, bool) {
	te, ok := ctx.Value(traceEmissionKey{}).(traceEmission)
	return te, ok
}
