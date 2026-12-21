/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpevents_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/agents/toolcall/mcpclient"
	"chainguard.dev/driftlessaf/agents/toolcall/mcpevents"
	"github.com/google/go-cmp/cmp"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// seen is one HTTP request the test server received: its Mcp-Method and
// Mcp-Name headers, and whether Mcp-Name was present.
type seen struct {
	method  string
	name    string
	hasName bool
}

// recorder records the routing headers of each request before passing it on.
type recorder struct {
	next http.Handler

	mu   sync.Mutex
	reqs []seen
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	name, hasName := req.Header["Mcp-Name"]
	r.mu.Lock()
	r.reqs = append(r.reqs, seen{
		method:  req.Header.Get("Mcp-Method"),
		name:    strings.Join(name, ","),
		hasName: hasName,
	})
	r.mu.Unlock()
	r.next.ServeHTTP(w, req)
}

// eventsRequests returns the recorded requests whose Mcp-Method starts with
// "events/".
func (r *recorder) eventsRequests() []seen {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []seen
	for _, s := range r.reqs {
		if strings.HasPrefix(s.method, "events/") {
			out = append(out, s)
		}
	}
	return out
}

// ignoreMeta compares _meta as equal: the MCP SDK adds its own entries to
// request and result _meta, such as the protocol version and server info.
var ignoreMeta = cmp.Comparer(func(_, _ mcp.Meta) bool { return true })

// handlers are the test server's events/list and events/poll handlers. A
// nil handler leaves the method unregistered.
type handlers struct {
	list func(*mcpevents.ListEventsParams) (*mcpevents.ListEventsResult, error)
	poll func(*mcpevents.PollEventsParams) (*mcpevents.PollEventsResult, error)
	// wrap, when set, wraps the server's HTTP handler.
	wrap func(http.Handler) http.Handler
}

// serve starts a stateless Streamable HTTP server that advertises the events
// extension when advertise is set, and connects to it with mcpclient.Connect.
func serve(t *testing.T, advertise bool, h handlers) (*mcp.ClientSession, *recorder) {
	t.Helper()
	return serveWith(t, advertise, h, &mcp.StreamableHTTPOptions{Stateless: true})
}

// serveWith is serve with the handler options opts.
func serveWith(t *testing.T, advertise bool, h handlers, opts *mcp.StreamableHTTPOptions) (*mcp.ClientSession, *recorder) {
	t.Helper()
	caps := &mcp.ServerCapabilities{}
	if advertise {
		caps.AddExtension(mcpevents.ExtensionID, nil)
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "events-test", Version: "v0.0.1"}, &mcp.ServerOptions{Capabilities: caps})
	if h.list != nil {
		if err := mcp.AddReceivingCustomMethod(server, mcpevents.MethodList,
			func(_ context.Context, _ *mcp.ServerSession, p *mcpevents.ListEventsParams) (*mcpevents.ListEventsResult, error) {
				return h.list(p)
			}); err != nil {
			t.Fatalf("AddReceivingCustomMethod(%s): %v", mcpevents.MethodList, err)
		}
	}
	if h.poll != nil {
		if err := mcp.AddReceivingCustomMethod(server, mcpevents.MethodPoll,
			func(_ context.Context, _ *mcp.ServerSession, p *mcpevents.PollEventsParams) (*mcpevents.PollEventsResult, error) {
				return h.poll(p)
			}); err != nil {
			t.Fatalf("AddReceivingCustomMethod(%s): %v", mcpevents.MethodPoll, err)
		}
	}
	var handler http.Handler = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, opts)
	if h.wrap != nil {
		handler = h.wrap(handler)
	}
	rec := &recorder{next: handler}
	ts := httptest.NewServer(rec)
	t.Cleanup(ts.Close)

	session, err := mcpclient.Connect(t.Context(), "events", mcpclient.ServerConfig{Type: "http", URL: ts.URL}, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, rec
}

func TestConnectNegotiatesEventsRevision(t *testing.T) {
	session, _ := serve(t, true, handlers{})
	if got, want := session.InitializeResult().ProtocolVersion, "2026-07-28"; got != want {
		t.Errorf("protocol version: got = %q, want = %q", got, want)
	}
	if _, err := mcpevents.NewClient(session); err != nil {
		t.Errorf("NewClient: %v", err)
	}
}

func TestNewClientRefusesServerWithoutExtension(t *testing.T) {
	session, rec := serve(t, false, handlers{
		poll: func(*mcpevents.PollEventsParams) (*mcpevents.PollEventsResult, error) {
			return &mcpevents.PollEventsResult{}, nil
		},
	})
	_, err := mcpevents.NewClient(session)
	if !errors.Is(err, mcpevents.ErrNotSupported) {
		t.Fatalf("NewClient: got = %v, want an error wrapping ErrNotSupported", err)
	}
	if got := rec.eventsRequests(); len(got) != 0 {
		t.Errorf("events requests sent: got = %v, want none", got)
	}
}

func TestPoll(t *testing.T) {
	cursor := rand.Text()
	next := rand.Text()
	tests := []struct {
		name      string
		params    *mcpevents.PollEventsParams
		result    *mcpevents.PollEventsResult
		serverErr error
		// wantHeader is the Mcp-Name header the server must receive.
		wantHeader string
		want       *mcpevents.PollEventsResult
		// wantCode, when set, is the JSON-RPC error code Poll must return.
		wantCode int64
		wantErr  bool
	}{{
		name:       "first poll starts from now",
		params:     &mcpevents.PollEventsParams{Name: "package.published", Arguments: map[string]any{"package": "curl"}},
		result:     &mcpevents.PollEventsResult{ResultType: "complete", Cursor: &next, NextPollMs: 30000},
		wantHeader: "package.published",
		want:       &mcpevents.PollEventsResult{ResultType: "complete", Cursor: &next, NextPollMs: 30000},
	}, {
		name:   "events since the cursor",
		params: &mcpevents.PollEventsParams{Name: "package.published", Cursor: &cursor, MaxEvents: 20},
		result: &mcpevents.PollEventsResult{
			Events: []*mcpevents.Occurrence{
				{EventID: "evt_1", Name: "package.published", Timestamp: "2026-12-21T09:14:00Z", Data: json.RawMessage(`{"version":"8.18.0-r1"}`)},
				nil,
			},
			Cursor:  &next,
			HasMore: true,
		},
		wantHeader: "package.published",
		want: &mcpevents.PollEventsResult{
			Events: []*mcpevents.Occurrence{
				{EventID: "evt_1", Name: "package.published", Timestamp: "2026-12-21T09:14:00Z", Data: json.RawMessage(`{"version":"8.18.0-r1"}`)},
			},
			Cursor:  &next,
			HasMore: true,
		},
	}, {
		name:       "gap",
		params:     &mcpevents.PollEventsParams{Name: "package.published", Cursor: &cursor, MaxAgeMs: 300000},
		result:     &mcpevents.PollEventsResult{Cursor: &next, Truncated: true, NextPollMs: 1000},
		wantHeader: "package.published",
		want:       &mcpevents.PollEventsResult{Cursor: &next, Truncated: true, NextPollMs: 1000},
	}, {
		name:       "name that is not header-safe",
		params:     &mcpevents.PollEventsParams{Name: "paquet.publié"},
		result:     &mcpevents.PollEventsResult{},
		wantHeader: "=?base64?" + base64.StdEncoding.EncodeToString([]byte("paquet.publié")) + "?=",
		want:       &mcpevents.PollEventsResult{},
	}, {
		name:       "server ends the subscription",
		params:     &mcpevents.PollEventsParams{Name: "package.published", Cursor: &cursor},
		serverErr:  &jsonrpc.Error{Code: mcpevents.CodeForbidden, Message: "Forbidden"},
		wantHeader: "package.published",
		wantCode:   mcpevents.CodeForbidden,
	}, {
		name:       "result that is not complete",
		params:     &mcpevents.PollEventsParams{Name: "package.published"},
		result:     &mcpevents.PollEventsResult{ResultType: "input_required"},
		wantHeader: "package.published",
		wantErr:    true,
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got *mcpevents.PollEventsParams
			session, rec := serve(t, true, handlers{
				poll: func(p *mcpevents.PollEventsParams) (*mcpevents.PollEventsResult, error) {
					got = p
					return tc.result, tc.serverErr
				},
			})
			client, err := mcpevents.NewClient(session)
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}

			res, err := client.Poll(t.Context(), tc.params)

			switch {
			case tc.wantCode != 0:
				rpcErr, ok := errors.AsType[*jsonrpc.Error](err)
				if !ok || rpcErr.Code != tc.wantCode {
					t.Fatalf("Poll error: got = %v, want JSON-RPC code %d", err, tc.wantCode)
				}
			case tc.wantErr:
				if err == nil {
					t.Fatalf("Poll: got = %+v, want an error", res)
				}
			case err != nil:
				t.Fatalf("Poll: %v", err)
			default:
				if diff := cmp.Diff(tc.want, res, ignoreMeta); diff != "" {
					t.Errorf("Poll result (-want, +got):\n%s", diff)
				}
			}

			if diff := cmp.Diff(tc.params, got, ignoreMeta); diff != "" {
				t.Errorf("params the server got (-want, +got):\n%s", diff)
			}
			want := []seen{{method: mcpevents.MethodPoll, name: tc.wantHeader, hasName: true}}
			if diff := cmp.Diff(want, rec.eventsRequests(), cmp.AllowUnexported(seen{})); diff != "" {
				t.Errorf("events requests (-want, +got):\n%s", diff)
			}
		})
	}
}

func TestPollRefusesIncompleteParams(t *testing.T) {
	tests := []struct {
		name   string
		params *mcpevents.PollEventsParams
	}{
		{name: "nil params"},
		{name: "no event name", params: &mcpevents.PollEventsParams{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			session, rec := serve(t, true, handlers{
				poll: func(*mcpevents.PollEventsParams) (*mcpevents.PollEventsResult, error) {
					return &mcpevents.PollEventsResult{}, nil
				},
			})
			client, err := mcpevents.NewClient(session)
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			if _, err := client.Poll(t.Context(), tc.params); err == nil {
				t.Error("Poll: got = nil, want an error")
			}
			if got := rec.eventsRequests(); len(got) != 0 {
				t.Errorf("events requests sent: got = %v, want none", got)
			}
		})
	}
}

func TestList(t *testing.T) {
	built := &mcpevents.EventType{
		Name:          "package.published",
		Description:   "A package version was published.",
		Delivery:      []mcpevents.DeliveryMode{mcpevents.DeliveryPoll},
		InputSchema:   map[string]any{"type": "object"},
		PayloadSchema: map[string]any{"type": "object"},
	}
	failed := &mcpevents.EventType{
		Name:          "build.failed",
		Description:   "A package build failed.",
		Delivery:      []mcpevents.DeliveryMode{mcpevents.DeliveryPoll, mcpevents.DeliveryPush},
		InputSchema:   map[string]any{"type": "object"},
		PayloadSchema: map[string]any{"type": "object"},
	}
	tests := []struct {
		name string
		// pages maps a request cursor to the page the server answers.
		pages   func(cursor string) *mcpevents.ListEventsResult
		want    []*mcpevents.EventType
		wantErr bool
		// wantRequests, for an error row, is how many events/list requests
		// List sends before it gives up.
		wantRequests int
	}{{
		name: "two pages with a null entry",
		pages: func(cursor string) *mcpevents.ListEventsResult {
			if cursor == "" {
				return &mcpevents.ListEventsResult{Events: []*mcpevents.EventType{built, nil}, NextCursor: "p2"}
			}
			return &mcpevents.ListEventsResult{ResultType: "complete", Events: []*mcpevents.EventType{failed}}
		},
		want: []*mcpevents.EventType{built, failed},
	}, {
		name: "repeated cursor",
		pages: func(string) *mcpevents.ListEventsResult {
			return &mcpevents.ListEventsResult{Events: []*mcpevents.EventType{built}, NextCursor: "same"}
		},
		wantErr: true,
		// The second page repeats the first page's cursor, so List stops
		// there instead of reading to the page cap.
		wantRequests: 2,
	}, {
		name: "cursors that never end",
		pages: func(cursor string) *mcpevents.ListEventsResult {
			return &mcpevents.ListEventsResult{NextCursor: cursor + "x"}
		},
		wantErr:      true,
		wantRequests: 20,
	}, {
		name: "page that is not complete",
		pages: func(string) *mcpevents.ListEventsResult {
			return &mcpevents.ListEventsResult{ResultType: "input_required", Events: []*mcpevents.EventType{built}}
		},
		wantErr:      true,
		wantRequests: 1,
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			session, rec := serve(t, true, handlers{
				list: func(p *mcpevents.ListEventsParams) (*mcpevents.ListEventsResult, error) {
					return tc.pages(p.Cursor), nil
				},
			})
			client, err := mcpevents.NewClient(session)
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}

			got, err := client.List(t.Context())
			if tc.wantErr {
				if err == nil {
					t.Fatalf("List: got = %v, want an error", got)
				}
				if got := len(rec.eventsRequests()); got != tc.wantRequests {
					t.Errorf("events/list requests: got = %d, want = %d", got, tc.wantRequests)
				}
				return
			}
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			if diff := cmp.Diff(tc.want, got, ignoreMeta); diff != "" {
				t.Errorf("List (-want, +got):\n%s", diff)
			}
			// events/list names no event, so it carries no Mcp-Name.
			if i := slices.IndexFunc(rec.eventsRequests(), func(s seen) bool { return s.hasName }); i >= 0 {
				t.Errorf("events/list request %d has an Mcp-Name header", i)
			}
		})
	}
}

func TestPollTimesOut(t *testing.T) {
	stop := make(chan struct{})
	session, _ := serve(t, true, handlers{
		poll: func(*mcpevents.PollEventsParams) (*mcpevents.PollEventsResult, error) {
			<-stop
			return &mcpevents.PollEventsResult{}, nil
		},
	})
	// Runs before the server's own cleanup, which waits for the handler.
	t.Cleanup(func() { close(stop) })
	client, err := mcpevents.NewClient(session, mcpevents.WithRequestTimeout(20*time.Millisecond))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	if _, err := client.Poll(t.Context(), &mcpevents.PollEventsParams{Name: "package.published"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Poll: got = %v, want an error wrapping context.DeadlineExceeded", err)
	}
}

func TestPollRefusesLargeResponse(t *testing.T) {
	for _, jsonResponse := range []bool{true, false} {
		t.Run(fmt.Sprintf("json=%t", jsonResponse), func(t *testing.T) {
			var polls atomic.Int32
			session, _ := serveWith(t, true, handlers{
				poll: func(*mcpevents.PollEventsParams) (*mcpevents.PollEventsResult, error) {
					if polls.Add(1) > 1 {
						return &mcpevents.PollEventsResult{}, nil
					}
					data := json.RawMessage(`"` + strings.Repeat("a", 11<<20) + `"`)
					return &mcpevents.PollEventsResult{Events: []*mcpevents.Occurrence{{EventID: "1", Data: data}}}, nil
				},
			}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: jsonResponse})
			client, err := mcpevents.NewClient(session)
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			params := &mcpevents.PollEventsParams{Name: "package.published"}

			if _, err := client.Poll(t.Context(), params); err == nil {
				t.Fatal("Poll of an 11 MiB result: got = nil, want an error")
			}
			if _, err := client.Poll(t.Context(), params); err != nil {
				t.Errorf("next Poll on the session: %v", err)
			}
		})
	}
}

// interruptPolls answers each events/poll with a stream that ends after an
// event ID, and sends the result, whose cursor is cursor, on the GET that
// resumes the stream.
func interruptPolls(cursor string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		var id atomic.Value
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			switch {
			case req.Header.Get("Mcp-Method") == mcpevents.MethodPoll:
				var msg struct {
					ID json.RawMessage `json:"id"`
				}
				if err := json.NewDecoder(req.Body).Decode(&msg); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				id.Store(string(msg.ID))
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "id: 1\nretry: 1\ndata:\n\n")
			case req.Header.Get("Last-Event-ID") != "":
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"events\":[],\"cursor\":%q}}\n\n", id.Load(), cursor)
			default:
				next.ServeHTTP(w, req)
			}
		})
	}
}

func TestPollCapsResumedStream(t *testing.T) {
	tests := []struct {
		name    string
		size    int
		wantErr bool
	}{
		{name: "small result", size: 10},
		// Below the 16 MiB at which the MCP SDK refuses one event.
		{name: "result past the cap", size: 11 << 20, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			session, _ := serve(t, true, handlers{
				wrap: interruptPolls(strings.Repeat("a", tc.size)),
			})
			client, err := mcpevents.NewClient(session)
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}

			res, err := client.Poll(t.Context(), &mcpevents.PollEventsParams{Name: "package.published"})
			if tc.wantErr {
				if err == nil {
					t.Fatal("Poll: got = nil, want an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("Poll: %v", err)
			}
			if res.Cursor == nil || len(*res.Cursor) != tc.size {
				t.Errorf("cursor: got = %v, want %d bytes", res.Cursor, tc.size)
			}
		})
	}
}

func ExampleClient_Poll() {
	ctx := context.Background()
	session, err := mcpclient.Connect(ctx, "catalog", mcpclient.ServerConfig{
		Type: "http",
		URL:  "https://mcp.example.com/mcp",
	}, nil)
	if err != nil {
		fmt.Println(err)
		return
	}
	defer session.Close()

	client, err := mcpevents.NewClient(session)
	if err != nil {
		// The server does not offer events.
		fmt.Println(err)
		return
	}
	params := &mcpevents.PollEventsParams{
		Name:      "package.published",
		Arguments: map[string]any{"package": "curl"},
	}
	res, err := client.Poll(ctx, params)
	if err != nil {
		fmt.Println(err)
		return
	}
	for _, o := range res.Events {
		fmt.Println(o.EventID, o.Timestamp)
	}
	// Save res.Cursor for the next poll, and wait before it.
	params.Cursor = res.Cursor
	fmt.Println("next poll in", res.Wait(mcpevents.DefaultPollFloor))
}
