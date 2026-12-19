/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package agenttrace

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/google/go-cmp/cmp"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// TestNewToolCallTrace checks that a tool-call trace adds no span of its
// own, nests its tool call spans under the context's span, and is never
// handed to the context's tracer.
func TestNewToolCallTrace(t *testing.T) {
	for _, tt := range []struct {
		name       string
		withParent bool
	}{{
		name:       "span on the context",
		withParent: true,
	}, {
		name: "no span on the context",
	}} {
		t.Run(tt.name, func(t *testing.T) {
			sr := tracetest.NewSpanRecorder()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
			prev := otel.GetTracerProvider()
			otel.SetTracerProvider(tp)
			t.Cleanup(func() { otel.SetTracerProvider(prev) })

			var recorded atomic.Int32
			ctx := WithTracer(t.Context(), ByCode[any](func(*Trace[any]) { recorded.Add(1) }))
			var parent oteltrace.SpanContext
			if tt.withParent {
				var span oteltrace.Span
				ctx, span = tp.Tracer("test").Start(ctx, "parent")
				defer span.End()
				parent = span.SpanContext()
			}

			name := randomString()
			trace := NewToolCallTrace[any](ctx)
			trace.StartToolCall("call-1", name, nil).Complete("ok", nil)
			trace.BadToolCall("call-2", name, nil, errors.New("missing parameter"))

			var wantTraceID string
			if tt.withParent {
				wantTraceID = parent.TraceID().String()
			}
			if got := trace.OTelTraceID; got != wantTraceID {
				t.Errorf("OTelTraceID: got = %q, want = %q", got, wantTraceID)
			}
			if got := len(trace.ToolCalls); got != 2 {
				t.Errorf("tool calls: got = %d, want = 2", got)
			}

			var got []string
			for _, span := range sr.Ended() {
				got = append(got, span.Name())
				if !span.Parent().Equal(parent) {
					t.Errorf("span %q parent: got = %v, want = %v", span.Name(), span.Parent(), parent)
				}
			}
			want := []string{"execute_tool " + name, "execute_tool " + name}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("ended spans (-want, +got):\n%s", diff)
			}
			if got := recorded.Load(); got != 0 {
				t.Errorf("traces recorded: got = %d, want = 0", got)
			}
		})
	}
}
