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
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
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
