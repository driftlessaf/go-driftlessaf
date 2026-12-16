/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpserver

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"github.com/google/go-cmp/cmp"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// pingServer returns a server with one "ping" tool that answers with reply.
func pingServer(reply string) *mcp.Server {
	return FromTools("test", map[string]toolcall.Tool[any]{
		"ping": {
			Def: toolcall.Definition{Name: "ping", Description: "Ping"},
			Handler: func(context.Context, toolcall.ToolCall, *agenttrace.Trace[any], *any) map[string]any {
				return map[string]any{"reply": reply}
			},
		},
	})
}

// tokenVerifier accepts only want.
func tokenVerifier(want string) auth.TokenVerifier {
	return func(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		if token != want {
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{UserID: "caller", Expiration: time.Now().Add(time.Hour)}, nil
	}
}

// bearerTransport sets a Bearer token on every request.
type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	if b.token != "" {
		req.Header.Set("Authorization", "Bearer "+b.token)
	}
	return http.DefaultTransport.RoundTrip(req)
}

// callPing connects to url with token, calls "ping" and returns its text.
func callPing(t *testing.T, url, token string) (string, error) {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.1.0"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint:             url,
		HTTPClient:           &http.Client{Transport: bearerTransport{token: token}},
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}, nil)
	if err != nil {
		return "", err
	}
	defer session.Close()
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "ping"})
	if err != nil {
		return "", err
	}
	if len(result.Content) != 1 {
		return "", fmt.Errorf("content: got %d entries, wanted 1", len(result.Content))
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		return "", fmt.Errorf("content: got %T, wanted text", result.Content[0])
	}
	return text.Text, nil
}

func TestNewHTTPHandlerRoundTrip(t *testing.T) {
	reply := fmt.Sprintf("pong-%d", rand.Int64())
	srv := httptest.NewServer(NewHTTPHandler(func(*http.Request) *mcp.Server { return pingServer(reply) }))
	t.Cleanup(srv.Close)

	got, err := callPing(t, srv.URL, "")
	if err != nil {
		t.Fatalf("callPing: %v", err)
	}
	if want := fmt.Sprintf(`{"reply":%q}`, reply); got != want {
		t.Errorf("ping: got = %q, wanted = %q", got, want)
	}
}

func TestNewHTTPHandlerTokenVerifier(t *testing.T) {
	token := fmt.Sprintf("token-%d", rand.Int64())
	srv := httptest.NewServer(NewHTTPHandler(func(*http.Request) *mcp.Server { return pingServer("pong") },
		WithTokenVerifier(tokenVerifier(token), &auth.RequireBearerTokenOptions{
			ResourceMetadataURL: "https://mcp.example.com/.well-known/oauth-protected-resource",
		})))
	t.Cleanup(srv.Close)

	tests := []struct {
		name    string
		token   string
		wantErr bool
	}{{
		name:  "valid token",
		token: token,
	}, {
		name:    "wrong token",
		token:   token + "x",
		wantErr: true,
	}, {
		name:    "no token",
		wantErr: true,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := callPing(t, srv.URL, tt.token); (err != nil) != tt.wantErr {
				t.Errorf("callPing error: got = %v, wantErr = %v", err, tt.wantErr)
			}
		})
	}

	t.Run("challenge", func(t *testing.T) {
		resp, err := srv.Client().Post(srv.URL, "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("status: got = %d, wanted = %d", resp.StatusCode, http.StatusUnauthorized)
		}
		if got := resp.Header.Get("WWW-Authenticate"); !strings.Contains(got, "oauth-protected-resource") {
			t.Errorf("WWW-Authenticate: got = %q, wanted the resource metadata URL", got)
		}
	})
}

// TestNewHTTPHandlerAuthMiddleware checks that auth middleware runs in the
// order given, after the token verifier, and that it can refuse a request.
func TestNewHTTPHandlerAuthMiddleware(t *testing.T) {
	token := fmt.Sprintf("token-%d", rand.Int64())
	var (
		mu    sync.Mutex
		order []string
	)
	record := func(name string, allow bool) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				entry := name
				if ti := auth.TokenInfoFromContext(r.Context()); ti != nil {
					entry += "(" + ti.UserID + ")"
				}
				mu.Lock()
				order = append(order, entry)
				mu.Unlock()
				if !allow {
					http.Error(w, "forbidden", http.StatusForbidden)
					return
				}
				next.ServeHTTP(w, r)
			})
		}
	}

	tests := []struct {
		name      string
		opts      []HTTPOption
		wantErr   bool
		wantFirst []string
	}{{
		name:      "middleware runs in order",
		opts:      []HTTPOption{WithAuthMiddleware(record("outer", true)), WithAuthMiddleware(record("inner", true))},
		wantFirst: []string{"outer", "inner"},
	}, {
		name: "middleware runs after the token verifier",
		opts: []HTTPOption{
			WithAuthMiddleware(record("authz", true)),
			WithTokenVerifier(tokenVerifier(token), nil),
		},
		wantFirst: []string{"authz(caller)"},
	}, {
		name:      "middleware refuses",
		opts:      []HTTPOption{WithAuthMiddleware(record("deny", false)), WithAuthMiddleware(record("never", true))},
		wantErr:   true,
		wantFirst: []string{"deny"},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mu.Lock()
			order = nil
			mu.Unlock()
			srv := httptest.NewServer(NewHTTPHandler(func(*http.Request) *mcp.Server { return pingServer("pong") }, tt.opts...))
			t.Cleanup(srv.Close)

			if _, err := callPing(t, srv.URL, token); (err != nil) != tt.wantErr {
				t.Errorf("callPing error: got = %v, wantErr = %v", err, tt.wantErr)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(order) < len(tt.wantFirst) {
				t.Fatalf("middleware calls: got = %q, wanted at least %q", order, tt.wantFirst)
			}
			if diff := cmp.Diff(tt.wantFirst, order[:len(tt.wantFirst)]); diff != "" {
				t.Errorf("first request's middleware (-want, +got):\n%s", diff)
			}
		})
	}
}

func TestNewHTTPHandlerNilServer(t *testing.T) {
	srv := httptest.NewServer(NewHTTPHandler(func(*http.Request) *mcp.Server { return nil }))
	t.Cleanup(srv.Close)

	if _, err := callPing(t, srv.URL, ""); err == nil {
		t.Error("callPing error: got = nil, wanted the request refused")
	}
}

func TestHTTPOptionsRefuseNil(t *testing.T) {
	tests := []struct {
		name string
		fn   func()
	}{{
		name: "WithTokenVerifier",
		fn:   func() { WithTokenVerifier(nil, nil) },
	}, {
		name: "WithAuthMiddleware",
		fn:   func() { WithAuthMiddleware(nil) },
	}, {
		name: "NewHTTPHandler",
		fn:   func() { NewHTTPHandler(nil) },
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Errorf("%s(nil): got no panic, wanted one", tt.name)
				}
			}()
			tt.fn()
		})
	}
}

// TestNewHTTPHandlerLocalhostProtection drives the handler with a
// non-loopback Host header over a loopback listener, the DNS-rebinding shape
// go-sdk guards against. Unauthenticated handlers must keep the guard;
// authenticated handlers sit behind sidecar proxies that forward the original
// Host and so drop it unless WithLocalhostProtection pins it on.
func TestNewHTTPHandlerLocalhostProtection(t *testing.T) {
	t.Parallel()
	acceptAll := auth.TokenVerifier(func(context.Context, string, *http.Request) (*auth.TokenInfo, error) {
		return &auth.TokenInfo{Expiration: time.Now().Add(time.Hour)}, nil
	})
	verified := WithTokenVerifier(acceptAll, nil)
	passThrough := WithAuthMiddleware(func(next http.Handler) http.Handler { return next })
	tests := []struct {
		name         string
		opts         []HTTPOption
		wantRejected bool
	}{
		{name: "no verifier keeps protection", wantRejected: true},
		{name: "no verifier, explicit protection", opts: []HTTPOption{WithLocalhostProtection()}, wantRejected: true},
		{name: "no verifier, protection disabled", opts: []HTTPOption{WithoutLocalhostProtection()}},
		{name: "verifier drops protection", opts: []HTTPOption{verified}},
		{name: "verifier with explicit protection", opts: []HTTPOption{verified, WithLocalhostProtection()}, wantRejected: true},
		{name: "auth middleware drops protection", opts: []HTTPOption{passThrough}},
		{name: "auth middleware with explicit protection", opts: []HTTPOption{passThrough, WithLocalhostProtection()}, wantRejected: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(NewHTTPHandler(func(*http.Request) *mcp.Server { return pingServer("pong") }, tt.opts...))
			t.Cleanup(srv.Close)
			for _, host := range []string{"evil.example", ""} {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, strings.NewReader("{}"))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer token")
				req.Header.Set("Content-Type", "application/json")
				if host != "" {
					req.Host = host
				}
				resp, err := srv.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				rejected := resp.StatusCode == http.StatusForbidden && strings.Contains(string(body), "invalid Host header")
				if want := tt.wantRejected && host != ""; rejected != want {
					t.Errorf("Host %q: rejected = %v, want = %v (status %d, body %q)", host, rejected, want, resp.StatusCode, body)
				}
			}
		})
	}
}
