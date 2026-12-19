/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpclient

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"github.com/google/go-cmp/cmp"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// TestToolCallSpanAttributes checks the MCP attributes a tool call records
// on its execute_tool span. It replaces the global tracer provider, so it
// must not run in parallel with other tests.
func TestToolCallSpanAttributes(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr)))
	t.Cleanup(func() { otel.SetTracerProvider(noop.NewTracerProvider()) })

	text := func(s string) []mcp.Content { return []mcp.Content{&mcp.TextContent{Text: s}} }
	server := mcp.NewServer(&mcp.Implementation{Name: "trace-server", Version: "0.1.0"}, nil)
	add := func(name string, h mcp.ToolHandler) {
		server.AddTool(&mcp.Tool{Name: name, InputSchema: map[string]any{"type": "object"}}, h)
	}
	add("ok", func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: text("done")}, nil
	})
	add("tool_error", func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{IsError: true, Content: text("no such file")}, nil
	})
	add("rpc_error", func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "bad params"}
	})
	release := make(chan struct{})
	add("slow", func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
			return &mcp.CallToolResult{Content: text("late")}, nil
		}
	})
	add("large", func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: text(strings.Repeat("x", 64))}, nil
	})

	ts := httptest.NewServer(streamable(server))
	t.Cleanup(ts.Close)
	// Cleanups run last first, so the slow tool returns before ts.Close
	// waits for its request.
	t.Cleanup(func() { close(release) })

	endpoint, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(endpoint.Port())
	if err != nil {
		t.Fatal(err)
	}
	sc := ServerConfig{Type: "http", URL: ts.URL + "/", MaxResultBytes: 32}

	// The provider's session negotiates the same protocol version as this
	// one, with the same client and server.
	session, err := Connect(t.Context(), "srv", sc, nil)
	if err != nil {
		t.Fatal(err)
	}
	version := session.InitializeResult().ProtocolVersion
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	if version == "" {
		t.Fatal("negotiated protocol version: got = empty, wanted = set")
	}

	cfg := Config{MCPServers: map[string]ServerConfig{"srv": sc}}
	tools, err := NewProvider(toolcall.NewEmptyToolsProvider[any]()).Tools(t.Context(),
		NewTools(toolcall.EmptyTools{}, cfg))
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		tool string
		// expired calls the tool under a parent context whose deadline has
		// passed, so the call times out without racing a timer.
		expired bool
		want    map[string]any
	}{{
		tool: "ok",
	}, {
		tool: "tool_error",
		want: map[string]any{"error.type": "tool_error"},
	}, {
		tool: "rpc_error",
		want: map[string]any{"error.type": "-32602", "rpc.status_code": "-32602"},
	}, {
		tool:    "slow",
		expired: true,
		want:    map[string]any{"error.type": "timeout"},
	}, {
		tool: "large",
		want: map[string]any{"error.type": "result_too_large"},
	}}
	for _, tt := range tests {
		t.Run(tt.tool, func(t *testing.T) {
			name := "srv__" + tt.tool
			tool, ok := tools[name]
			if !ok {
				t.Fatalf("missing tool %s", name)
			}
			ctx := t.Context()
			if tt.expired {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, time.Now())
				defer cancel()
			}
			trace, _ := agenttrace.StartTrace[any](t.Context(), "test")
			tool.Handler(ctx, toolcall.ToolCall{ID: "call-" + tt.tool, Name: name}, trace, new(any))

			want := map[string]any{
				"gen_ai.operation.name": "execute_tool",
				"gen_ai.tool.name":      name,
				"gen_ai.tool.call.id":   "call-" + tt.tool,
				"gen_ai.tool.type":      "function",
				"tool.name":             name,
				"tool.id":               "call-" + tt.tool,
				"mcp.method.name":       "tools/call",
				"mcp.protocol.version":  version,
				"server.address":        endpoint.Hostname(),
				"server.port":           int64(port),
				"network.transport":     "tcp",
				"network.protocol.name": "http",
			}
			maps.Copy(want, tt.want)
			span := endedSpan(sr, "execute_tool "+name)
			if span == nil {
				t.Fatalf("span execute_tool %s not found", name)
			}
			got := make(map[string]any, len(span.Attributes()))
			for _, kv := range span.Attributes() {
				got[string(kv.Key)] = kv.Value.AsInterface()
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("span attributes (-want +got):\n%s", diff)
			}
		})
	}
}

// endedSpan returns the last ended span named name, or nil.
func endedSpan(sr *tracetest.SpanRecorder, name string) sdktrace.ReadOnlySpan {
	for _, span := range slices.Backward(sr.Ended()) {
		if span.Name() == name {
			return span
		}
	}
	return nil
}

func TestServerPort(t *testing.T) {
	tests := []struct {
		url  string
		want int
	}{
		{url: "https://tools.example.com/mcp", want: 443},
		{url: "http://tools.example.com/mcp", want: 80},
		{url: "https://tools.example.com:8443/mcp", want: 8443},
		{url: "ftp://tools.example.com/mcp", want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			u, err := url.Parse(tt.url)
			if err != nil {
				t.Fatal(err)
			}
			if got := serverPort(u); got != tt.want {
				t.Errorf("serverPort: got = %d, wanted = %d", got, tt.want)
			}
		})
	}
}

func TestCallErrorType(t *testing.T) {
	tests := []struct {
		name          string
		err           error
		wantErrorType string
		wantRPCStatus string
	}{{
		name:          "wrapped JSON-RPC error",
		err:           fmt.Errorf("calling tool: %w", &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound}),
		wantErrorType: "-32601",
		wantRPCStatus: "-32601",
	}, {
		name:          "wrapped deadline",
		err:           fmt.Errorf("calling tool: %w", context.DeadlineExceeded),
		wantErrorType: "timeout",
	}, {
		name:          "transport failure",
		err:           errors.New("connection reset by peer"),
		wantErrorType: "_OTHER",
	}, {
		name: "transport rejection the SDK reports as a JSON-RPC error",
		err: fmt.Errorf("sending %q: %w: %w", "tools/call",
			&jsonrpc.Error{Code: -32005, Message: "rejected by transport"}, errors.New("connection reset by peer")),
		wantErrorType: "_OTHER",
	}, {
		name: "server error beside the SDK's transport rejection",
		err: fmt.Errorf("sending %q: %w: %w", "tools/call",
			&jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "bad params"},
			&jsonrpc.Error{Code: -32005, Message: "rejected by transport"}),
		wantErrorType: "-32602",
		wantRPCStatus: "-32602",
	}, {
		name:          "server error with an SDK error's code",
		err:           &jsonrpc.Error{Code: -32005, Message: "quota exhausted"},
		wantErrorType: "-32005",
		wantRPCStatus: "-32005",
	}, {
		name:          "canceled is not a timeout",
		err:           context.Canceled,
		wantErrorType: "_OTHER",
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotErrorType, gotRPCStatus := callErrorType(tt.err)
			if gotErrorType != tt.wantErrorType {
				t.Errorf("error type: got = %q, wanted = %q", gotErrorType, tt.wantErrorType)
			}
			if gotRPCStatus != tt.wantRPCStatus {
				t.Errorf("rpc status: got = %q, wanted = %q", gotRPCStatus, tt.wantRPCStatus)
			}
		})
	}
}

// TestToolCallTraceMeta checks that a tool call sends the W3C trace context
// of its execute_tool span in the request's _meta, and nothing else. It
// replaces the global tracer provider and propagator, so it must not run in
// parallel with other tests.
func TestToolCallTraceMeta(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	t.Cleanup(func() {
		otel.SetTracerProvider(noop.NewTracerProvider())
		otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
	})
	// Register a baggage propagator, as a service may: the client must
	// still send no baggage.
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))

	metas := make(chan mcp.Meta, 1)
	server := mcp.NewServer(&mcp.Implementation{Name: "meta-server", Version: "0.1.0"}, nil)
	server.AddTool(&mcp.Tool{Name: "meta", InputSchema: map[string]any{"type": "object"}},
		func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			metas <- req.Params.Meta
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done"}}}, nil
		})
	ts := httptest.NewServer(streamable(server))
	t.Cleanup(ts.Close)

	cfg := Config{MCPServers: map[string]ServerConfig{"srv": {Type: "http", URL: ts.URL + "/"}}}
	tools, err := NewProvider(toolcall.NewEmptyToolsProvider[any]()).Tools(t.Context(), NewTools(toolcall.EmptyTools{}, cfg))
	if err != nil {
		t.Fatal(err)
	}
	tool, ok := tools["srv__meta"]
	if !ok {
		t.Fatal("missing tool srv__meta")
	}

	// call runs the tool under ctx and returns the trace entries of the
	// _meta the server received.
	call := func(t *testing.T, ctx context.Context) map[string]any {
		t.Helper()
		trace, _ := agenttrace.StartTrace[any](ctx, "test")
		tool.Handler(ctx, toolcall.ToolCall{ID: "call-1", Name: "srv__meta"}, trace, new(any))
		// The server handler sends before it answers, and the call has
		// returned, so a missing value means the call never reached it.
		var meta mcp.Meta
		select {
		case meta = <-metas:
		default:
			t.Fatal("the server received no tool call")
		}
		got := make(map[string]any)
		for k, v := range meta {
			if k == "traceparent" || k == "tracestate" || k == "baggage" {
				got[k] = v
			}
		}
		return got
	}

	t.Run("recorded span", func(t *testing.T) {
		otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr)))

		state, err := oteltrace.ParseTraceState("vendor=" + strconv.FormatUint(rand.Uint64(), 36))
		if err != nil {
			t.Fatal(err)
		}
		parent := oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
			TraceID:    oteltrace.TraceID{0x0a, 0x0b, byte(rand.Uint32())},
			SpanID:     oteltrace.SpanID{0x0c, byte(rand.Uint32())},
			TraceFlags: oteltrace.FlagsSampled,
			TraceState: state,
			Remote:     true,
		})
		member, err := baggage.NewMember("tenant", "private")
		if err != nil {
			t.Fatal(err)
		}
		bag, err := baggage.New(member)
		if err != nil {
			t.Fatal(err)
		}
		ctx := baggage.ContextWithBaggage(oteltrace.ContextWithRemoteSpanContext(t.Context(), parent), bag)

		got := call(t, ctx)

		span := endedSpan(sr, "execute_tool srv__meta")
		if span == nil {
			t.Fatal("span execute_tool srv__meta not found")
		}
		sc := span.SpanContext()
		want := map[string]any{
			"traceparent": "00-" + sc.TraceID().String() + "-" + sc.SpanID().String() + "-01",
			"tracestate":  state.String(),
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("trace _meta (-want +got):\n%s", diff)
		}
	})

	t.Run("no span", func(t *testing.T) {
		otel.SetTracerProvider(noop.NewTracerProvider())
		if got := call(t, t.Context()); len(got) != 0 {
			t.Errorf("trace _meta: got = %v, wanted none", got)
		}
	})
}
