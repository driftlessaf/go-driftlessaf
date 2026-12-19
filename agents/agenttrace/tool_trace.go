/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package agenttrace

import (
	"context"
	"time"

	oteltrace "go.opentelemetry.io/otel/trace"
)

// NewToolCallTrace returns a trace for running tool handlers outside an
// agent run, such as a server answering one remote tool call.
//
// It starts no span of its own, so the spans of its tool calls are children
// of ctx's span. No tracer records it, so it writes no trace record or log
// line. It needs no completion.
func NewToolCallTrace[T any](ctx context.Context) *Trace[T] {
	var otelTraceID string
	if sc := oteltrace.SpanContextFromContext(ctx); sc.HasTraceID() {
		otelTraceID = sc.TraceID().String()
	}
	return &Trace[T]{
		ID:          generateTraceID(),
		OTelTraceID: otelTraceID,
		ExecContext: GetExecutionContext(ctx),
		ToolCalls:   []*ToolCall[T]{},
		StartTime:   time.Now(),
		Metadata:    make(map[string]any),
		AgentName:   GetDefaultAgentName(ctx),
		ctx:         ctx,
	}
}
