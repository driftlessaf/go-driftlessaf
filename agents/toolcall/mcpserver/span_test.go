/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"github.com/chainguard-dev/clog"
	"github.com/google/go-cmp/cmp"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// recordSpans makes a span recorder the global tracer provider for the rest
// of the test, so a test that calls it cannot run in parallel.
func recordSpans(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	sr := tracetest.NewSpanRecorder()
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr)))
	t.Cleanup(func() { otel.SetTracerProvider(prev) })
	return sr
}

// randomSpanContext returns a sampled remote span context with random IDs
// and a trace state, as a caller's span arrives at the server.
func randomSpanContext(t *testing.T) oteltrace.SpanContext {
	t.Helper()
	var traceID oteltrace.TraceID
	var spanID oteltrace.SpanID
	rand.Read(traceID[:])
	rand.Read(spanID[:])
	state, err := oteltrace.ParseTraceState("client=" + rand.Text())
	if err != nil {
		t.Fatalf("ParseTraceState: %v", err)
	}
	return oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     spanID,
		TraceFlags: oteltrace.FlagsSampled,
		TraceState: state,
		Remote:     true,
	})
}

// traceMeta returns the W3C trace context of sc as request _meta entries,
// the way an MCP client sends it.
func traceMeta(t *testing.T, sc oteltrace.SpanContext) mcp.Meta {
	t.Helper()
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(oteltrace.ContextWithSpanContext(t.Context(), sc), carrier)
	meta := make(mcp.Meta, len(carrier))
	for k, v := range carrier {
		meta[k] = v
	}
	return meta
}

// spanAttributes returns span's attributes as strings by key.
func spanAttributes(span sdktrace.ReadOnlySpan) map[string]string {
	attrs := make(map[string]string, len(span.Attributes()))
	for _, kv := range span.Attributes() {
		attrs[string(kv.Key)] = kv.Value.String()
	}
	return attrs
}

func TestMcpHandlerServerSpan(t *testing.T) {
	remote := randomSpanContext(t)
	ok := map[string]any{"pong": true}

	tests := []struct {
		name string
		meta mcp.Meta
		// withAmbient starts a span on the handler's context, as an HTTP
		// server instrumentation does.
		withAmbient bool
		args        json.RawMessage
		resp        map[string]any
		// wantRemoteParent wants the span from _meta as the parent. Otherwise
		// the parent is the span on the context, or none.
		wantRemoteParent bool
		wantErr          bool
	}{{
		name:             "traceparent in _meta",
		meta:             traceMeta(t, remote),
		resp:             ok,
		wantRemoteParent: true,
	}, {
		name: "no _meta",
		resp: ok,
	}, {
		name: "malformed traceparent",
		meta: mcp.Meta{"traceparent": "00-not-a-trace-context-01"},
		resp: ok,
	}, {
		name: "traceparent not a string",
		meta: mcp.Meta{"traceparent": 42},
		resp: ok,
	}, {
		name:             "_meta and a span on the context",
		meta:             traceMeta(t, remote),
		withAmbient:      true,
		resp:             ok,
		wantRemoteParent: true,
	}, {
		name:        "span on the context and no _meta",
		withAmbient: true,
		resp:        ok,
	}, {
		name:             "tool error response",
		meta:             traceMeta(t, remote),
		resp:             map[string]any{"error": "boom"},
		wantRemoteParent: true,
		wantErr:          true,
	}, {
		name:             "unserializable response",
		meta:             traceMeta(t, remote),
		resp:             map[string]any{"bad": make(chan int)},
		wantRemoteParent: true,
		wantErr:          true,
	}, {
		name:             "unparsable arguments",
		meta:             traceMeta(t, remote),
		args:             json.RawMessage(`{"message":`),
		resp:             ok,
		wantRemoteParent: true,
		wantErr:          true,
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sr := recordSpans(t)

			var recorded atomic.Int32
			ctx := agenttrace.WithTracer(t.Context(), agenttrace.ByCode[any](func(*agenttrace.Trace[any]) {
				recorded.Add(1)
			}))
			var ambient oteltrace.SpanContext
			if tt.withAmbient {
				var span oteltrace.Span
				ctx, span = otel.Tracer("test").Start(ctx, "ambient")
				defer span.End()
				ambient = span.SpanContext()
			}

			handler := mcpHandler(toolcall.Tool[any]{
				Def: toolcall.Definition{Name: "ping"},
				Handler: func(context.Context, toolcall.ToolCall, *agenttrace.Trace[any], *any) map[string]any {
					return tt.resp
				},
			})
			result, err := handler(ctx, &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{
				Meta:      tt.meta,
				Name:      "ping",
				Arguments: tt.args,
			}})
			if err != nil {
				t.Fatalf("handler: %v", err)
			}
			if result.IsError != tt.wantErr {
				t.Errorf("result.IsError: got = %v, want = %v", result.IsError, tt.wantErr)
			}

			ended := sr.Ended()
			if len(ended) != 1 {
				names := make([]string, 0, len(ended))
				for _, s := range ended {
					names = append(names, s.Name())
				}
				t.Fatalf("ended spans: got = %q, want one tools/call span", names)
			}
			span := ended[0]
			if got, want := span.Name(), "tools/call ping"; got != want {
				t.Errorf("span name: got = %q, want = %q", got, want)
			}
			if got, want := span.SpanKind(), oteltrace.SpanKindServer; got != want {
				t.Errorf("span kind: got = %v, want = %v", got, want)
			}

			wantParent := ambient
			if tt.wantRemoteParent {
				wantParent = remote
			}
			if !span.Parent().Equal(wantParent) {
				t.Errorf("span parent: got = %v, want = %v", span.Parent(), wantParent)
			}
			var wantLinks []oteltrace.SpanContext
			if tt.withAmbient && tt.wantRemoteParent {
				wantLinks = []oteltrace.SpanContext{ambient}
			}
			if got := span.Links(); len(got) != len(wantLinks) {
				t.Errorf("span links: got = %d, want = %d", len(got), len(wantLinks))
			} else {
				for i, link := range got {
					if !link.SpanContext.Equal(wantLinks[i]) {
						t.Errorf("span link %d: got = %v, want = %v", i, link.SpanContext, wantLinks[i])
					}
				}
			}

			wantAttrs := map[string]string{
				"mcp.method.name":       "tools/call",
				"gen_ai.tool.name":      "ping",
				"gen_ai.operation.name": "execute_tool",
			}
			wantStatus := codes.Unset
			if tt.wantErr {
				wantAttrs["error.type"] = "_OTHER"
				wantStatus = codes.Error
			}
			if diff := cmp.Diff(wantAttrs, spanAttributes(span)); diff != "" {
				t.Errorf("span attributes (-want, +got):\n%s", diff)
			}
			if got := span.Status().Code; got != wantStatus {
				t.Errorf("span status: got = %v, want = %v", got, wantStatus)
			}

			if got := recorded.Load(); got != 0 {
				t.Errorf("agent traces recorded: got = %d, want = 0", got)
			}
		})
	}
}

// TestMcpHandlerToolCallSpans checks that the spans a handler starts through
// its trace nest under the server span, and that a call writes no agent
// trace log line when the context carries no tracer.
func TestMcpHandlerToolCallSpans(t *testing.T) {
	sr := recordSpans(t)
	var logs bytes.Buffer
	ctx := clog.WithLogger(t.Context(), clog.New(slog.NewTextHandler(&logs, nil)))

	handler := mcpHandler(toolcall.Tool[any]{
		Def: toolcall.Definition{Name: "lookup"},
		Handler: func(_ context.Context, call toolcall.ToolCall, trace *agenttrace.Trace[any], _ *any) map[string]any {
			resp := map[string]any{"found": true}
			trace.StartToolCall(call.ID, call.Name, call.Args).Complete(resp, nil)
			return resp
		},
	})
	if _, err := handler(ctx, &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: "lookup"}}); err != nil {
		t.Fatalf("handler: %v", err)
	}

	ended := sr.Ended()
	if len(ended) != 2 {
		t.Fatalf("ended spans: got = %d, want = 2", len(ended))
	}
	toolSpan, serverSpan := ended[0], ended[1]
	if got, want := serverSpan.Name(), "tools/call lookup"; got != want {
		t.Errorf("server span name: got = %q, want = %q", got, want)
	}
	if got, want := toolSpan.Name(), "execute_tool lookup"; got != want {
		t.Errorf("tool span name: got = %q, want = %q", got, want)
	}
	if !toolSpan.Parent().Equal(serverSpan.SpanContext()) {
		t.Errorf("tool span parent: got = %v, want the server span %v", toolSpan.Parent(), serverSpan.SpanContext())
	}
	if strings.Contains(logs.String(), "Agent trace completed") {
		t.Errorf("logs: got an agent trace line, want none:\n%s", logs.String())
	}
}

// TestServerSpanJoinsClientTrace calls a served tool over an MCP session with
// the caller's trace context in _meta, and checks that the server span
// continues the caller's trace.
func TestServerSpanJoinsClientTrace(t *testing.T) {
	sr := recordSpans(t)

	server := FromTools("test", map[string]toolcall.Tool[any]{
		"echo": {
			Def: toolcall.Definition{Name: "echo"},
			Handler: func(context.Context, toolcall.ToolCall, *agenttrace.Trace[any], *any) map[string]any {
				return map[string]any{"ok": true}
			},
		},
	})
	serverT, clientT := mcp.NewInMemoryTransports()
	ss, err := server.Connect(t.Context(), serverT, nil)
	if err != nil {
		t.Fatalf("server.Connect: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "0"}, nil).Connect(t.Context(), clientT, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	ctx, caller := otel.Tracer("test").Start(t.Context(), "caller")
	defer caller.End()
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Meta: traceMeta(t, caller.SpanContext()),
		Name: "echo",
	}); err != nil {
		t.Fatalf("CallTool: %v", err)
	}

	ended := sr.Ended()
	if len(ended) != 1 {
		t.Fatalf("ended spans: got = %d, want = 1", len(ended))
	}
	parent := ended[0].Parent()
	if got, want := parent.TraceID(), caller.SpanContext().TraceID(); got != want {
		t.Errorf("server span trace: got = %v, want = %v", got, want)
	}
	if got, want := parent.SpanID(), caller.SpanContext().SpanID(); got != want {
		t.Errorf("server span parent: got = %v, want = %v", got, want)
	}
	if !parent.IsRemote() {
		t.Error("server span parent: got a local span, want the remote caller")
	}
}
