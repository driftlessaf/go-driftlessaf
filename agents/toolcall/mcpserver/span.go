/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpserver

import (
	"context"
	"maps"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// Values from the OpenTelemetry semantic conventions for MCP.
const (
	methodToolsCall = "tools/call"
	// errorTypeToolResult is the error.type of a tools/call answered with
	// an isError result.
	errorTypeToolResult = "_OTHER"
)

// tracer fetches this package's tracer from the global provider on each call,
// so that a provider installed after the server is built still applies.
func tracer() oteltrace.Tracer {
	return otel.Tracer("chainguard.dev/driftlessaf/agents/toolcall/mcpserver")
}

// startCallSpan starts the server span of a tools/call to the named tool.
//
// Its parent is the trace context the client sent in the request's _meta.
// It links the span already on ctx, such as an HTTP server span. Without
// trace context in _meta, the span on ctx is the parent, if there is one.
//
// It reads W3C trace context only, whatever propagators the process
// registered. With the global propagator, a process that registers none
// would never parent the span. Baggage from a client that may belong to
// someone else would also reach the services this server calls.
func startCallSpan(ctx context.Context, tool string, meta mcp.Meta) (context.Context, oteltrace.Span) {
	opts := []oteltrace.SpanStartOption{
		oteltrace.WithSpanKind(oteltrace.SpanKindServer),
		oteltrace.WithAttributes(
			attribute.String("mcp.method.name", methodToolsCall),
			attribute.String("gen_ai.operation.name", "execute_tool"),
			attribute.String("gen_ai.tool.name", tool),
		),
	}
	ambient := oteltrace.SpanContextFromContext(ctx)
	// Extract returns ctx unchanged when _meta has no valid traceparent.
	parent := propagation.TraceContext{}.Extract(ctx, metaCarrier(meta))
	if !oteltrace.SpanContextFromContext(parent).Equal(ambient) {
		ctx = parent
		if ambient.IsValid() {
			opts = append(opts, oteltrace.WithLinks(oteltrace.Link{SpanContext: ambient}))
		}
	}
	return tracer().Start(ctx, methodToolsCall+" "+tool, opts...)
}

// failCallSpan marks span as a tools/call that failed with err.
func failCallSpan(span oteltrace.Span, err error) {
	span.SetAttributes(attribute.String("error.type", errorTypeToolResult))
	span.SetStatus(codes.Error, err.Error())
}

// metaCarrier reads trace context from a request's _meta. It ignores values
// that are not strings.
type metaCarrier mcp.Meta

var _ propagation.TextMapCarrier = metaCarrier(nil)

func (c metaCarrier) Get(key string) string {
	s, _ := c[key].(string)
	return s
}

// Set does nothing: the server only reads trace context from requests.
func (metaCarrier) Set(string, string) {}

func (c metaCarrier) Keys() []string {
	return slices.Collect(maps.Keys(c))
}
