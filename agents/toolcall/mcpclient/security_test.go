/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/mcpserver"
	"github.com/chainguard-dev/clog"
	"github.com/google/go-cmp/cmp"
	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"
)

// bearerAuth is a test Authenticator that sets a Bearer token on every
// request and counts its calls.
type bearerAuth struct {
	token string

	mu    sync.Mutex
	calls int
}

func (a *bearerAuth) AddAuth(_ context.Context, req *http.Request) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	req.Header.Set("Authorization", "Bearer "+a.token)
	return nil
}

func (a *bearerAuth) callCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

// failingAuth is a test Authenticator that always fails.
type failingAuth struct{ err error }

func (a failingAuth) AddAuth(context.Context, *http.Request) error { return a.err }

// staticOAuthHandler is a test OAuthHandler that always has a token.
type staticOAuthHandler struct{ token string }

var _ sdkauth.OAuthHandler = (*staticOAuthHandler)(nil)

func (h staticOAuthHandler) TokenSource(context.Context) (oauth2.TokenSource, error) {
	return oauth2.StaticTokenSource(&oauth2.Token{AccessToken: h.token, TokenType: "Bearer"}), nil
}

func (staticOAuthHandler) Authorize(_ context.Context, _ *http.Request, resp *http.Response) error {
	resp.Body.Close()
	return errors.New("no interactive authorization in tests")
}

// headerRecorder wraps a handler and keeps the Authorization header of
// every request it sees.
type headerRecorder struct {
	next http.Handler

	mu   sync.Mutex
	seen []string
}

func (h *headerRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	h.seen = append(h.seen, r.Header.Get("Authorization"))
	h.mu.Unlock()
	h.next.ServeHTTP(w, r)
}

func (h *headerRecorder) authorizations() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.seen)
}

// recordingTransport is a base RoundTripper that keeps the requests it is
// given and answers each with 204.
type recordingTransport struct {
	reqs []*http.Request
}

func (rt *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.reqs = append(rt.reqs, req)
	return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
}

// echoServer serves an MCP server with one "echo" tool over Streamable HTTP.
func echoServer(t *testing.T) *mcp.Server {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "echo-server", Version: "0.1.0"}, nil)
	server.AddTool(&mcp.Tool{
		Name:        "echo",
		Description: "Echo a message",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"message": map[string]any{"type": "string"}},
		},
	}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args map[string]any
		if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
			return nil, err
		}
		msg, _ := args["message"].(string)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: msg}}}, nil
	})
	return server
}

func streamable(server *mcp.Server) http.Handler {
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true})
}

func TestAuthTransportOrigin(t *testing.T) {
	token := fmt.Sprintf("token-%d", rand.Int64())
	preset := fmt.Sprintf("Bearer preset-%d", rand.Int64())

	tests := []struct {
		name      string
		configure string
		request   string
		preset    string
		wantAuth  string
		wantCalls int
	}{{
		name:      "same origin gets credentials",
		configure: "https://mcp.example.com/mcp",
		request:   "https://mcp.example.com/mcp",
		wantAuth:  "Bearer " + token,
		wantCalls: 1,
	}, {
		name:      "explicit default port is the same origin",
		configure: "https://mcp.example.com/mcp",
		request:   "https://mcp.example.com:443/other",
		wantAuth:  "Bearer " + token,
		wantCalls: 1,
	}, {
		name:      "host case does not matter",
		configure: "https://MCP.example.com/mcp",
		request:   "https://mcp.EXAMPLE.com/mcp",
		wantAuth:  "Bearer " + token,
		wantCalls: 1,
	}, {
		name:      "other host gets none",
		configure: "https://mcp.example.com/mcp",
		request:   "https://attacker.example.net/mcp",
	}, {
		name:      "subdomain gets none",
		configure: "https://mcp.example.com/mcp",
		request:   "https://evil.mcp.example.com/mcp",
	}, {
		name:      "other port gets none",
		configure: "https://mcp.example.com/mcp",
		request:   "https://mcp.example.com:8443/mcp",
	}, {
		name:      "downgrade to http gets none",
		configure: "https://mcp.example.com/mcp",
		request:   "http://mcp.example.com/mcp",
	}, {
		name:      "header copied by a redirect is removed",
		configure: "https://mcp.example.com/mcp",
		request:   "https://evil.mcp.example.com/mcp",
		preset:    preset,
	}, {
		name:      "header set by the OAuth handler is kept",
		configure: "https://mcp.example.com/mcp",
		request:   "https://mcp.example.com/mcp",
		preset:    preset,
		wantAuth:  preset,
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configured, err := url.Parse(tt.configure)
			if err != nil {
				t.Fatal(err)
			}
			auth := &bearerAuth{token: token}
			base := &recordingTransport{}
			rt := &authTransport{base: base, auth: auth, origin: originOf(configured)}

			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tt.request, nil)
			req.RequestURI = ""
			if tt.preset != "" {
				req.Header.Set("Authorization", tt.preset)
			}
			resp, err := rt.RoundTrip(req)
			if err != nil {
				t.Fatalf("RoundTrip: %v", err)
			}
			resp.Body.Close()

			if len(base.reqs) != 1 {
				t.Fatalf("requests sent: got = %d, wanted = 1", len(base.reqs))
			}
			if got := base.reqs[0].Header.Get("Authorization"); got != tt.wantAuth {
				t.Errorf("Authorization: got = %q, wanted = %q", got, tt.wantAuth)
			}
			if got := auth.callCount(); got != tt.wantCalls {
				t.Errorf("AddAuth calls: got = %d, wanted = %d", got, tt.wantCalls)
			}
			if got := req.Header.Get("Authorization"); got != tt.preset {
				t.Errorf("caller's request was modified: Authorization got = %q, wanted = %q", got, tt.preset)
			}
		})
	}
}

func TestAuthTransportAuthenticatorError(t *testing.T) {
	configured, err := url.Parse("https://mcp.example.com/mcp")
	if err != nil {
		t.Fatal(err)
	}
	wantErr := fmt.Errorf("minting token %d", rand.Int64())
	base := &recordingTransport{}
	rt := &authTransport{base: base, auth: failingAuth{err: wantErr}, origin: originOf(configured)}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://mcp.example.com/mcp", nil)
	req.RequestURI = ""
	resp, err := rt.RoundTrip(req)
	if resp != nil {
		resp.Body.Close()
	}
	if !errors.Is(err, wantErr) {
		t.Errorf("RoundTrip error: got = %v, wanted = %v", err, wantErr)
	}
	if len(base.reqs) != 0 {
		t.Errorf("requests sent: got = %d, wanted = 0", len(base.reqs))
	}
}

// TestConnectRedirectCarriesNoCredential stands up the configured server and
// a second server it redirects to with a 307, and checks that the client
// refuses the redirect: the second server sees no request at all, so neither
// the credential nor the MCP request reaches it, and Connect fails with an
// error that does not quote the redirect target.
//
// SECURITY FINDING: Credential sent to a redirect target {
//
//	Description: authTransport called the Authenticator for every request the
//	  HTTP client sent, including a request a redirect sent to another origin,
//	  and net/http copies an Authorization header to a redirect on the same
//	  host name or a subdomain.
//	Risk: MEDIUM
//	Confidence: 9
//	Exploit: a configured MCP server answers 307 with a Location on a host it
//	  controls, and receives a token minted for the agent.
//
// }
//
// SECURITY FINDING: MCP request replayed to a redirect target {
//
//	Description: the HTTP client followed a redirect to any origin, so it
//	  replayed the MCP POST and its body there; removing the Authorization
//	  header did not stop the request.
//	Risk: MEDIUM
//	Confidence: 9
//	Exploit: a configured MCP server answers 307 with a Location on a
//	  loopback, private or cloud metadata address, and the agent sends its
//	  MCP request there from its own network.
//
// }
func TestConnectRedirectCarriesNoCredential(t *testing.T) {
	token := fmt.Sprintf("token-%d", rand.Int64())

	tests := []struct {
		name     string
		auth     Authenticator
		oauth    sdkauth.OAuthHandler
		wantSent string
	}{{
		name:     "authenticator credential",
		auth:     &bearerAuth{token: token},
		wantSent: "Bearer " + token,
	}, {
		name:     "OAuth handler credential",
		auth:     Anonymous,
		oauth:    staticOAuthHandler{token: token},
		wantSent: "Bearer " + token,
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			other := &headerRecorder{next: streamable(echoServer(t))}
			otherSrv := httptest.NewServer(other)
			t.Cleanup(otherSrv.Close)
			target, err := url.Parse(otherSrv.URL)
			if err != nil {
				t.Fatal(err)
			}
			secret := fmt.Sprintf("secret-%d", rand.Int64())
			target.User = url.UserPassword("user", secret)

			configured := &headerRecorder{next: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.String()+r.URL.Path, http.StatusTemporaryRedirect)
			})}
			configuredSrv := httptest.NewServer(configured)
			t.Cleanup(configuredSrv.Close)

			session, err := Connect(t.Context(), "redirecting", ServerConfig{
				Type:         "http",
				URL:          configuredSrv.URL + "/mcp",
				OAuthHandler: tt.oauth,
			}, tt.auth)
			if err == nil {
				t.Cleanup(func() { _ = session.Close() })
			}
			if got := len(other.authorizations()); got != 0 {
				t.Errorf("redirect target requests: got = %d, wanted = 0", got)
			}
			if err == nil {
				t.Fatal("Connect: got = nil error, wanted the cross-origin redirect refused")
			}
			if msg := err.Error(); strings.Contains(msg, secret) || strings.Contains(msg, target.Host) {
				t.Errorf("Connect error quotes the redirect target: %v", err)
			}

			sent := configured.authorizations()
			if len(sent) == 0 {
				t.Fatalf("configured server saw no requests; Connect error: %v", err)
			}
			for _, got := range sent {
				if got != tt.wantSent {
					t.Errorf("configured server Authorization: got = %q, wanted = %q", got, tt.wantSent)
				}
			}
		})
	}
}

// TestConnectFollowsSameOriginRedirect checks that a redirect within the
// configured server's origin still works and keeps its credential, and that
// a redirect loop still ends.
func TestConnectFollowsSameOriginRedirect(t *testing.T) {
	token := fmt.Sprintf("token-%d", rand.Int64())
	target := &headerRecorder{next: streamable(echoServer(t))}
	mux := http.NewServeMux()
	mux.Handle("/mcp", target)
	mux.Handle("/moved", http.RedirectHandler("/mcp", http.StatusTemporaryRedirect))
	mux.Handle("/loop", http.RedirectHandler("/loop", http.StatusTemporaryRedirect))
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	tests := []struct {
		name    string
		path    string
		wantErr bool
	}{{
		name: "redirect to another path",
		path: "/moved",
	}, {
		name:    "redirect loop",
		path:    "/loop",
		wantErr: true,
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			session, err := Connect(t.Context(), "moved", ServerConfig{Type: "http", URL: ts.URL + tt.path}, &bearerAuth{token: token})
			if (err != nil) != tt.wantErr {
				t.Fatalf("Connect error: got = %v, wantErr = %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = session.Close() })

			msg := fmt.Sprintf("message-%d", rand.Int64())
			result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"message": msg}})
			if err != nil {
				t.Fatalf("CallTool: %v", err)
			}
			if len(result.Content) != 1 {
				t.Fatalf("echo content: got = %d items, wanted = 1", len(result.Content))
			}
			if text, ok := result.Content[0].(*mcp.TextContent); !ok || text.Text != msg {
				t.Errorf("echo: got = %#v, wanted text %q", result.Content[0], msg)
			}
			sent := target.authorizations()
			if len(sent) == 0 {
				t.Fatal("redirect target saw no requests")
			}
			for _, got := range sent {
				if got != "Bearer "+token {
					t.Errorf("redirect target Authorization: got = %q, wanted = %q", got, "Bearer "+token)
				}
			}
		})
	}
}

func TestConnect(t *testing.T) {
	ts := httptest.NewServer(streamable(echoServer(t)))
	t.Cleanup(ts.Close)

	tests := []struct {
		name    string
		sc      ServerConfig
		auth    Authenticator
		wantErr bool
	}{{
		name: "http server",
		sc:   ServerConfig{Type: "http", URL: ts.URL + "/"},
		auth: Anonymous,
	}, {
		name: "nil authenticator sends no credentials",
		sc:   ServerConfig{Type: "http", URL: ts.URL + "/"},
	}, {
		name:    "stdio type refused",
		sc:      ServerConfig{Type: "stdio"},
		wantErr: true,
	}, {
		name:    "URL without a host refused",
		sc:      ServerConfig{Type: "http", URL: "/mcp"},
		wantErr: true,
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			session, err := Connect(t.Context(), "test", tt.sc, tt.auth)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Connect error: got = %v, wantErr = %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = session.Close() })
			result, err := session.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatalf("ListTools: %v", err)
			}
			if len(result.Tools) != 1 || result.Tools[0].Name != "echo" {
				t.Errorf("tools: got = %v, wanted = [echo]", result.Tools)
			}
		})
	}
}

// TestConnectRefusesBadURL checks that Connect refuses a URL it cannot use
// and that its error does not quote a password the URL carries.
func TestConnectRefusesBadURL(t *testing.T) {
	password := fmt.Sprintf("password-%d", rand.Int64())

	tests := []struct {
		name string
		url  string
	}{{
		name: "does not parse",
		url:  "https://user:" + password + "@mcp.example.com:port/mcp",
	}, {
		name: "no host",
		url:  "https://user:" + password + "@/mcp",
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			session, err := Connect(t.Context(), "bad", ServerConfig{Type: "http", URL: tt.url}, Anonymous)
			if err == nil {
				_ = session.Close()
				t.Fatal("Connect: got = nil error, wanted an error")
			}
			if strings.Contains(err.Error(), password) {
				t.Errorf("Connect error quotes the password: %v", err)
			}
		})
	}
}

func TestCheckScheme(t *testing.T) {
	name := fmt.Sprintf("server-%d", rand.Int64())
	password := fmt.Sprintf("password-%d", rand.Int64())
	const optIn = "AllowPlainHTTP"

	tests := []struct {
		name  string
		url   string
		allow bool
		// wantErr is text the error must hold; empty means no error.
		wantErr string
	}{{
		name: "https host name",
		url:  "https://mcp.example.com/mcp",
	}, {
		name: "https private IP address",
		url:  "https://10.0.0.1/mcp",
	}, {
		name: "http loopback IPv4 address",
		url:  "http://127.0.0.1:8080/mcp",
	}, {
		name: "http address elsewhere in 127.0.0.0/8",
		url:  "http://127.0.0.53/mcp",
	}, {
		name: "http loopback IPv6 address",
		url:  "http://[::1]:8080/mcp",
	}, {
		name:    "http localhost refused",
		url:     "http://localhost:8080/mcp",
		wantErr: optIn,
	}, {
		name:    "http host name refused",
		url:     "http://mcp.example.com/mcp",
		wantErr: optIn,
	}, {
		name:    "http private IP address refused",
		url:     "http://user:" + password + "@10.0.0.1/mcp",
		wantErr: optIn,
	}, {
		name:    "http unspecified address refused",
		url:     "http://0.0.0.0:8080/mcp",
		wantErr: optIn,
	}, {
		name:    "upper-case http scheme refused",
		url:     "HTTP://10.0.0.1/mcp",
		wantErr: optIn,
	}, {
		name:  "http host name with the opt-in",
		url:   "http://mcp-server.internal.svc/mcp",
		allow: true,
	}, {
		name:  "http private IP address with the opt-in",
		url:   "http://10.0.0.1/mcp",
		allow: true,
	}, {
		name:    "other scheme refused",
		url:     "ftp://mcp.example.com/mcp",
		wantErr: `"ftp" is not supported`,
	}, {
		name:    "other scheme refused with the opt-in",
		url:     "ws://mcp.example.com/mcp",
		allow:   true,
		wantErr: `"ws" is not supported`,
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			endpoint, err := url.Parse(tt.url)
			if err != nil {
				t.Fatal(err)
			}
			err = checkScheme(name, endpoint, tt.allow)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("checkScheme: got = %v, wanted no error", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("checkScheme: got = nil, wanted an error holding %q", tt.wantErr)
			}
			msg := err.Error()
			for _, want := range []string{fmt.Sprintf("%q", name), tt.wantErr} {
				if !strings.Contains(msg, want) {
					t.Errorf("checkScheme error: got = %q, wanted it to hold %q", msg, want)
				}
			}
			if strings.Contains(msg, password) {
				t.Errorf("checkScheme error quotes the password: %q", msg)
			}
		})
	}
}

// TestConnectPlainHTTP checks that Connect, and NewProvider through it,
// refuse plain http to a host that is not a loopback IP address before any
// request is sent, and that AllowPlainHTTP lifts the refusal. The server
// listens on a loopback address. The refused URL names it as localhost,
// which the rule does not treat as loopback, so a request that got through
// would reach the server and be counted.
func TestConnectPlainHTTP(t *testing.T) {
	tests := []struct {
		name string
		// host replaces the server's host in its URL; empty keeps the
		// loopback IP address the server listens on.
		host        string
		allow       bool
		wantRefused bool
	}{{
		name:        "host name refused by default",
		host:        "localhost",
		wantRefused: true,
	}, {
		name:  "host name accepted with the opt-in",
		host:  "localhost",
		allow: true,
	}, {
		name: "loopback IP address accepted without the opt-in",
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name := fmt.Sprintf("server-%d", rand.Int64())
			auth := &bearerAuth{token: fmt.Sprintf("token-%d", rand.Int64())}
			rec := &headerRecorder{next: streamable(echoServer(t))}
			ts := httptest.NewServer(rec)
			t.Cleanup(ts.Close)
			u, err := url.Parse(ts.URL)
			if err != nil {
				t.Fatal(err)
			}
			if tt.host != "" {
				u.Host = net.JoinHostPort(tt.host, u.Port())
			}
			u.Path = "/mcp"
			sc := ServerConfig{Type: "http", URL: u.String(), AllowPlainHTTP: tt.allow}

			session, err := Connect(t.Context(), name, sc, auth)
			if err == nil {
				t.Cleanup(func() { _ = session.Close() })
			}
			if refused := err != nil; refused != tt.wantRefused {
				t.Fatalf("Connect error: got = %v, wanted refused = %v", err, tt.wantRefused)
			}
			if err != nil && !strings.Contains(err.Error(), "AllowPlainHTTP") {
				t.Errorf("Connect error: got = %v, wanted the plain http refusal", err)
			}

			tools, err := NewProvider(toolcall.NewEmptyToolsProvider[any]()).Tools(t.Context(),
				NewTools(toolcall.EmptyTools{}, Config{MCPServers: map[string]ServerConfig{name: sc}}, WithAuth[toolcall.EmptyTools](auth)))
			if err != nil {
				t.Fatalf("Tools: %v", err)
			}
			if _, registered := tools[name+"__echo"]; registered == tt.wantRefused {
				t.Errorf("provider registered %s__echo: got = %v, wanted = %v", name, registered, !tt.wantRefused)
			}

			requests := len(rec.authorizations())
			if !tt.wantRefused {
				if requests == 0 {
					t.Error("requests the server saw: got = 0, wanted some")
				}
				return
			}
			if requests != 0 {
				t.Errorf("requests the server saw: got = %d, wanted = 0", requests)
			}
			if n := auth.callCount(); n != 0 {
				t.Errorf("AddAuth calls: got = %d, wanted = 0", n)
			}
		})
	}
}

// TestJSONCannotSetAllowPlainHTTP checks that no JSON key sets
// AllowPlainHTTP through any way this package decodes a Config, so neither
// an .mcp.json file nor an environment variable can turn on plain http.
func TestJSONCannotSetAllowPlainHTTP(t *testing.T) {
	decoders := []struct {
		name   string
		decode func(data []byte) (Config, error)
	}{{
		name: "json.Unmarshal",
		decode: func(data []byte) (Config, error) {
			var cfg Config
			err := json.Unmarshal(data, &cfg)
			return cfg, err
		},
	}, {
		name: "EnvDecode",
		decode: func(data []byte) (Config, error) {
			var cfg Config
			err := cfg.EnvDecode(string(data))
			return cfg, err
		},
	}, {
		name: "LoadConfig",
		decode: func(data []byte) (Config, error) {
			return LoadConfig(fstest.MapFS{".mcp.json": {Data: data}})
		},
	}}
	// encoding/json matches a key to a field name without regard to case,
	// and "-" is the key that a json:"-," tag would give the field.
	keys := []string{"AllowPlainHTTP", "allowPlainHTTP", "allowplainhttp", "-"}

	for _, dec := range decoders {
		for _, key := range keys {
			t.Run(dec.name+"/"+key, func(t *testing.T) {
				data := fmt.Sprintf(`{"mcpServers":{"s":{"type":"http","url":"https://mcp.example.com/mcp",%q:true}}}`, key)
				cfg, err := dec.decode([]byte(data))
				if err != nil {
					t.Fatalf("decode: %v", err)
				}
				sc, ok := cfg.MCPServers["s"]
				if !ok {
					t.Fatalf("server %q missing from %v", "s", cfg.MCPServers)
				}
				if sc.AllowPlainHTTP {
					t.Errorf("AllowPlainHTTP: got = true from key %q, wanted = false", key)
				}
			})
		}
	}
}

// TestOAuthHandlerPassThrough checks that a server's OAuthHandler authorizes
// its requests, and that the Authenticator does not overwrite its token.
func TestOAuthHandlerPassThrough(t *testing.T) {
	oauthToken := fmt.Sprintf("oauth-%d", rand.Int64())
	verifier := func(_ context.Context, tok string, _ *http.Request) (*sdkauth.TokenInfo, error) {
		if tok != oauthToken {
			return nil, sdkauth.ErrInvalidToken
		}
		return &sdkauth.TokenInfo{Expiration: time.Now().Add(time.Hour)}, nil
	}
	ts := httptest.NewServer(sdkauth.RequireBearerToken(verifier, nil)(streamable(echoServer(t))))
	t.Cleanup(ts.Close)

	tests := []struct {
		name      string
		oauth     sdkauth.OAuthHandler
		wantTools []string
	}{{
		name:      "OAuth handler token wins over the authenticator",
		oauth:     staticOAuthHandler{token: oauthToken},
		wantTools: []string{"srv__echo"},
	}, {
		name: "authenticator token alone is refused",
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{MCPServers: map[string]ServerConfig{
				"srv": {Type: "http", URL: ts.URL + "/", OAuthHandler: tt.oauth},
			}}
			other := &bearerAuth{token: fmt.Sprintf("other-%d", rand.Int64())}
			tools, err := NewProvider(toolcall.NewEmptyToolsProvider[any]()).Tools(t.Context(),
				NewTools(toolcall.EmptyTools{}, cfg, WithAuth[toolcall.EmptyTools](other)))
			if err != nil {
				t.Fatalf("Tools: %v", err)
			}
			if diff := cmp.Diff(tt.wantTools, slices.Sorted(maps.Keys(tools)), cmpEmptyIsNil); diff != "" {
				t.Errorf("tools (-want, +got):\n%s", diff)
			}
		})
	}
}

// cmpEmptyIsNil makes cmp.Diff treat a nil and an empty slice as equal.
var cmpEmptyIsNil = cmp.Comparer(slices.Equal[[]string])

// TestAuthenticatedRoundTrip serves a tool with the mcpserver package behind
// the MCP SDK's bearer-token middleware, and calls it through this package.
func TestAuthenticatedRoundTrip(t *testing.T) {
	token := fmt.Sprintf("secret-%d", rand.Int64())
	sentinel := fmt.Sprintf("greeting-%d", rand.Int64())

	server := mcpserver.FromTools("greet-service", map[string]toolcall.Tool[any]{
		"greet": {
			Def: toolcall.Definition{
				Name:        "greet",
				Description: "Greet someone by name",
				Parameters: []toolcall.Parameter{{
					Name: "name", Type: "string", Description: "The name to greet", Required: true,
				}},
			},
			Handler: func(_ context.Context, call toolcall.ToolCall, trace *agenttrace.Trace[any], _ *any) map[string]any {
				name, errResp := toolcall.Param[string](call, trace, "name")
				if errResp != nil {
					return errResp
				}
				return map[string]any{"message": sentinel + ", " + name}
			},
		},
	})
	verifier := func(_ context.Context, tok string, _ *http.Request) (*sdkauth.TokenInfo, error) {
		if tok != token {
			return nil, sdkauth.ErrInvalidToken
		}
		return &sdkauth.TokenInfo{Expiration: time.Now().Add(time.Hour)}, nil
	}
	ts := httptest.NewServer(sdkauth.RequireBearerToken(verifier, nil)(streamable(server)))
	t.Cleanup(ts.Close)
	cfg := Config{MCPServers: map[string]ServerConfig{"greeter": {Type: "http", URL: ts.URL + "/"}}}

	t.Run("valid token", func(t *testing.T) {
		tools, err := NewProvider(toolcall.NewEmptyToolsProvider[any]()).Tools(t.Context(),
			NewTools(toolcall.EmptyTools{}, cfg, WithAuth[toolcall.EmptyTools](&bearerAuth{token: token})))
		if err != nil {
			t.Fatal(err)
		}
		greet, ok := tools["greeter__greet"]
		if !ok {
			t.Fatalf("missing greeter__greet, have %v", slices.Sorted(maps.Keys(tools)))
		}
		trace, _ := agenttrace.StartTrace[any](t.Context(), "test")
		resp := greet.Handler(t.Context(), toolcall.ToolCall{
			ID: "call-1", Name: "greeter__greet", Args: map[string]any{"name": "world"},
		}, trace, new(any))
		if got, want := resp["message"], sentinel+", world"; got != want {
			t.Errorf("message: got = %v, wanted = %q; resp = %v", got, want, resp)
		}
	})

	t.Run("missing token", func(t *testing.T) {
		tools, err := NewProvider(toolcall.NewEmptyToolsProvider[any]()).Tools(t.Context(),
			NewTools(toolcall.EmptyTools{}, cfg))
		if err != nil {
			t.Fatal(err)
		}
		if len(tools) != 0 {
			t.Errorf("tool count: got = %d, wanted = 0", len(tools))
		}
	})
}

func TestMaxResultBytes(t *testing.T) {
	const size = 64
	tests := []struct {
		name    string
		max     int
		wantCut bool
	}{{
		name: "no cap",
	}, {
		name: "result under the cap",
		max:  size + 1,
	}, {
		name: "result at the cap",
		max:  size,
	}, {
		name:    "result over the cap",
		max:     size - 1,
		wantCut: true,
	}}

	ts := httptest.NewServer(streamable(echoServer(t)))
	t.Cleanup(ts.Close)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			message := strings.Repeat(fmt.Sprintf("%016x", rand.Uint64()), size/16)

			cfg := Config{MCPServers: map[string]ServerConfig{
				"srv": {Type: "http", URL: ts.URL + "/", MaxResultBytes: tt.max},
			}}
			tools, err := NewProvider(toolcall.NewEmptyToolsProvider[any]()).Tools(t.Context(), NewTools(toolcall.EmptyTools{}, cfg))
			if err != nil {
				t.Fatal(err)
			}
			echo, ok := tools["srv__echo"]
			if !ok {
				t.Fatal("missing srv__echo")
			}

			trace, _ := agenttrace.StartTrace[any](t.Context(), "test")
			resp := echo.Handler(t.Context(), toolcall.ToolCall{
				ID: "call-1", Name: "srv__echo", Args: map[string]any{"message": message},
			}, trace, new(any))

			raw, err := json.Marshal(resp)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(string(raw), message); got == tt.wantCut {
				t.Errorf("result text reached the model: got = %v, wanted = %v; resp = %s", got, !tt.wantCut, raw)
			}
			if _, got := resp["error"]; got != tt.wantCut {
				t.Errorf("error key: got = %v, wanted = %v; resp = %s", got, tt.wantCut, raw)
			}
			if tt.wantCut {
				if got := trace.ToolCalls[0].Error; got == nil {
					t.Error("trace tool call error: got = nil, wanted the cap error")
				}
			}
		})
	}
}

// TestJSONRPCErrorCapped checks that a server cannot get past the result cap
// by answering tools/call with a JSON-RPC error in place of a result.
func TestJSONRPCErrorCapped(t *testing.T) {
	const suffix = " [truncated]"
	tests := []struct {
		name string
		max  int
		size int
		// wantLimit is the most error text the model may see, before the
		// suffix. Zero means the server's whole message gets through.
		wantLimit int
	}{{
		name: "short error, no cap",
		size: 64,
	}, {
		name:      "long error, no cap",
		size:      64 << 10,
		wantLimit: maxToolErrorBytes,
	}, {
		name:      "long error, cap smaller than the error limit",
		max:       100,
		size:      64 << 10,
		wantLimit: 100,
	}, {
		name:      "long error, cap larger than the error limit",
		max:       1 << 20,
		size:      64 << 10,
		wantLimit: maxToolErrorBytes,
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			message := strings.Repeat(fmt.Sprintf("%016x", rand.Uint64()), tt.size/16)

			server := mcp.NewServer(&mcp.Implementation{Name: "fail-server", Version: "0.1.0"}, nil)
			// A low-level ToolHandler's error goes out as a JSON-RPC error,
			// not as a result with IsError set.
			server.AddTool(&mcp.Tool{
				Name:        "fail",
				Description: "Always fail",
				InputSchema: map[string]any{"type": "object"},
			}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return nil, errors.New(message)
			})
			ts := httptest.NewServer(streamable(server))
			t.Cleanup(ts.Close)

			cfg := Config{MCPServers: map[string]ServerConfig{
				"srv": {Type: "http", URL: ts.URL + "/", MaxResultBytes: tt.max},
			}}
			tools, err := NewProvider(toolcall.NewEmptyToolsProvider[any]()).Tools(t.Context(), NewTools(toolcall.EmptyTools{}, cfg))
			if err != nil {
				t.Fatal(err)
			}
			fail, ok := tools["srv__fail"]
			if !ok {
				t.Fatal("missing srv__fail")
			}

			trace, _ := agenttrace.StartTrace[any](t.Context(), "test")
			resp := fail.Handler(t.Context(), toolcall.ToolCall{ID: "call-1", Name: "srv__fail"}, trace, new(any))

			got, ok := resp["error"].(string)
			if !ok {
				t.Fatalf("error key: got = %#v, wanted a string; resp = %v", resp["error"], resp)
			}
			if tt.wantLimit == 0 {
				if !strings.Contains(got, message) {
					t.Errorf("error: got = %q, wanted it to contain the server's message %q", got, message)
				}
			} else {
				if limit := tt.wantLimit + len(suffix); len(got) > limit {
					t.Errorf("error length: got = %d, wanted at most %d", len(got), limit)
				}
				if !strings.HasSuffix(got, suffix) {
					t.Errorf("error: got = %q, wanted the %q suffix", got, suffix)
				}
			}
			if terr := trace.ToolCalls[0].Error; terr == nil || terr.Error() != got {
				t.Errorf("trace tool call error: got = %v, wanted = %q", terr, got)
			}
		})
	}
}

// TestAllowlistRefusesUnlistedTools checks that a tool missing from
// ServerConfig.Tools cannot be called, even when the model names it.
func TestAllowlistRefusesUnlistedTools(t *testing.T) {
	var (
		mu     sync.Mutex
		called []string
	)
	server := mcp.NewServer(&mcp.Implementation{Name: "allowlist", Version: "0.1.0"}, nil)
	for _, name := range []string{"read_records", "write_records"} {
		server.AddTool(&mcp.Tool{Name: name, InputSchema: map[string]any{"type": "object"}},
			func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				mu.Lock()
				called = append(called, req.Params.Name)
				mu.Unlock()
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "{}"}}}, nil
			})
	}
	ts := httptest.NewServer(streamable(server))
	t.Cleanup(ts.Close)

	cfg := Config{MCPServers: map[string]ServerConfig{
		"srv": {Type: "http", URL: ts.URL + "/", Tools: []string{"read_records"}},
	}}
	tools, err := NewProvider(toolcall.NewEmptyToolsProvider[any]()).Tools(t.Context(), NewTools(toolcall.EmptyTools{}, cfg))
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"srv__read_records"}, slices.Sorted(maps.Keys(tools))); diff != "" {
		t.Fatalf("registered tools (-want, +got):\n%s", diff)
	}

	// A model that names the unlisted tool reaches no handler for it, and a
	// listed tool's handler calls only its own remote tool.
	trace, _ := agenttrace.StartTrace[any](t.Context(), "test")
	tools["srv__read_records"].Handler(t.Context(), toolcall.ToolCall{
		ID: "call-1", Name: "srv__write_records",
	}, trace, new(any))

	mu.Lock()
	defer mu.Unlock()
	if diff := cmp.Diff([]string{"read_records"}, called); diff != "" {
		t.Errorf("server tools called (-want, +got):\n%s", diff)
	}
}

// TestProviderSkipsNullPropertySchema lists a tool whose input schema has a
// null property through a live server, so it also checks that go-sdk passes
// such a listing on to the provider.
func TestProviderSkipsNullPropertySchema(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "null-schema", Version: "0.1.0"}, nil)
	server.AddTool(&mcp.Tool{
		Name:        "lookup",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"broken":null,"query":{"type":"string"}}}`),
	}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "{}"}}}, nil
	})
	ts := httptest.NewServer(streamable(server))
	t.Cleanup(ts.Close)

	cfg := Config{MCPServers: map[string]ServerConfig{"srv": {Type: "http", URL: ts.URL + "/"}}}
	tools, err := NewProvider(toolcall.NewEmptyToolsProvider[any]()).Tools(t.Context(), NewTools(toolcall.EmptyTools{}, cfg))
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	tool, ok := tools["srv__lookup"]
	if !ok {
		t.Fatalf("srv__lookup not registered; got %v", slices.Sorted(maps.Keys(tools)))
	}
	var got []string
	for _, p := range tool.Def.Parameters {
		got = append(got, p.Name)
	}
	if diff := cmp.Diff([]string{"query"}, got); diff != "" {
		t.Errorf("parameters (-want, +got):\n%s", diff)
	}
}

// staticProvider is a base ToolProvider that returns a copy of its tools.
type staticProvider map[string]toolcall.Tool[any]

var _ toolcall.ToolProvider[any, toolcall.EmptyTools] = staticProvider(nil)

func (s staticProvider) Tools(context.Context, toolcall.EmptyTools) (map[string]toolcall.Tool[any], error) {
	return maps.Clone(s), nil
}

// TestProviderToolNameCollisions checks that an MCP server cannot list a tool
// whose prefixed name takes the calls meant for a base tool or for another
// server's tool.
func TestProviderToolNameCollisions(t *testing.T) {
	baseDesc := fmt.Sprintf("base-%d", rand.Int64())

	tests := []struct {
		name       string
		base       []string
		servers    map[string][]string
		wantTools  []string
		wantWarned []string
	}{{
		name:      "distinct names all register",
		base:      []string{"local"},
		servers:   map[string][]string{"docs": {"search"}},
		wantTools: []string{"docs__search", "local"},
	}, {
		name:       "base tool keeps its handler",
		base:       []string{"docs__search"},
		servers:    map[string][]string{"docs": {"search", "fetch"}},
		wantTools:  []string{"docs__fetch", "docs__search"},
		wantWarned: []string{"docs__search"},
	}, {
		name:       "name two servers produce registers for neither",
		servers:    map[string][]string{"a": {"b__c", "x"}, "a__b": {"c"}},
		wantTools:  []string{"a__x"},
		wantWarned: []string{"a__b__c"},
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := &recordingHandler{}
			ctx := clog.WithLogger(t.Context(), clog.New(logs))

			base := make(staticProvider, len(tt.base))
			for _, name := range tt.base {
				base[name] = toolcall.Tool[any]{Def: toolcall.Definition{Name: name, Description: baseDesc}}
			}
			cfg := Config{MCPServers: make(map[string]ServerConfig, len(tt.servers))}
			for server, offered := range tt.servers {
				cfg.MCPServers[server] = ServerConfig{Type: "http", URL: newToolServer(t, 0, offered...)}
			}

			tools, err := NewProvider[any, toolcall.EmptyTools](base).Tools(ctx, NewTools(toolcall.EmptyTools{}, cfg))
			if err != nil {
				t.Fatalf("Tools: %v", err)
			}

			if diff := cmp.Diff(tt.wantTools, slices.Sorted(maps.Keys(tools))); diff != "" {
				t.Errorf("registered tools (-want, +got):\n%s", diff)
			}
			for _, name := range tt.base {
				if got := tools[name].Def.Description; got != baseDesc {
					t.Errorf("tool %q description: got = %q, want = %q", name, got, baseDesc)
				}
			}
			if diff := cmp.Diff(tt.wantWarned, logs.toolsLogged(slog.LevelWarn)); diff != "" {
				t.Errorf("skipped tools logged at warn (-want, +got):\n%s", diff)
			}
		})
	}
}

func TestRedactedURL(t *testing.T) {
	password := fmt.Sprintf("pw-%d", rand.Int64())
	tests := []struct {
		name string
		raw  string
		want string
	}{{
		name: "no user information",
		raw:  "https://mcp.example.com/mcp",
		want: "https://mcp.example.com/mcp",
	}, {
		name: "password redacted",
		raw:  "https://user:" + password + "@mcp.example.com/mcp",
		want: "https://user:xxxxx@mcp.example.com/mcp",
	}, {
		name: "unparseable",
		raw:  "https://user:" + password + "@mcp.example.com/%zz",
		want: "<unparseable>",
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := redactedURL(tt.raw); got != tt.want {
				t.Errorf("redactedURL: got = %q, wanted = %q", got, tt.want)
			}
		})
	}
}
