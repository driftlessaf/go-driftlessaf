/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/toolcall"
	"github.com/google/go-cmp/cmp"
	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// recordedSpan is what TestSetupSpans checks of an ended span.
type recordedSpan struct {
	Name          string
	Kind          oteltrace.SpanKind
	ChildOfCaller bool
	Attributes    map[string]any
	Status        codes.Code
	Description   string
}

// rejectMethod serves next, except that it answers a JSON-RPC request for
// method with status and a plain-text body.
func rejectMethod(next http.Handler, method string, status int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var msg struct {
			Method string `json:"method"`
		}
		if json.Unmarshal(body, &msg) == nil && msg.Method == method {
			http.Error(w, http.StatusText(status), status)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, r)
	})
}

// toolsServer returns an MCP server that offers the named tools.
func toolsServer(names ...string) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "setup-trace", Version: "0.1.0"}, nil)
	for _, name := range names {
		server.AddTool(&mcp.Tool{Name: name, InputSchema: map[string]any{"type": "object"}},
			func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "{}"}}}, nil
			})
	}
	return server
}

// serve serves h on a test server and returns its URL with a trailing slash.
func serve(t *testing.T, h http.Handler) string {
	t.Helper()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return ts.URL + "/"
}

// negotiatedVersion connects to the server at rawURL and returns the
// protocol version the session negotiates.
func negotiatedVersion(t *testing.T, rawURL string) string {
	t.Helper()
	session, err := Connect(t.Context(), "probe", ServerConfig{Type: "http", URL: rawURL}, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer session.Close()
	version := protocolVersion(session)
	if version == "" {
		t.Fatal("negotiated protocol version: got = empty, wanted = set")
	}
	return version
}

// spanAttrs returns the attributes every span of a request to the server
// named server at rawURL records, with extra added.
func spanAttrs(t *testing.T, method, server, rawURL string, extra map[string]any) map[string]any {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	attrs := map[string]any{
		"mcp.method.name":       method,
		serverNameKey:           server,
		"network.transport":     "tcp",
		"network.protocol.name": "http",
		"server.address":        u.Hostname(),
		"server.port":           int64(port),
	}
	maps.Copy(attrs, extra)
	return attrs
}

// TestSetupSpans checks the spans that connecting to a server and listing
// its tools record. It replaces the global tracer provider, so it must not
// run in parallel with other tests.
func TestSetupSpans(t *testing.T) {
	server := fmt.Sprintf("srv%d", rand.Int64N(1_000_000))
	password := fmt.Sprintf("password-%d", rand.Int64())
	secret := fmt.Sprintf("secret-%d", rand.Int64())

	tests := []struct {
		name string
		// setup serves the case's MCP server and returns the server's
		// config, the base tools, and the spans the setup should record.
		// It runs before the span recorder is installed, so the probes it
		// makes record nothing.
		setup     func(t *testing.T) (ServerConfig, []string, []recordedSpan)
		wantTools []string
		// descriptionPrefix makes each wanted span description a prefix
		// of the recorded one, for errors whose text depends on the OS.
		descriptionPrefix bool
	}{{
		name: "connect and list",
		setup: func(t *testing.T) (ServerConfig, []string, []recordedSpan) {
			rawURL := serve(t, streamable(toolsServer("alpha", "beta")))
			version := negotiatedVersion(t, rawURL)
			return ServerConfig{Type: "http", URL: rawURL}, nil, []recordedSpan{{
				Name:          methodDiscover,
				Kind:          oteltrace.SpanKindClient,
				ChildOfCaller: true,
				Attributes: spanAttrs(t, methodDiscover, server, rawURL, map[string]any{
					"mcp.protocol.version": version,
				}),
			}, {
				Name:          methodListTools,
				Kind:          oteltrace.SpanKindClient,
				ChildOfCaller: true,
				Attributes: spanAttrs(t, methodListTools, server, rawURL, map[string]any{
					"mcp.protocol.version":          version,
					"driftlessaf.mcp.tools.offered": int64(2),
				}),
			}}
		},
		wantTools: []string{"alpha", "beta"},
	}, {
		name: "server without server/discover",
		setup: func(t *testing.T) (ServerConfig, []string, []recordedSpan) {
			rawURL := serve(t, rejectMethod(streamable(toolsServer("alpha")), methodDiscover, http.StatusBadRequest))
			version := negotiatedVersion(t, rawURL)
			return ServerConfig{Type: "http", URL: rawURL}, nil, []recordedSpan{{
				Name:          methodInitialize,
				Kind:          oteltrace.SpanKindClient,
				ChildOfCaller: true,
				Attributes: spanAttrs(t, methodInitialize, server, rawURL, map[string]any{
					"mcp.protocol.version": version,
				}),
			}, {
				Name:          methodListTools,
				Kind:          oteltrace.SpanKindClient,
				ChildOfCaller: true,
				Attributes: spanAttrs(t, methodListTools, server, rawURL, map[string]any{
					"mcp.protocol.version":          version,
					"driftlessaf.mcp.tools.offered": int64(1),
				}),
			}}
		},
		wantTools: []string{"alpha"},
	}, {
		name: "unreachable server",
		setup: func(t *testing.T) (ServerConfig, []string, []recordedSpan) {
			ts := httptest.NewServer(http.NotFoundHandler())
			ts.Close()
			u, err := url.Parse(ts.URL)
			if err != nil {
				t.Fatal(err)
			}
			u.User = url.UserPassword("agent", password)
			u.Path = "/mcp"
			u.RawQuery = "key=" + secret
			return ServerConfig{Type: "http", URL: u.String()}, nil, []recordedSpan{{
				Name:          methodInitialize,
				Kind:          oteltrace.SpanKindClient,
				ChildOfCaller: true,
				Attributes: spanAttrs(t, methodInitialize, server, ts.URL, map[string]any{
					"error.type": "_OTHER",
				}),
				Status:      codes.Error,
				Description: "dial tcp ",
			}}
		},
		descriptionPrefix: true,
	}, {
		name: "POST redirected to a GET that fails",
		setup: func(t *testing.T) (ServerConfig, []string, []recordedSpan) {
			mux := http.NewServeMux()
			mux.HandleFunc("POST /{$}", func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/moved", http.StatusFound)
			})
			mux.HandleFunc("/moved", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusMethodNotAllowed)
			})
			rawURL := serve(t, mux)
			return ServerConfig{Type: "http", URL: rawURL}, nil, []recordedSpan{{
				Name:          methodInitialize,
				Kind:          oteltrace.SpanKindClient,
				ChildOfCaller: true,
				Attributes: spanAttrs(t, methodInitialize, server, rawURL, map[string]any{
					"error.type": "405",
				}),
				Status:      codes.Error,
				Description: "405 Method Not Allowed",
			}}
		},
	}, {
		name: "server refuses the token",
		setup: func(t *testing.T) (ServerConfig, []string, []recordedSpan) {
			verifier := func(context.Context, string, *http.Request) (*sdkauth.TokenInfo, error) {
				return nil, sdkauth.ErrInvalidToken
			}
			rawURL := serve(t, sdkauth.RequireBearerToken(verifier, nil)(streamable(toolsServer("alpha"))))
			return ServerConfig{Type: "http", URL: rawURL}, nil, []recordedSpan{{
				Name:          methodInitialize,
				Kind:          oteltrace.SpanKindClient,
				ChildOfCaller: true,
				Attributes: spanAttrs(t, methodInitialize, server, rawURL, map[string]any{
					"error.type": "401",
				}),
				Status:      codes.Error,
				Description: "401 Unauthorized",
			}}
		},
	}, {
		name: "server refuses tools/list",
		setup: func(t *testing.T) (ServerConfig, []string, []recordedSpan) {
			rawURL := serve(t, rejectMethod(streamable(toolsServer("alpha")), methodListTools, http.StatusForbidden))
			version := negotiatedVersion(t, rawURL)
			return ServerConfig{Type: "http", URL: rawURL}, nil, []recordedSpan{{
				Name:          methodDiscover,
				Kind:          oteltrace.SpanKindClient,
				ChildOfCaller: true,
				Attributes: spanAttrs(t, methodDiscover, server, rawURL, map[string]any{
					"mcp.protocol.version": version,
				}),
			}, {
				Name:          methodListTools,
				Kind:          oteltrace.SpanKindClient,
				ChildOfCaller: true,
				Attributes: spanAttrs(t, methodListTools, server, rawURL, map[string]any{
					"mcp.protocol.version": version,
					"error.type":           "403",
				}),
				Status:      codes.Error,
				Description: "403 Forbidden",
			}}
		},
	}, {
		name: "tools list and name checks leave tools out",
		setup: func(t *testing.T) (ServerConfig, []string, []recordedSpan) {
			rawURL := serve(t, streamable(toolsServer("alpha", "beta", "gamma", "epsilon")))
			version := negotiatedVersion(t, rawURL)
			sc := ServerConfig{Type: "http", URL: rawURL, Tools: []string{"alpha", "delta", "epsilon"}}
			return sc, []string{server + "__epsilon"}, []recordedSpan{{
				Name:          methodDiscover,
				Kind:          oteltrace.SpanKindClient,
				ChildOfCaller: true,
				Attributes: spanAttrs(t, methodDiscover, server, rawURL, map[string]any{
					"mcp.protocol.version": version,
				}),
			}, {
				Name:          methodListTools,
				Kind:          oteltrace.SpanKindClient,
				ChildOfCaller: true,
				Attributes: spanAttrs(t, methodListTools, server, rawURL, map[string]any{
					"mcp.protocol.version":              version,
					"driftlessaf.mcp.tools.offered":     int64(4),
					"driftlessaf.mcp.tools.excluded":    []string{"beta", "gamma"},
					"driftlessaf.mcp.tools.missing":     []string{"delta"},
					"driftlessaf.mcp.tools.conflicting": []string{server + "__epsilon"},
				}),
			}}
		},
		wantTools: []string{"alpha"},
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc, baseNames, want := tt.setup(t)

			sr := tracetest.NewSpanRecorder()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
			otel.SetTracerProvider(tp)
			t.Cleanup(func() { otel.SetTracerProvider(noop.NewTracerProvider()) })
			ctx, caller := tp.Tracer("test").Start(t.Context(), "caller")
			defer caller.End()

			base := make(staticProvider, len(baseNames))
			for _, name := range baseNames {
				base[name] = toolcall.Tool[any]{Def: toolcall.Definition{Name: name}}
			}
			cfg := Config{MCPServers: map[string]ServerConfig{server: sc}}
			tools, err := NewProvider[any, toolcall.EmptyTools](base).Tools(ctx, NewTools(toolcall.EmptyTools{}, cfg))
			if err != nil {
				t.Fatalf("Tools: %v", err)
			}

			var gotTools []string
			for name := range tools {
				if remote, ok := strings.CutPrefix(name, server+"__"); ok && !slices.Contains(baseNames, name) {
					gotTools = append(gotTools, remote)
				}
			}
			slices.Sort(gotTools)
			if diff := cmp.Diff(tt.wantTools, gotTools); diff != "" {
				t.Errorf("registered MCP tools (-want, +got):\n%s", diff)
			}

			callerSC := caller.SpanContext()
			got := make([]recordedSpan, 0, len(sr.Ended()))
			for _, span := range sr.Ended() {
				attrs := make(map[string]any, len(span.Attributes()))
				for _, kv := range span.Attributes() {
					attrs[string(kv.Key)] = kv.Value.AsInterface()
				}
				got = append(got, recordedSpan{
					Name:          span.Name(),
					Kind:          span.SpanKind(),
					ChildOfCaller: span.Parent().TraceID() == callerSC.TraceID() && span.Parent().SpanID() == callerSC.SpanID(),
					Attributes:    attrs,
					Status:        span.Status().Code,
					Description:   span.Status().Description,
				})
			}
			if tt.descriptionPrefix {
				for i := range min(len(want), len(got)) {
					if strings.HasPrefix(got[i].Description, want[i].Description) {
						got[i].Description = want[i].Description
					}
				}
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("spans (-want, +got):\n%s", diff)
			}
			for _, span := range got {
				for _, leak := range []string{password, secret} {
					if strings.Contains(fmt.Sprint(span), leak) {
						t.Errorf("span %s records a URL credential: %v", span.Name, span)
					}
				}
			}
		})
	}
}

// TestListToolsTraceMeta checks that a tools/list request sends the W3C
// trace context of its span in its _meta. It replaces the global tracer
// provider, so it must not run in parallel with other tests.
func TestListToolsTraceMeta(t *testing.T) {
	t.Cleanup(func() { otel.SetTracerProvider(noop.NewTracerProvider()) })
	sr := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr)))

	metas := make(chan map[string]any, 1)
	server := toolsServer("alpha")
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == methodListTools {
				select {
				case metas <- req.GetParams().GetMeta():
				default:
				}
			}
			return next(ctx, method, req)
		}
	})
	cfg := Config{MCPServers: map[string]ServerConfig{"srv": {Type: "http", URL: serve(t, streamable(server))}}}
	if _, err := NewProvider(toolcall.NewEmptyToolsProvider[any]()).Tools(t.Context(), NewTools(toolcall.EmptyTools{}, cfg)); err != nil {
		t.Fatalf("Tools: %v", err)
	}

	var meta map[string]any
	select {
	case meta = <-metas:
	default:
		t.Fatal("the server received no tools/list request")
	}
	span := endedSpan(sr, methodListTools)
	if span == nil {
		t.Fatal("span tools/list not found")
	}
	sc := span.SpanContext()
	if got, want := meta["traceparent"], "00-"+sc.TraceID().String()+"-"+sc.SpanID().String()+"-01"; got != want {
		t.Errorf("tools/list traceparent: got = %v, wanted = %q", got, want)
	}
}

// TestCollidingServersSpans checks that when two servers produce the same
// prefixed tool name, the tools/list span that ends second records it as
// conflicting and neither server's tool is registered. It replaces the
// global tracer provider, so it must not run in parallel with other tests.
func TestCollidingServersSpans(t *testing.T) {
	t.Cleanup(func() { otel.SetTracerProvider(noop.NewTracerProvider()) })
	sr := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr)))

	// Server "a" with tool "b__c" and server "a__b" with tool "c" both
	// produce "a__b__c".
	const clash = "a__b__c"
	cfg := Config{MCPServers: map[string]ServerConfig{
		"a":    {Type: "http", URL: serve(t, streamable(toolsServer("b__c")))},
		"a__b": {Type: "http", URL: serve(t, streamable(toolsServer("c")))},
	}}
	tools, err := NewProvider(toolcall.NewEmptyToolsProvider[any]()).Tools(t.Context(), NewTools(toolcall.EmptyTools{}, cfg))
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	if _, ok := tools[clash]; ok {
		t.Errorf("tool %q: got = registered, wanted = skipped", clash)
	}

	// The servers are listed in map order, so which one ends second varies.
	var conflicting [][]string
	for _, span := range sr.Ended() {
		if span.Name() != methodListTools {
			continue
		}
		var names []string
		for _, kv := range span.Attributes() {
			if kv.Key == "driftlessaf.mcp.tools.conflicting" {
				names = kv.Value.AsStringSlice()
			}
		}
		conflicting = append(conflicting, names)
	}
	if diff := cmp.Diff([][]string{nil, {clash}}, conflicting); diff != "" {
		t.Errorf("conflicting names per tools/list span, in end order (-want, +got):\n%s", diff)
	}
}

// TestListAllToolsTraceMeta checks that every tools/list page request, not
// only the first, sends the W3C trace context of ctx's span in its _meta.
func TestListAllToolsTraceMeta(t *testing.T) {
	ctx, span := sdktrace.NewTracerProvider().Tracer("test").Start(t.Context(), methodListTools)
	defer span.End()
	sc := span.SpanContext()
	want := "00-" + sc.TraceID().String() + "-" + sc.SpanID().String() + "-01"

	lister := &pagedLister{pages: map[string]*mcp.ListToolsResult{
		"":   toolPage("c1", "a"),
		"c1": toolPage("c2", "b"),
		"c2": toolPage("", "c"),
	}}
	var got []any
	list := func(ctx context.Context, params *mcp.ListToolsParams) (*mcp.ListToolsResult, error) {
		got = append(got, params.Meta["traceparent"])
		return lister.list(ctx, params)
	}
	if _, err := listAllTools(ctx, list); err != nil {
		t.Fatalf("listAllTools: %v", err)
	}
	if diff := cmp.Diff([]any{want, want, want}, got); diff != "" {
		t.Errorf("traceparent per page (-want, +got):\n%s", diff)
	}
}

// TestListedToolNames checks that a tools/list span records each list of
// tool names sorted, once per name, and capped in count and length, whatever
// the server lists.
func TestListedToolNames(t *testing.T) {
	offered := make([]string, 0, 2*maxTracedToolNames)
	for i := range 2 * maxTracedToolNames {
		offered = append(offered, fmt.Sprintf("tool_%03d_%d", i, rand.Int64N(1_000)))
	}
	shuffled := slices.Clone(offered)
	rand.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })

	sr := tracetest.NewSpanRecorder()
	_, span := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr)).Tracer("test").Start(t.Context(), methodListTools)
	long := "srv__" + strings.Repeat("x", 4*maxTracedToolNameBytes)
	requestSpan{Span: span}.listed(len(offered), shuffled, nil, []string{"srv__b", long, "srv__a", "srv__b"})
	span.End()

	got := make(map[string]any)
	for _, kv := range sr.Ended()[0].Attributes() {
		got[string(kv.Key)] = kv.Value.AsInterface()
	}
	want := map[string]any{
		"driftlessaf.mcp.tools.offered":     int64(len(offered)),
		"driftlessaf.mcp.tools.excluded":    offered[:maxTracedToolNames],
		"driftlessaf.mcp.tools.conflicting": []string{"srv__a", "srv__b", long[:maxTracedToolNameBytes] + " [truncated]"},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("tools/list attributes (-want, +got):\n%s", diff)
	}
}

func TestHandshakeMethod(t *testing.T) {
	tests := []struct {
		version string
		want    string
	}{
		{version: "2026-07-28", want: methodDiscover},
		{version: "2027-01-15", want: methodDiscover},
		{version: "2025-11-25", want: methodInitialize},
		{version: "", want: methodInitialize},
	}
	for _, tt := range tests {
		t.Run(tt.version, func(t *testing.T) {
			if got := handshakeMethod(tt.version); got != tt.want {
				t.Errorf("handshakeMethod(%q): got = %q, wanted = %q", tt.version, got, tt.want)
			}
		})
	}
}

func TestRequestErrorType(t *testing.T) {
	sessionID := fmt.Sprintf("session-%d", rand.Int64())
	password := fmt.Sprintf("password-%d", rand.Int64())
	refused := errors.New("dial tcp 192.0.2.1:443: connect: connection refused")

	tests := []struct {
		name            string
		err             error
		code            int
		wantErrorType   string
		wantRPCStatus   string
		wantDescription string
	}{{
		name:            "JSON-RPC error wins over the HTTP status",
		err:             fmt.Errorf("calling %q: %w", "tools/list", &jsonrpc.Error{Code: jsonrpc.CodeInvalidRequest, Message: "bad request"}),
		code:            http.StatusBadRequest,
		wantErrorType:   "-32600",
		wantRPCStatus:   "-32600",
		wantDescription: "bad request",
	}, {
		name:            "HTTP status without a JSON-RPC error",
		err:             errors.New(`calling "initialize": sending "initialize": Unauthorized`),
		code:            http.StatusUnauthorized,
		wantErrorType:   "401",
		wantDescription: "401 Unauthorized",
	}, {
		name:            "network error drops the URL",
		err:             fmt.Errorf("sending: %w", &url.Error{Op: "Post", URL: "https://agent:" + password + "@mcp.example.com/mcp", Err: refused}),
		wantErrorType:   "_OTHER",
		wantDescription: refused.Error(),
	}, {
		name:            "deadline after a successful response",
		err:             fmt.Errorf("calling %q: %w", "tools/list", context.DeadlineExceeded),
		code:            http.StatusOK,
		wantErrorType:   "timeout",
		wantDescription: "",
	}, {
		name:          "other error keeps its text out",
		err:           fmt.Errorf("mismatching session IDs %q and %q", sessionID, sessionID+"x"),
		code:          http.StatusOK,
		wantErrorType: "_OTHER",
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotErrorType, gotRPCStatus := requestErrorType(tt.err, tt.code)
			if gotErrorType != tt.wantErrorType {
				t.Errorf("error type: got = %q, wanted = %q", gotErrorType, tt.wantErrorType)
			}
			if gotRPCStatus != tt.wantRPCStatus {
				t.Errorf("rpc status: got = %q, wanted = %q", gotRPCStatus, tt.wantRPCStatus)
			}
			if got := errorDescription(tt.err, tt.code); got != tt.wantDescription {
				t.Errorf("description: got = %q, wanted = %q", got, tt.wantDescription)
			}
		})
	}
}

// failingTransport is a base RoundTripper whose every request fails.
type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("connection reset by peer")
}

// statusResponder is a base RoundTripper that answers every request with
// its status.
type statusResponder int

func (s statusResponder) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: int(s), Body: http.NoBody, Request: req}, nil
}

func TestStatusTransport(t *testing.T) {
	tests := []struct {
		name   string
		method string
		// via is the method of the request whose redirect led to this
		// one, or empty when the request follows no redirect.
		via    string
		base   http.RoundTripper
		before int
		want   int
	}{{
		name:   "POST records the status",
		method: http.MethodPost,
		base:   statusResponder(http.StatusUnauthorized),
		want:   http.StatusUnauthorized,
	}, {
		name:   "POST without a response clears an earlier status",
		method: http.MethodPost,
		base:   failingTransport{},
		before: http.StatusServiceUnavailable,
		want:   0,
	}, {
		name:   "POST the Authenticator fails clears an earlier status",
		method: http.MethodPost,
		base: &authTransport{
			base:   statusResponder(http.StatusNotFound),
			auth:   failingAuth{err: errors.New("minting token")},
			origin: "https://mcp.example.com:443",
		},
		before: http.StatusNotFound,
		want:   0,
	}, {
		name:   "GET leaves the status alone",
		method: http.MethodGet,
		base:   statusResponder(http.StatusMethodNotAllowed),
		before: http.StatusOK,
		want:   http.StatusOK,
	}, {
		name:   "GET a POST redirected to records the status",
		method: http.MethodGet,
		via:    http.MethodPost,
		base:   statusResponder(http.StatusMethodNotAllowed),
		before: http.StatusFound,
		want:   http.StatusMethodNotAllowed,
	}, {
		name:   "GET a GET redirected to leaves the status alone",
		method: http.MethodGet,
		via:    http.MethodGet,
		base:   statusResponder(http.StatusMethodNotAllowed),
		before: http.StatusOK,
		want:   http.StatusOK,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, rs := withResponseStatus(t.Context())
			rs.set(tt.before)
			req, err := http.NewRequestWithContext(ctx, tt.method, "https://mcp.example.com/mcp", http.NoBody)
			if err != nil {
				t.Fatal(err)
			}
			if tt.via != "" {
				req.Response = &http.Response{
					StatusCode: http.StatusFound,
					Request:    &http.Request{Method: tt.via},
				}
			}
			resp, _ := (&statusTransport{base: tt.base}).RoundTrip(req)
			if resp != nil {
				resp.Body.Close()
			}
			if got := rs.get(); got != tt.want {
				t.Errorf("recorded status: got = %d, wanted = %d", got, tt.want)
			}
		})
	}
}
