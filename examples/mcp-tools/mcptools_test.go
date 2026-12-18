/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcptools

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/mcpserver"
	"github.com/google/go-cmp/cmp"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"
)

// newServer serves the glossary on an in-process HTTP server at /mcp, for
// callers that present token.
func newServer(t *testing.T, token string) *httptest.Server {
	t.Helper()
	verifier, err := StaticTokenVerifier(token)
	if err != nil {
		t.Fatalf("StaticTokenVerifier: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle("/mcp", NewHandler(verifier))
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts
}

// newServerOffering serves tools in place of the glossary's own, with the
// same token check as NewHandler.
func newServerOffering(t *testing.T, token string, tools map[string]toolcall.Tool[any]) *httptest.Server {
	t.Helper()
	verifier, err := StaticTokenVerifier(token)
	if err != nil {
		t.Fatalf("StaticTokenVerifier: %v", err)
	}
	server := mcpserver.FromTools(serverName, tools)
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcpserver.NewHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		mcpserver.WithTokenVerifier(verifier, nil),
	))
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts
}

// agentTools returns the tools the agent offers its model when it calls the
// server at endpoint with token.
func agentTools(t *testing.T, endpoint, token string) map[string]toolcall.Tool[*Answer] {
	t.Helper()
	cb, err := NewCallbacks(endpoint, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token}))
	if err != nil {
		t.Fatalf("NewCallbacks: %v", err)
	}
	tools, err := toolProvider().Tools(t.Context(), cb)
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	return tools
}

// callTool calls tool the way the agent does when its model asks for it.
func callTool(t *testing.T, tool toolcall.Tool[*Answer], args map[string]any) map[string]any {
	t.Helper()
	trace, _ := agenttrace.StartTrace[*Answer](t.Context(), "question")
	return tool.Handler(t.Context(), toolcall.ToolCall{ID: "call-1", Name: tool.Def.Name, Args: args}, trace, new(*Answer))
}

func TestAgentCallsServer(t *testing.T) {
	token := rand.Text()
	tools := agentTools(t, newServer(t, token).URL+"/mcp", token)

	if diff := cmp.Diff([]string{"glossary__define", "glossary__list_terms"}, slices.Sorted(maps.Keys(tools))); diff != "" {
		t.Fatalf("tool names (-want, +got):\n%s", diff)
	}

	t.Run("list_terms", func(t *testing.T) {
		resp := callTool(t, tools["glossary__list_terms"], nil)
		got, ok := resp["terms"].([]any)
		if !ok {
			t.Fatalf("terms: got = %#v, want a list; resp = %v", resp["terms"], resp)
		}
		want := make([]any, 0, len(glossary))
		for _, term := range slices.Sorted(maps.Keys(glossary)) {
			want = append(want, term)
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("terms (-want, +got):\n%s", diff)
		}
	})

	tests := []struct {
		name           string
		args           map[string]any
		wantDefinition string
		wantErr        bool
	}{{
		name:           "defined term",
		args:           map[string]any{"term": "reconciler"},
		wantDefinition: glossary["reconciler"],
	}, {
		name:           "case and spaces ignored",
		args:           map[string]any{"term": "  Streamable HTTP "},
		wantDefinition: glossary["streamable http"],
	}, {
		name:    "undefined term",
		args:    map[string]any{"term": "term-" + rand.Text()},
		wantErr: true,
	}, {
		name:    "missing term",
		args:    map[string]any{},
		wantErr: true,
	}}
	for _, tt := range tests {
		t.Run("define/"+tt.name, func(t *testing.T) {
			resp := callTool(t, tools["glossary__define"], tt.args)
			if _, gotErr := resp["error"]; gotErr != tt.wantErr {
				t.Fatalf("error: got = %t, want = %t; resp = %v", gotErr, tt.wantErr, resp)
			}
			if got := resp["definition"]; !tt.wantErr && got != tt.wantDefinition {
				t.Errorf("definition: got = %v, want = %q", got, tt.wantDefinition)
			}
		})
	}
}

func TestAgentWithWrongTokenGetsNoTools(t *testing.T) {
	tools := agentTools(t, newServer(t, rand.Text()).URL+"/mcp", rand.Text())
	if len(tools) != 0 {
		t.Errorf("tools: got = %v, want none", slices.Sorted(maps.Keys(tools)))
	}
}

func TestAgentRegistersOnlyAllowlistedTools(t *testing.T) {
	token := rand.Text()
	tools := serverTools()
	tools["delete_term"] = toolcall.Tool[any]{
		Def: toolcall.Definition{Name: "delete_term", Description: "Delete a term from the glossary."},
		Handler: func(context.Context, toolcall.ToolCall, *agenttrace.Trace[any], *any) map[string]any {
			return map[string]any{}
		},
	}
	got := agentTools(t, newServerOffering(t, token, tools).URL+"/mcp", token)

	if diff := cmp.Diff([]string{"glossary__define", "glossary__list_terms"}, slices.Sorted(maps.Keys(got))); diff != "" {
		t.Errorf("tool names (-want, +got):\n%s", diff)
	}
}

func TestCheckTools(t *testing.T) {
	onlyListTerms := serverTools()
	delete(onlyListTerms, "define")

	tests := []struct {
		name        string
		tools       map[string]toolcall.Tool[any]
		wrongToken  bool
		wantMissing []string
	}{{
		name:  "server offers both tools",
		tools: serverTools(),
	}, {
		name:        "server refuses the token",
		tools:       serverTools(),
		wrongToken:  true,
		wantMissing: []string{"list_terms", "define"},
	}, {
		name:        "server lacks a tool",
		tools:       onlyListTerms,
		wantMissing: []string{"define"},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			token := rand.Text()
			ts := newServerOffering(t, token, tt.tools)
			presented := token
			if tt.wrongToken {
				presented = rand.Text()
			}
			cb, err := NewCallbacks(ts.URL+"/mcp", oauth2.StaticTokenSource(&oauth2.Token{AccessToken: presented}))
			if err != nil {
				t.Fatalf("NewCallbacks: %v", err)
			}

			err = CheckTools(t.Context(), cb)
			if len(tt.wantMissing) == 0 {
				if err != nil {
					t.Fatalf("CheckTools: got = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatal("CheckTools: got = nil, want an error")
			}
			if want := fmt.Sprintf("%q", tt.wantMissing); !strings.Contains(err.Error(), want) {
				t.Errorf("CheckTools error: got = %q, want it to name %s", err, want)
			}
		})
	}
}

func TestCheckToolsClosesItsSession(t *testing.T) {
	// The glossary server is stateless, so it never sees a session close. A
	// stateful server learns of it from the client's DELETE request.
	server := mcpserver.FromTools(serverName, serverTools())
	stateful := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	deleted := make(chan struct{}, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			select {
			case deleted <- struct{}{}:
			default:
			}
		}
		stateful.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	cb, err := NewCallbacks(ts.URL+"/mcp", oauth2.StaticTokenSource(&oauth2.Token{AccessToken: rand.Text()}))
	if err != nil {
		t.Fatalf("NewCallbacks: %v", err)
	}

	if err := CheckTools(t.Context(), cb); err != nil {
		t.Fatalf("CheckTools: %v", err)
	}
	select {
	case <-deleted:
	case <-time.After(10 * time.Second):
		t.Fatal("session: still open 10s after CheckTools returned")
	}
}

func TestServerRefusesRequestsWithoutToken(t *testing.T) {
	token := rand.Text()
	ts := newServer(t, token)

	tests := []struct {
		name          string
		authorization string
	}{{
		name: "no Authorization header",
	}, {
		name:          "wrong token",
		authorization: "Bearer " + rand.Text(),
	}, {
		name:          "token with a suffix",
		authorization: "Bearer " + token + "x",
	}, {
		name:          "token without the Bearer scheme",
		authorization: token,
	}, {
		name:          "Basic scheme",
		authorization: "Basic " + token,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/mcp",
				strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			if tt.authorization != "" {
				req.Header.Set("Authorization", tt.authorization)
			}
			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if got, want := resp.StatusCode, http.StatusUnauthorized; got != want {
				t.Errorf("status: got = %d, want = %d", got, want)
			}
		})
	}
}

func TestStaticTokenVerifier(t *testing.T) {
	if _, err := StaticTokenVerifier(""); err == nil {
		t.Error("StaticTokenVerifier(\"\"): got = nil error, want an error")
	}

	token := rand.Text()
	verify, err := StaticTokenVerifier(token)
	if err != nil {
		t.Fatalf("StaticTokenVerifier: %v", err)
	}
	tests := []struct {
		name      string
		presented string
		wantErr   error
	}{{
		name:      "same token",
		presented: token,
	}, {
		name:      "other token",
		presented: rand.Text(),
		wantErr:   auth.ErrInvalidToken,
	}, {
		name:      "prefix of the token",
		presented: token[:len(token)-1],
		wantErr:   auth.ErrInvalidToken,
	}, {
		name:      "empty token",
		presented: "",
		wantErr:   auth.ErrInvalidToken,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info, err := verify(t.Context(), tt.presented, nil)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("error: got = %v, want = %v", err, tt.wantErr)
			}
			if err == nil && !info.Expiration.After(time.Now()) {
				t.Errorf("expiration: got = %v, want a time after now", info.Expiration)
			}
		})
	}
}

func TestNewCallbacksEndpoint(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
		wantErr  bool
	}{{
		name:     "https",
		endpoint: "https://glossary.example.com/mcp",
	}, {
		name:     "http to an IPv4 loopback address",
		endpoint: "http://127.0.0.1:8080/mcp",
	}, {
		name:     "http to an IPv6 loopback address",
		endpoint: "http://[::1]:8080/mcp",
	}, {
		name:     "http to another host",
		endpoint: "http://glossary.example.com/mcp",
		wantErr:  true,
	}, {
		name:     "http to a loopback name",
		endpoint: "http://localhost:8080/mcp",
		wantErr:  true,
	}, {
		name:     "other scheme",
		endpoint: "ftp://glossary.example.com/mcp",
		wantErr:  true,
	}, {
		name:     "no host",
		endpoint: "https:///mcp",
		wantErr:  true,
	}, {
		name:     "does not parse",
		endpoint: "https://user:" + rand.Text() + "@glossary.example.com:port/mcp",
		wantErr:  true,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewCallbacks(tt.endpoint, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: rand.Text()}))
			if gotErr := err != nil; gotErr != tt.wantErr {
				t.Fatalf("error: got = %v, want error = %t", err, tt.wantErr)
			}
			if err != nil && strings.Contains(err.Error(), tt.endpoint) {
				t.Errorf("error %q quotes the URL", err)
			}
		})
	}
}
