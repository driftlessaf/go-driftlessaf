/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/agents/toolcall/mcpclient"
	"chainguard.dev/driftlessaf/agents/toolcall/mcpevents"
	"github.com/google/go-cmp/cmp"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// pollSource returns a source for package.published that answers with poll.
func pollSource(poll func(context.Context, mcpevents.PollRequest) (*mcpevents.Page, error)) mcpevents.Source {
	return mcpevents.Source{
		Type: mcpevents.EventType{
			Name:          "package.published",
			Description:   "A package version was published.",
			InputSchema:   map[string]any{"type": "object", "properties": map[string]any{"package": map[string]any{"type": "string"}}},
			PayloadSchema: map[string]any{"type": "object"},
		},
		Authorize: mcpevents.AllowAll,
		Poll:      poll,
	}
}

// serverSpans returns the ended server spans. The client's own spans go to
// the same recorder.
func serverSpans(sr *tracetest.SpanRecorder) []sdktrace.ReadOnlySpan {
	return slices.DeleteFunc(sr.Ended(), func(s sdktrace.ReadOnlySpan) bool {
		return s.SpanKind() != oteltrace.SpanKindServer
	})
}

func TestPollServerSpan(t *testing.T) {
	cursor := "7"
	tests := []struct {
		name string
		// event is the event type to poll, or package.published when empty.
		event     string
		authorize error
		page      *mcpevents.Page
		pollErr   error
		wantName  string
		wantAttrs map[string]string
		wantErr   bool
	}{{
		name: "events and a gap",
		page: &mcpevents.Page{
			Events:    []mcpevents.Event{{ID: "1", Time: time.Now()}, {ID: "2", Time: time.Now()}},
			Cursor:    &cursor,
			Truncated: true,
		},
		wantName: "events/poll package.published",
		wantAttrs: map[string]string{
			"mcp.method.name":                  "events/poll",
			"driftlessaf.mcp.event.name":       "package.published",
			"driftlessaf.mcp.events.returned":  "2",
			"driftlessaf.mcp.events.truncated": "true",
		},
	}, {
		name:     "no events",
		page:     &mcpevents.Page{Cursor: &cursor},
		wantName: "events/poll package.published",
		wantAttrs: map[string]string{
			"mcp.method.name":                  "events/poll",
			"driftlessaf.mcp.event.name":       "package.published",
			"driftlessaf.mcp.events.returned":  "0",
			"driftlessaf.mcp.events.truncated": "false",
		},
	}, {
		name:      "caller refused",
		authorize: mcpevents.ErrForbidden,
		wantName:  "events/poll package.published",
		wantAttrs: map[string]string{
			"mcp.method.name":            "events/poll",
			"driftlessaf.mcp.event.name": "package.published",
			"error.type":                 fmt.Sprint(mcpevents.CodeForbidden),
			"rpc.status_code":            fmt.Sprint(mcpevents.CodeForbidden),
		},
		wantErr: true,
	}, {
		name:     "source fails",
		pollErr:  errors.New("dial db.internal: refused"),
		wantName: "events/poll package.published",
		wantAttrs: map[string]string{
			"mcp.method.name":            "events/poll",
			"driftlessaf.mcp.event.name": "package.published",
			"error.type":                 fmt.Sprint(jsonrpc.CodeInternalError),
			"rpc.status_code":            fmt.Sprint(jsonrpc.CodeInternalError),
		},
		wantErr: true,
	}, {
		name:     "event type not offered",
		event:    "package.withdrawn",
		wantName: "events/poll",
		wantAttrs: map[string]string{
			"mcp.method.name": "events/poll",
			"error.type":      fmt.Sprint(mcpevents.CodeNotFound),
			"rpc.status_code": fmt.Sprint(mcpevents.CodeNotFound),
		},
		wantErr: true,
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sr := recordSpans(t)
			source := pollSource(func(context.Context, mcpevents.PollRequest) (*mcpevents.Page, error) {
				return tc.page, tc.pollErr
			})
			source.Authorize = func(context.Context, map[string]any) error { return tc.authorize }
			server := FromTools("catalog", nil, WithEvents(source))

			// An mcpevents.Client sends no poll for an event type the server
			// does not offer, so send the request without one.
			client := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "0"}, nil)
			if err := mcpevents.AddMethods(client); err != nil {
				t.Fatalf("AddMethods: %v", err)
			}
			serverT, clientT := mcp.NewInMemoryTransports()
			ss, err := server.Connect(t.Context(), serverT, nil)
			if err != nil {
				t.Fatalf("server.Connect: %v", err)
			}
			t.Cleanup(func() { _ = ss.Close() })
			cs, err := client.Connect(t.Context(), clientT, nil)
			if err != nil {
				t.Fatalf("client.Connect: %v", err)
			}
			t.Cleanup(func() { _ = cs.Close() })

			remote := randomSpanContext(t)
			params := &mcpevents.PollEventsParams{Name: "package.published", Cursor: &cursor, Arguments: map[string]any{"package": "curl"}}
			if tc.event != "" {
				params.Name = tc.event
			}
			params.Meta = traceMeta(t, remote)
			_, err = mcp.CallCustomMethod[*mcpevents.PollEventsParams, *mcpevents.PollEventsResult](t.Context(), cs, mcpevents.MethodPoll, params)
			if (err != nil) != tc.wantErr {
				t.Fatalf("poll: got = %v, want error %t", err, tc.wantErr)
			}

			spans := serverSpans(sr)
			if len(spans) != 1 {
				t.Fatalf("server spans: got = %d, want = 1", len(spans))
			}
			span := spans[0]
			if got := span.Name(); got != tc.wantName {
				t.Errorf("span name: got = %q, want = %q", got, tc.wantName)
			}
			if !span.Parent().Equal(remote) {
				t.Errorf("span parent: got = %v, want = %v", span.Parent(), remote)
			}
			if diff := cmp.Diff(tc.wantAttrs, spanAttributes(span)); diff != "" {
				t.Errorf("span attributes (-want, +got):\n%s", diff)
			}
			want := sdktrace.Status{}
			if tc.wantErr {
				want.Code = codes.Error
			}
			if diff := cmp.Diff(want, span.Status()); diff != "" {
				t.Errorf("span status (-want, +got):\n%s", diff)
			}
		})
	}
}

// TestPollSpanJoinsClientTrace polls over HTTP with an mcpevents.Client, and
// checks that the server span continues the caller's trace and that the
// source runs under it.
func TestPollSpanJoinsClientTrace(t *testing.T) {
	sr := recordSpans(t)
	var source oteltrace.SpanContext
	server := FromTools("catalog", nil, WithEvents(pollSource(func(ctx context.Context, _ mcpevents.PollRequest) (*mcpevents.Page, error) {
		source = oteltrace.SpanContextFromContext(ctx)
		return &mcpevents.Page{}, nil
	})))
	ts := httptest.NewServer(NewHTTPHandler(func(*http.Request) *mcp.Server { return server }))
	t.Cleanup(ts.Close)
	session, err := mcpclient.Connect(t.Context(), "catalog", mcpclient.ServerConfig{Type: "http", URL: ts.URL}, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	client, err := mcpevents.NewClient(session)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx, caller := otel.Tracer("test").Start(t.Context(), "caller")
	defer caller.End()
	if _, err := client.Poll(ctx, &mcpevents.PollEventsParams{Name: "package.published"}); err != nil {
		t.Fatalf("Poll: %v", err)
	}

	// The events/list that Poll sends first has no span.
	spans := serverSpans(sr)
	if len(spans) != 1 {
		t.Fatalf("server spans: got = %d, want = 1", len(spans))
	}
	if got, want := spans[0].Parent(), caller.SpanContext().WithRemote(true); !got.Equal(want) {
		t.Errorf("server span parent: got = %v, want = %v", got, want)
	}
	if want := spans[0].SpanContext(); !source.Equal(want) {
		t.Errorf("span in the source's context: got = %v, want = %v", source, want)
	}
}
