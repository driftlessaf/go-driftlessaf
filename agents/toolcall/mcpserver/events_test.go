/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpserver_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/mcpclient"
	"chainguard.dev/driftlessaf/agents/toolcall/mcpevents"
	"chainguard.dev/driftlessaf/agents/toolcall/mcpserver"
	"github.com/google/go-cmp/cmp"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// eventSource returns a source named name that is open to every caller.
func eventSource(name string) mcpevents.Source {
	return mcpevents.Source{
		Type: mcpevents.EventType{
			Name:          name,
			Description:   "An event for tests.",
			InputSchema:   map[string]any{"type": "object"},
			PayloadSchema: map[string]any{"type": "object"},
		},
		Authorize: mcpevents.AllowAll,
		Poll: func(context.Context, mcpevents.PollRequest) (*mcpevents.Page, error) {
			return &mcpevents.Page{}, nil
		},
	}
}

func TestWithEventsCapabilities(t *testing.T) {
	tools := map[string]toolcall.Tool[any]{"greet": {Def: toolcall.Definition{Name: "greet"}}}
	capabilities := func(opts ...mcpserver.Option) *mcp.ServerCapabilities {
		server := mcpserver.FromTools("catalog", tools, opts...)
		ts := httptest.NewServer(mcpserver.NewHTTPHandler(func(*http.Request) *mcp.Server { return server }))
		t.Cleanup(ts.Close)
		session, err := mcpclient.Connect(t.Context(), "catalog", mcpclient.ServerConfig{Type: "http", URL: ts.URL}, nil)
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		t.Cleanup(func() { _ = session.Close() })
		return session.InitializeResult().Capabilities
	}

	want := capabilities()
	if len(want.Extensions) != 0 {
		t.Errorf("extensions without WithEvents: got = %v, want none", want.Extensions)
	}
	want.AddExtension(mcpevents.ExtensionID, nil)
	got := capabilities(mcpserver.WithEvents(eventSource("a")), mcpserver.WithEvents(eventSource("b")))
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("capabilities with WithEvents (-want, +got):\n%s", diff)
	}
}

func TestWithEventsAuthorizeReadsToken(t *testing.T) {
	var got string
	src := eventSource("a")
	src.Authorize = func(ctx context.Context, _ map[string]any) error {
		if info := auth.TokenInfoFromContext(ctx); info != nil {
			got = info.UserID
		}
		return nil
	}
	server := mcpserver.FromTools("catalog", nil, mcpserver.WithEvents(src))
	handler := mcpserver.NewHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		mcpserver.WithTokenVerifier(func(context.Context, string, *http.Request) (*auth.TokenInfo, error) {
			return &auth.TokenInfo{UserID: "alice", Expiration: time.Now().Add(time.Hour)}, nil
		}, nil),
	)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Authorization", "Bearer token")
		handler.ServeHTTP(w, r)
	}))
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
	if _, err := client.Poll(t.Context(), &mcpevents.PollEventsParams{Name: "a"}); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if got != "alice" {
		t.Errorf("user that Authorize saw: got = %q, want = alice", got)
	}
}

func TestFromToolsPanicsOnInvalidSource(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("FromTools with a source without Authorize did not panic")
		}
	}()
	src := eventSource("a")
	src.Authorize = nil
	mcpserver.FromTools("catalog", nil, mcpserver.WithEvents(src))
}
