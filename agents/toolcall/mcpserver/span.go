/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpserver

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"

	"chainguard.dev/driftlessaf/agents/toolcall/mcpevents"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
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
	// errorTypeOther is the error.type of a failure without a code, such as
	// a tools/call answered with an isError result.
	errorTypeOther = "_OTHER"
)

// Attributes of an events/poll span. The MCP conventions define none for
// events.
const (
	eventNameKey       = "driftlessaf.mcp.event.name"
	eventsReturnedKey  = "driftlessaf.mcp.events.returned"
	eventsTruncatedKey = "driftlessaf.mcp.events.truncated"
)

// tracer fetches this package's tracer from the global provider on each call,
// so that a provider installed after the server is built still applies.
func tracer() oteltrace.Tracer {
	return otel.Tracer("chainguard.dev/driftlessaf/agents/toolcall/mcpserver")
}

// startCallSpan starts the server span of a tools/call to the named tool.
func startCallSpan(ctx context.Context, tool string, meta mcp.Meta) (context.Context, oteltrace.Span) {
	return startServerSpan(ctx, methodToolsCall+" "+tool, meta,
		attribute.String("mcp.method.name", methodToolsCall),
		attribute.String("gen_ai.operation.name", "execute_tool"),
		attribute.String("gen_ai.tool.name", tool),
	)
}

// startServerSpan starts the server span of a request whose _meta is meta.
//
// Its parent is the trace context the client sent in the request's _meta.
// It links the span already on ctx, such as an HTTP server span. Without
// trace context in _meta, the span on ctx is the parent, if there is one.
//
// It reads W3C trace context only, whatever propagators the process
// registered. With the global propagator, a process that registers none
// would never parent the span. Baggage from a client that may belong to
// someone else would also reach the services this server calls.
func startServerSpan(ctx context.Context, name string, meta mcp.Meta, attrs ...attribute.KeyValue) (context.Context, oteltrace.Span) {
	opts := []oteltrace.SpanStartOption{
		oteltrace.WithSpanKind(oteltrace.SpanKindServer),
		oteltrace.WithAttributes(attrs...),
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
	return tracer().Start(ctx, name, opts...)
}

// failCallSpan marks span as a tools/call that failed with err.
func failCallSpan(span oteltrace.Span, err error) {
	span.SetAttributes(attribute.String("error.type", errorTypeOther))
	span.SetStatus(codes.Error, err.Error())
}

// tracePolls returns middleware that runs each events/poll under its own
// server span. sources holds the names of the event types the server offers.
func tracePolls(sources map[string]struct{}) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != mcpevents.MethodPoll {
				return next(ctx, method, req)
			}
			name := method
			attrs := []attribute.KeyValue{attribute.String("mcp.method.name", method)}
			var meta mcp.Meta
			// The params are nil when the request has none.
			if params, _ := req.GetParams().(*mcpevents.PollEventsParams); params != nil {
				meta = params.GetMeta()
				// The client chooses the name. Recording one that the server
				// does not offer would give it a span name for each request.
				if _, ok := sources[params.Name]; ok {
					name += " " + params.Name
					attrs = append(attrs, attribute.String(eventNameKey, params.Name))
				}
			}
			ctx, span := startServerSpan(ctx, name, meta, attrs...)
			defer span.End()

			res, err := next(ctx, method, req)
			if err != nil {
				failPollSpan(span, err)
				return res, err
			}
			if page, ok := res.(*mcpevents.PollEventsResult); ok {
				span.SetAttributes(
					attribute.Int(eventsReturnedKey, len(page.Events)),
					attribute.Bool(eventsTruncatedKey, page.Truncated),
				)
			}
			return res, nil
		}
	}
}

// failPollSpan marks span as an events/poll that failed with err. The status
// has no description: the text of err can quote an argument.
func failPollSpan(span oteltrace.Span, err error) {
	errorType := errorTypeOther
	if rpcErr, ok := errors.AsType[*jsonrpc.Error](err); ok {
		errorType = strconv.FormatInt(rpcErr.Code, 10)
		span.SetAttributes(attribute.String("rpc.status_code", errorType))
	}
	span.SetAttributes(attribute.String("error.type", errorType))
	span.SetStatus(codes.Error, "")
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
