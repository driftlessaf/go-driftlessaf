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
	"maps"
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
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// seen is one HTTP request the test server received: its Mcp-Method and
// Mcp-Name headers, whether Mcp-Name was present, and its Mcp-Param-*
// headers.
type seen struct {
	method  string
	name    string
	hasName bool
	params  map[string]string
}

// recorder records the routing headers of each request before passing it on.
type recorder struct {
	next http.Handler

	mu   sync.Mutex
	reqs []seen
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	name, hasName := req.Header["Mcp-Name"]
	var params map[string]string
	for k, v := range req.Header {
		if strings.HasPrefix(k, "Mcp-Param-") {
			if params == nil {
				params = make(map[string]string)
			}
			params[k] = strings.Join(v, ",")
		}
	}
	r.mu.Lock()
	r.reqs = append(r.reqs, seen{
		method:  req.Header.Get("Mcp-Method"),
		name:    strings.Join(name, ","),
		hasName: hasName,
		params:  params,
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

// compareSeen compares recorded requests, with no Mcp-Param-* headers equal
// to an empty set of them.
var compareSeen = cmp.Options{cmp.AllowUnexported(seen{}), cmpopts.EquateEmpty()}

// listOf returns an events/list handler that answers types in one page.
func listOf(types ...*mcpevents.EventType) func(*mcpevents.ListEventsParams) (*mcpevents.ListEventsResult, error) {
	return func(*mcpevents.ListEventsParams) (*mcpevents.ListEventsResult, error) {
		return &mcpevents.ListEventsResult{Events: types}, nil
	}
}

// eventType returns a poll event type named name with the input schema in
// JSON.
func eventType(t *testing.T, name, inputSchema string) *mcpevents.EventType {
	t.Helper()
	var schema any
	if err := json.Unmarshal([]byte(inputSchema), &schema); err != nil {
		t.Fatalf("input schema of %q: %v", name, err)
	}
	return &mcpevents.EventType{
		Name:          name,
		Description:   "An event for tests.",
		Delivery:      []mcpevents.DeliveryMode{mcpevents.DeliveryPoll},
		InputSchema:   schema,
		PayloadSchema: map[string]any{"type": "object"},
	}
}

// packageSchema is the input schema of package.published in the tests. It
// mirrors the package argument in the Mcp-Param-Package header.
const packageSchema = `{"type":"object","properties":{"package":{"type":"string","x-mcp-header":"Package"},"limit":{"type":"integer","x-mcp-header":"Limit"}}}`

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
		// wantParams are the Mcp-Param-* headers the server must receive.
		wantParams map[string]string
		want       *mcpevents.PollEventsResult
		// wantCode, when set, is the JSON-RPC error code Poll must return.
		wantCode int64
		wantErr  bool
	}{{
		name:       "first poll starts from now",
		params:     &mcpevents.PollEventsParams{Name: "package.published", Arguments: map[string]any{"package": "curl"}},
		result:     &mcpevents.PollEventsResult{ResultType: "complete", Cursor: &next, NextPollMs: 30000},
		wantHeader: "package.published",
		wantParams: map[string]string{"Mcp-Param-Package": "curl"},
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
				list: listOf(eventType(t, "package.published", packageSchema), eventType(t, "paquet.publié", `{"type":"object"}`)),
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
			// The first poll of a fresh Client lists the event types first.
			want := []seen{
				{method: mcpevents.MethodList},
				{method: mcpevents.MethodPoll, name: tc.wantHeader, hasName: true, params: tc.wantParams},
			}
			if diff := cmp.Diff(want, rec.eventsRequests(), compareSeen); diff != "" {
				t.Errorf("events requests (-want, +got):\n%s", diff)
			}
		})
	}
}

func TestPollSendsTraceContext(t *testing.T) {
	const (
		spanParent   = "00-0102030405060708090a0b0c0d0e0f10-0102030405060708-01"
		callerParent = "00-100f0e0d0c0b0a090807060504030201-0807060504030201-01"
	)
	spanCtx := oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
		TraceID:    oteltrace.TraceID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		SpanID:     oteltrace.SpanID{1, 2, 3, 4, 5, 6, 7, 8},
		TraceFlags: oteltrace.FlagsSampled,
	})
	tests := []struct {
		name string
		span oteltrace.SpanContext
		meta mcp.Meta
		// want is the request's traceparent, or nil for none.
		want any
	}{
		{name: "span in the context", span: spanCtx, meta: mcp.Meta{"example.com/key": "value"}, want: spanParent},
		{name: "no span"},
		{name: "traceparent from the caller", span: spanCtx, meta: mcp.Meta{"traceparent": callerParent}, want: callerParent},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got mcp.Meta
			session, _ := serve(t, true, handlers{
				list: listOf(eventType(t, "package.published", packageSchema)),
				poll: func(p *mcpevents.PollEventsParams) (*mcpevents.PollEventsResult, error) {
					got = p.Meta
					return &mcpevents.PollEventsResult{}, nil
				},
			})
			params := &mcpevents.PollEventsParams{Name: "package.published"}
			params.Meta = maps.Clone(tc.meta)
			ctx := oteltrace.ContextWithSpanContext(t.Context(), tc.span)
			if _, err := newClient(t, session).Poll(ctx, params); err != nil {
				t.Fatalf("Poll: %v", err)
			}
			if got["traceparent"] != tc.want {
				t.Errorf("traceparent: got = %v, want = %v", got["traceparent"], tc.want)
			}
			if want := tc.meta["example.com/key"]; got["example.com/key"] != want {
				t.Errorf("caller's _meta entry: got = %v, want = %v", got["example.com/key"], want)
			}
			if diff := cmp.Diff(tc.meta, params.Meta); diff != "" {
				t.Errorf("caller's params after Poll (-want, +got):\n%s", diff)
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

// newClient returns an events Client for session.
func newClient(t *testing.T, session *mcp.ClientSession) *mcpevents.Client {
	t.Helper()
	client, err := mcpevents.NewClient(session)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return client
}

// pollOK answers every poll with an empty result.
func pollOK(*mcpevents.PollEventsParams) (*mcpevents.PollEventsResult, error) {
	return &mcpevents.PollEventsResult{}, nil
}

func TestPollRefusesEventTypeNotOffered(t *testing.T) {
	tests := []struct {
		name  string
		types []*mcpevents.EventType
	}{{
		name:  "not listed",
		types: []*mcpevents.EventType{eventType(t, "build.failed", `{"type":"object"}`)},
	}, {
		name: "listed with invalid header annotations",
		types: []*mcpevents.EventType{eventType(t, "package.published",
			`{"type":"object","properties":{"score":{"type":"number","x-mcp-header":"Score"}}}`)},
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			session, rec := serve(t, true, handlers{list: listOf(tc.types...), poll: pollOK})
			client := newClient(t, session)

			_, err := client.Poll(t.Context(), &mcpevents.PollEventsParams{Name: "package.published"})
			if !errors.Is(err, mcpevents.ErrUnknownEventType) {
				t.Fatalf("Poll: got = %v, want an error wrapping ErrUnknownEventType", err)
			}
			want := []seen{{method: mcpevents.MethodList}}
			if diff := cmp.Diff(want, rec.eventsRequests(), compareSeen); diff != "" {
				t.Errorf("events requests (-want, +got):\n%s", diff)
			}
		})
	}
}

func TestPollRefusesArgumentHeaderCannotCarry(t *testing.T) {
	session, rec := serve(t, true, handlers{
		list: listOf(eventType(t, "package.published", packageSchema)),
		poll: pollOK,
	})
	client := newClient(t, session)

	_, err := client.Poll(t.Context(), &mcpevents.PollEventsParams{
		Name:      "package.published",
		Arguments: map[string]any{"package": "curl", "limit": 2.5},
	})
	if err == nil || errors.Is(err, mcpevents.ErrUnknownEventType) {
		t.Fatalf("Poll: got = %v, want an error about the limit argument", err)
	}
	want := []seen{{method: mcpevents.MethodList}}
	if diff := cmp.Diff(want, rec.eventsRequests(), compareSeen); diff != "" {
		t.Errorf("events requests (-want, +got):\n%s", diff)
	}
}

func TestPollUsesListedEventTypes(t *testing.T) {
	session, rec := serve(t, true, handlers{
		list: listOf(eventType(t, "package.published", packageSchema)),
		poll: pollOK,
	})
	client := newClient(t, session)
	if _, err := client.List(t.Context()); err != nil {
		t.Fatalf("List: %v", err)
	}

	params := &mcpevents.PollEventsParams{
		Name:      "package.published",
		Arguments: map[string]any{"package": "curl", "limit": 10},
	}
	for range 2 {
		if _, err := client.Poll(t.Context(), params); err != nil {
			t.Fatalf("Poll: %v", err)
		}
	}

	// Both polls use the event types from List, without listing again.
	poll := seen{
		method:  mcpevents.MethodPoll,
		name:    "package.published",
		hasName: true,
		params:  map[string]string{"Mcp-Param-Package": "curl", "Mcp-Param-Limit": "10"},
	}
	want := []seen{{method: mcpevents.MethodList}, poll, poll}
	if diff := cmp.Diff(want, rec.eventsRequests(), compareSeen); diff != "" {
		t.Errorf("events requests (-want, +got):\n%s", diff)
	}
}

func TestPollRetriesOnHeaderMismatch(t *testing.T) {
	renamed := `{"type":"object","properties":{"package":{"type":"string","x-mcp-header":"Package-Name"}}}`
	pollWith := func(params map[string]string) seen {
		return seen{method: mcpevents.MethodPoll, name: "package.published", hasName: true, params: params}
	}
	tests := []struct {
		name string
		// schemas are the input schemas of package.published that the
		// server lists, one for each events/list request. The last one
		// repeats.
		schemas []string
		// mismatches is how many polls the server answers with a header
		// mismatch before it answers with a result.
		mismatches int32
		want       []seen
		// wantCode, when set, is the JSON-RPC error code Poll must return.
		wantCode int64
	}{{
		name:       "annotations changed",
		schemas:    []string{packageSchema, renamed},
		mismatches: 1,
		want: []seen{
			{method: mcpevents.MethodList},
			pollWith(map[string]string{"Mcp-Param-Package": "curl"}),
			{method: mcpevents.MethodList},
			pollWith(map[string]string{"Mcp-Param-Package-Name": "curl"}),
		},
	}, {
		name:       "annotations unchanged",
		schemas:    []string{packageSchema},
		mismatches: 2,
		want: []seen{
			{method: mcpevents.MethodList},
			pollWith(map[string]string{"Mcp-Param-Package": "curl"}),
			{method: mcpevents.MethodList},
		},
		wantCode: mcpevents.CodeHeaderMismatch,
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			types := make([]*mcpevents.EventType, 0, len(tc.schemas))
			for _, schema := range tc.schemas {
				types = append(types, eventType(t, "package.published", schema))
			}
			var lists, polls atomic.Int32
			session, rec := serve(t, true, handlers{
				list: func(*mcpevents.ListEventsParams) (*mcpevents.ListEventsResult, error) {
					i := min(int(lists.Add(1))-1, len(types)-1)
					return &mcpevents.ListEventsResult{Events: []*mcpevents.EventType{types[i]}}, nil
				},
				poll: func(*mcpevents.PollEventsParams) (*mcpevents.PollEventsResult, error) {
					if polls.Add(1) <= tc.mismatches {
						return nil, &jsonrpc.Error{Code: mcpevents.CodeHeaderMismatch, Message: "header mismatch"}
					}
					return &mcpevents.PollEventsResult{}, nil
				},
			})
			client := newClient(t, session)

			_, err := client.Poll(t.Context(), &mcpevents.PollEventsParams{
				Name:      "package.published",
				Arguments: map[string]any{"package": "curl"},
			})
			if tc.wantCode != 0 {
				if rpcErr, ok := errors.AsType[*jsonrpc.Error](err); !ok || rpcErr.Code != tc.wantCode {
					t.Fatalf("Poll error: got = %v, want JSON-RPC code %d", err, tc.wantCode)
				}
			} else if err != nil {
				t.Fatalf("Poll: %v", err)
			}
			if diff := cmp.Diff(tc.want, rec.eventsRequests(), compareSeen); diff != "" {
				t.Errorf("events requests (-want, +got):\n%s", diff)
			}
		})
	}
}

// countRequests returns how many events/list and events/poll requests rec
// recorded.
func countRequests(rec *recorder) (lists, polls int) {
	for _, s := range rec.eventsRequests() {
		if s.method == mcpevents.MethodList {
			lists++
		} else {
			polls++
		}
	}
	return lists, polls
}

func TestPollLimitsListing(t *testing.T) {
	published := listOf(eventType(t, "package.published", packageSchema))
	tests := []struct {
		name string
		h    handlers
		// event is the event type to poll.
		event string
		// wantPolls is how many events/poll requests three polls send.
		wantPolls int
	}{{
		name:  "event type that is not listed",
		h:     handlers{list: published, poll: pollOK},
		event: "package.publishd",
	}, {
		name: "list that fails",
		h: handlers{
			list: func(*mcpevents.ListEventsParams) (*mcpevents.ListEventsResult, error) {
				return nil, &jsonrpc.Error{Code: mcpevents.CodeResourceExhausted, Message: "quota"}
			},
			poll: pollOK,
		},
		event: "package.published",
	}, {
		name: "server that always answers a header mismatch",
		h: handlers{
			list: published,
			poll: func(*mcpevents.PollEventsParams) (*mcpevents.PollEventsResult, error) {
				return nil, &jsonrpc.Error{Code: mcpevents.CodeHeaderMismatch, Message: "header mismatch"}
			},
		},
		event:     "package.published",
		wantPolls: 3,
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			session, rec := serve(t, true, tc.h)
			client := newClient(t, session)
			now := time.Now()
			mcpevents.SetNow(client, func() time.Time { return now })
			poll := func() {
				t.Helper()
				if _, err := client.Poll(t.Context(), &mcpevents.PollEventsParams{Name: tc.event}); err == nil {
					t.Fatal("Poll: got = nil, want an error")
				}
			}

			poll()
			before, _ := countRequests(rec)
			// The second poll must not extend the pause.
			now = now.Add(mcpevents.ListPause - time.Second)
			poll()
			if got, _ := countRequests(rec); got != before {
				t.Errorf("events/list requests during the pause: got = %d, want = %d", got, before)
			}
			now = now.Add(time.Second)
			poll()
			lists, polls := countRequests(rec)
			if lists != before+1 {
				t.Errorf("events/list requests after the pause: got = %d, want = %d", lists, before+1)
			}
			if polls != tc.wantPolls {
				t.Errorf("events/poll requests: got = %d, want = %d", polls, tc.wantPolls)
			}
		})
	}
}

func TestListEndsPause(t *testing.T) {
	session, rec := serve(t, true, handlers{
		list: listOf(eventType(t, "package.published", packageSchema)),
		poll: pollOK,
	})
	client := newClient(t, session)
	now := time.Now()
	mcpevents.SetNow(client, func() time.Time { return now })
	poll := func(wantLists int) {
		t.Helper()
		if _, err := client.Poll(t.Context(), &mcpevents.PollEventsParams{Name: "package.publishd"}); !errors.Is(err, mcpevents.ErrUnknownEventType) {
			t.Errorf("Poll: got = %v, want ErrUnknownEventType", err)
		}
		if got, _ := countRequests(rec); got != wantLists {
			t.Errorf("events/list requests: got = %d, want = %d", got, wantLists)
		}
	}

	poll(1)
	poll(1)
	if _, err := client.List(t.Context()); err != nil {
		t.Fatalf("List: %v", err)
	}
	poll(3)
}

// TestEndedPollDoesNotPauseListing ends a poll's context while its list
// runs. That says nothing about the server, so the next poll lists again.
func TestEndedPollDoesNotPauseListing(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var lists atomic.Int32
	session, _ := serve(t, true, handlers{
		list: func(p *mcpevents.ListEventsParams) (*mcpevents.ListEventsResult, error) {
			if lists.Add(1) == 1 {
				close(started)
				<-release
			}
			return listOf(eventType(t, "package.published", packageSchema))(p)
		},
		poll: pollOK,
	})
	// Runs before the server's own cleanup, which waits for the handler.
	t.Cleanup(func() { close(release) })
	client := newClient(t, session)
	params := &mcpevents.PollEventsParams{Name: "package.published"}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ended := make(chan error, 1)
	go func() {
		_, err := client.Poll(ctx, params)
		ended <- err
	}()
	<-started
	cancel()
	if err := <-ended; !errors.Is(err, context.Canceled) {
		t.Errorf("Poll with an ended context: got = %v, want context.Canceled", err)
	}
	if _, err := client.Poll(t.Context(), params); err != nil {
		t.Errorf("next Poll: %v", err)
	}
}

func TestPollsShareOneList(t *testing.T) {
	const polls = 20
	started := make(chan struct{})
	release := make(chan struct{})
	session, rec := serve(t, true, handlers{
		// A second list would panic on the closed channel.
		list: func(p *mcpevents.ListEventsParams) (*mcpevents.ListEventsResult, error) {
			close(started)
			<-release
			return listOf(eventType(t, "package.published", packageSchema))(p)
		},
		poll: pollOK,
	})
	client := newClient(t, session)
	errs := make(chan error, polls)
	poll := func(ctx context.Context) error {
		_, err := client.Poll(ctx, &mcpevents.PollEventsParams{Name: "package.published"})
		return err
	}

	for range polls {
		go func() { errs <- poll(t.Context()) }()
	}
	<-started
	// A poll whose context ends does not wait for another poll's list.
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if err := poll(ended); !errors.Is(err, context.Canceled) {
		t.Errorf("Poll with an ended context: got = %v, want context.Canceled", err)
	}
	close(release)
	for range polls {
		if err := <-errs; err != nil {
			t.Errorf("Poll: %v", err)
		}
	}
	if lists, sent := countRequests(rec); lists != 1 || sent != polls {
		t.Errorf("requests: got = %d lists and %d polls, want = 1 and %d", lists, sent, polls)
	}
}

func TestPollHidesListErrorCode(t *testing.T) {
	session, _ := serve(t, true, handlers{
		list: func(*mcpevents.ListEventsParams) (*mcpevents.ListEventsResult, error) {
			return nil, &jsonrpc.Error{Code: mcpevents.CodeForbidden, Message: "no list"}
		},
		poll: pollOK,
	})

	_, err := newClient(t, session).Poll(t.Context(), &mcpevents.PollEventsParams{Name: "package.published"})
	if !errors.Is(err, mcpevents.ErrListFailed) {
		t.Errorf("Poll: got = %v, want an error wrapping ErrListFailed", err)
	}
	// A caller would take the code for the end of the subscription.
	if rpcErr, ok := errors.AsType[*jsonrpc.Error](err); ok {
		t.Errorf("Poll error carries the JSON-RPC error of events/list: %v", rpcErr)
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
		name: "event type with invalid header annotations",
		pages: func(string) *mcpevents.ListEventsResult {
			invalid := &mcpevents.EventType{
				Name:        "release.tagged",
				Delivery:    []mcpevents.DeliveryMode{mcpevents.DeliveryPoll},
				InputSchema: map[string]any{"type": "object", "x-mcp-header": "Root"},
			}
			return &mcpevents.ListEventsResult{Events: []*mcpevents.EventType{built, invalid, failed}}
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

// TestListCapsAllPages serves pages of 4 MiB, each well below the cap.
func TestListCapsAllPages(t *testing.T) {
	tests := []struct {
		name    string
		pages   int32
		wantErr bool
		// wantRequests is how many events/list requests the server gets.
		wantRequests int32
	}{
		{name: "pages below the cap", pages: 2, wantRequests: 2},
		{name: "pages past the cap", pages: 10, wantErr: true, wantRequests: 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			session, _ := serve(t, true, handlers{list: func(*mcpevents.ListEventsParams) (*mcpevents.ListEventsResult, error) {
				n := requests.Add(1)
				e := eventType(t, fmt.Sprintf("event.%d", n), packageSchema)
				e.Description = strings.Repeat("a", 4<<20)
				res := &mcpevents.ListEventsResult{Events: []*mcpevents.EventType{e}}
				if n%tc.pages != 0 {
					res.NextCursor = fmt.Sprint(n)
				}
				return res, nil
			}})
			client := newClient(t, session)

			// The second List shows that each has its own budget.
			for i := range int32(2) {
				_, err := client.List(t.Context())
				if (err != nil) != tc.wantErr {
					t.Fatalf("List: got = %v, want error %t", err, tc.wantErr)
				}
				if got, want := requests.Swap(0), tc.wantRequests; got != want {
					t.Errorf("List %d requests: got = %d, want = %d", i, got, want)
				}
			}
		})
	}
}

func TestPollTimesOut(t *testing.T) {
	stop := make(chan struct{})
	session, _ := serve(t, true, handlers{
		list: listOf(eventType(t, "package.published", packageSchema)),
		poll: func(*mcpevents.PollEventsParams) (*mcpevents.PollEventsResult, error) {
			<-stop
			return &mcpevents.PollEventsResult{}, nil
		},
	})
	// Runs before the server's own cleanup, which waits for the handler.
	t.Cleanup(func() { close(stop) })
	client, err := mcpevents.NewClient(session, mcpevents.WithRequestTimeout(500*time.Millisecond))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	// List with another Client: under the short timeout, a slow list would
	// fail the poll with ErrListFailed instead.
	lister := newClient(t, session)
	if _, err := lister.List(t.Context()); err != nil {
		t.Fatalf("List: %v", err)
	}
	mcpevents.CopyEventTypes(client, lister)

	if _, err := client.Poll(t.Context(), &mcpevents.PollEventsParams{Name: "package.published"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Poll: got = %v, want an error wrapping context.DeadlineExceeded", err)
	}
}

func TestPollRefusesLargeResponse(t *testing.T) {
	for _, jsonResponse := range []bool{true, false} {
		t.Run(fmt.Sprintf("json=%t", jsonResponse), func(t *testing.T) {
			var polls atomic.Int32
			session, _ := serveWith(t, true, handlers{
				list: listOf(eventType(t, "package.published", packageSchema)),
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
			if got := polls.Load(); got != 1 {
				t.Fatalf("polls that reached the server: got = %d, want = 1", got)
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
				list: listOf(eventType(t, "package.published", packageSchema)),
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
