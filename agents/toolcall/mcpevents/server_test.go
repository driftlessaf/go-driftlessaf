/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpevents_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/agents/toolcall/mcpclient"
	"chainguard.dev/driftlessaf/agents/toolcall/mcpevents"
	"chainguard.dev/driftlessaf/agents/toolcall/mcpserver"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// eventTime is when the events in these tests occurred.
var eventTime = time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC)

// publishedSource returns a source for package.published, with packageSchema
// and a default for its limit, that answers with poll.
func publishedSource(poll func(context.Context, mcpevents.PollRequest) (*mcpevents.Page, error)) mcpevents.Source {
	return mcpevents.Source{
		Type: mcpevents.EventType{
			Name:          "package.published",
			Description:   "A package version was published.",
			InputSchema:   json.RawMessage(`{"type":"object","properties":{"package":{"type":"string","x-mcp-header":"Package"},"limit":{"type":"integer","x-mcp-header":"Limit"},"arch":{"type":"string","default":"x86_64"}}}`),
			PayloadSchema: map[string]any{"type": "object"},
		},
		Authorize: mcpevents.AllowAll,
		Poll:      poll,
	}
}

// answer returns a Poll that always gives page.
func answer(page *mcpevents.Page) func(context.Context, mcpevents.PollRequest) (*mcpevents.Page, error) {
	return func(context.Context, mcpevents.PollRequest) (*mcpevents.Page, error) { return page, nil }
}

// serveSources serves sources over HTTP and returns the server's URL.
func serveSources(t *testing.T, sources ...mcpevents.Source) string {
	t.Helper()
	server := mcpserver.FromTools("catalog", nil, mcpserver.WithEvents(sources...))
	ts := httptest.NewServer(mcpserver.NewHTTPHandler(func(*http.Request) *mcp.Server { return server }))
	t.Cleanup(ts.Close)
	return ts.URL
}

// connectSources serves sources and returns a Client for them.
func connectSources(t *testing.T, sources ...mcpevents.Source) *mcpevents.Client {
	t.Helper()
	session, err := mcpclient.Connect(t.Context(), "catalog", mcpclient.ServerConfig{Type: "http", URL: serveSources(t, sources...)}, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return newClient(t, session)
}

func TestServerList(t *testing.T) {
	first := publishedSource(answer(&mcpevents.Page{}))
	second := publishedSource(answer(&mcpevents.Page{}))
	second.Type.Name = "package.withdrawn"

	got, err := connectSources(t, first, second).List(t.Context())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	names := make([]string, 0, len(got))
	for _, e := range got {
		names = append(names, e.Name)
		if diff := cmp.Diff([]mcpevents.DeliveryMode{mcpevents.DeliveryPoll}, e.Delivery); diff != "" {
			t.Errorf("%s delivery (-want, +got):\n%s", e.Name, diff)
		}
	}
	if diff := cmp.Diff([]string{"package.published", "package.withdrawn"}, names); diff != "" {
		t.Errorf("event types (-want, +got):\n%s", diff)
	}
}

func TestServerPollRequest(t *testing.T) {
	cursor := "42"
	tests := []struct {
		name   string
		params *mcpevents.PollEventsParams
		want   mcpevents.PollRequest
		// wantAge, when set, is how long ago NotBefore must be.
		wantAge time.Duration
	}{{
		name:   "defaults",
		params: &mcpevents.PollEventsParams{},
		want:   mcpevents.PollRequest{Arguments: map[string]any{"arch": "x86_64"}, Limit: 32},
	}, {
		name: "arguments and cursor",
		params: &mcpevents.PollEventsParams{
			Arguments: map[string]any{"package": "café", "limit": 5, "arch": "aarch64"},
			Cursor:    &cursor,
			MaxEvents: 10,
			MaxAgeMs:  60000,
		},
		want: mcpevents.PollRequest{
			Arguments: map[string]any{"package": "café", "limit": 5.0, "arch": "aarch64"},
			Cursor:    &cursor,
			Limit:     10,
		},
		wantAge: time.Minute,
	}, {
		name:   "more events than the server allows",
		params: &mcpevents.PollEventsParams{MaxEvents: 1000},
		want:   mcpevents.PollRequest{Arguments: map[string]any{"arch": "x86_64"}, Limit: 32},
	}, {
		name:   "age without a cursor",
		params: &mcpevents.PollEventsParams{MaxAgeMs: 60000},
		want:   mcpevents.PollRequest{Arguments: map[string]any{"arch": "x86_64"}, Limit: 32},
	}, {
		name:    "age that overflows",
		params:  &mcpevents.PollEventsParams{Cursor: &cursor, MaxAgeMs: math.MaxInt64},
		want:    mcpevents.PollRequest{Arguments: map[string]any{"arch": "x86_64"}, Cursor: &cursor, Limit: 32},
		wantAge: math.MaxInt64 / time.Millisecond * time.Millisecond,
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got mcpevents.PollRequest
			client := connectSources(t, publishedSource(func(_ context.Context, req mcpevents.PollRequest) (*mcpevents.Page, error) {
				got = req
				return &mcpevents.Page{Cursor: &cursor}, nil
			}))
			tc.params.Name = "package.published"

			before := time.Now()
			if _, err := client.Poll(t.Context(), tc.params); err != nil {
				t.Fatalf("Poll: %v", err)
			}
			after := time.Now()

			if diff := cmp.Diff(tc.want, got, cmpopts.IgnoreFields(mcpevents.PollRequest{}, "NotBefore")); diff != "" {
				t.Errorf("request (-want, +got):\n%s", diff)
			}
			if tc.wantAge == 0 {
				if !got.NotBefore.IsZero() {
					t.Errorf("NotBefore: got = %s, want none", got.NotBefore)
				}
				return
			}
			if got.NotBefore.Before(before.Add(-tc.wantAge)) || got.NotBefore.After(after.Add(-tc.wantAge)) {
				t.Errorf("NotBefore: got = %s, want %s before now", got.NotBefore, tc.wantAge)
			}
		})
	}
}

func TestServerPollResult(t *testing.T) {
	from, next := "42", "43"
	event := func(id string, data any) mcpevents.Event {
		return mcpevents.Event{ID: id, Time: eventTime, Data: data}
	}
	occurrence := func(id, data string) *mcpevents.Occurrence {
		return &mcpevents.Occurrence{EventID: id, Name: "package.published", Timestamp: "2026-03-04T05:06:07Z", Data: json.RawMessage(data)}
	}
	tests := []struct {
		name      string
		cursor    *string
		maxEvents int
		maxAgeMs  int64
		page      *mcpevents.Page
		want      *mcpevents.PollEventsResult
	}{{
		name:   "events",
		cursor: &from,
		page:   &mcpevents.Page{Events: []mcpevents.Event{event("a", map[string]any{"version": "1.0"})}, Cursor: &next, HasMore: true, NextPoll: time.Minute},
		want:   &mcpevents.PollEventsResult{Events: []*mcpevents.Occurrence{occurrence("a", `{"version":"1.0"}`)}, Cursor: &next, HasMore: true, NextPollMs: 60000},
	}, {
		name:   "no events and the default wait",
		cursor: &from,
		page:   &mcpevents.Page{Cursor: &next},
		want:   &mcpevents.PollEventsResult{Cursor: &next, NextPollMs: 30000},
	}, {
		name:   "wait below the floor",
		cursor: &from,
		page:   &mcpevents.Page{Cursor: &next, NextPoll: time.Millisecond},
		want:   &mcpevents.PollEventsResult{Cursor: &next, NextPollMs: 1000},
	}, {
		name:   "wait rounded up",
		cursor: &from,
		page:   &mcpevents.Page{Cursor: &next, NextPoll: 2*time.Second + 1},
		want:   &mcpevents.PollEventsResult{Cursor: &next, NextPollMs: 2001},
	}, {
		name: "first poll with events",
		page: &mcpevents.Page{Events: []mcpevents.Event{event("a", 1)}, Cursor: &next},
		want: &mcpevents.PollEventsResult{Cursor: &next, NextPollMs: 30000},
	}, {
		name: "event type without replay",
		page: &mcpevents.Page{Events: []mcpevents.Event{event("a", 1)}},
		want: &mcpevents.PollEventsResult{Events: []*mcpevents.Occurrence{occurrence("a", `1`)}, NextPollMs: 30000},
	}, {
		name:      "more events than the limit",
		cursor:    &from,
		maxEvents: 1,
		page:      &mcpevents.Page{Events: []mcpevents.Event{event("a", 1), event("b", 2)}, Cursor: &next},
		want:      &mcpevents.PollEventsResult{Events: []*mcpevents.Occurrence{occurrence("a", `1`)}, Cursor: &next, Truncated: true, NextPollMs: 30000},
	}, {
		name:     "event older than the client wants",
		cursor:   &from,
		maxAgeMs: 1,
		page:     &mcpevents.Page{Events: []mcpevents.Event{event("a", 1)}, Cursor: &next},
		want:     &mcpevents.PollEventsResult{Cursor: &next, Truncated: true, NextPollMs: 30000},
	}, {
		name:   "events that cannot be sent",
		cursor: &from,
		page: &mcpevents.Page{Events: []mcpevents.Event{
			event("too large", strings.Repeat("a", 256<<10)),
			event("not JSON", make(chan int)),
			event("", 1),
			event(strings.Repeat("i", 1<<10+1), 1),
			{ID: "no time", Data: 1},
			event("good", 2),
		}, Cursor: &next},
		want: &mcpevents.PollEventsResult{Events: []*mcpevents.Occurrence{occurrence("good", `2`)}, Cursor: &next, Truncated: true, NextPollMs: 30000},
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := connectSources(t, publishedSource(answer(tc.page)))
			got, err := client.Poll(t.Context(), &mcpevents.PollEventsParams{
				Name:      "package.published",
				Cursor:    tc.cursor,
				MaxEvents: tc.maxEvents,
				MaxAgeMs:  tc.maxAgeMs,
			})
			if err != nil {
				t.Fatalf("Poll: %v", err)
			}
			tc.want.ResultType = "complete"
			if tc.want.Events == nil {
				tc.want.Events = []*mcpevents.Occurrence{}
			}
			if diff := cmp.Diff(tc.want, got, ignoreMeta, cmpopts.IgnoreUnexported(mcp.ResultBase{})); diff != "" {
				t.Errorf("result (-want, +got):\n%s", diff)
			}
		})
	}
}

// TestServerFullResultFitsClient checks that the server's limits stay below
// the client's cap, also when JSON escaping makes each field larger.
func TestServerFullResultFitsClient(t *testing.T) {
	// Each '<' takes 6 bytes in JSON, and the quotes take 2.
	from, next := "42", strings.Repeat("<", 16<<10)
	data := strings.Repeat("<", (256<<10-2)/6)
	events := make([]mcpevents.Event, 0, 32)
	for i := range 32 {
		events = append(events, mcpevents.Event{ID: fmt.Sprintf("%s%02d", strings.Repeat("<", 1<<10-2), i), Time: eventTime, Data: data})
	}
	client := connectSources(t, publishedSource(answer(&mcpevents.Page{Events: events, Cursor: &next})))

	got, err := client.Poll(t.Context(), &mcpevents.PollEventsParams{Name: "package.published", Cursor: &from})
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if len(got.Events) != 32 || got.Truncated {
		t.Errorf("result: got = %d events, truncated %t, want = 32 and false", len(got.Events), got.Truncated)
	}
}

func TestServerPollErrors(t *testing.T) {
	secret := errors.New("dial db.internal:5432")
	exhausted := &jsonrpc.Error{Code: mcpevents.CodeResourceExhausted, Message: "slow down", Data: json.RawMessage(`{"limit":"polls"}`)}
	tests := []struct {
		name      string
		args      map[string]any
		authorize error
		page      *mcpevents.Page
		poll      error
		want      *jsonrpc.Error
		wantPolls int32
	}{{
		name:      "caller refused",
		authorize: fmt.Errorf("%w: not on the team %w", mcpevents.ErrForbidden, secret),
		want:      &jsonrpc.Error{Code: mcpevents.CodeForbidden, Message: "Forbidden"},
	}, {
		name:      "authorization that fails",
		authorize: secret,
		want:      &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "internal error"},
	}, {
		name:      "source that fails",
		poll:      secret,
		want:      &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "internal error"},
		wantPolls: 1,
	}, {
		name:      "source with a cursor that is too long",
		page:      &mcpevents.Page{Cursor: new(strings.Repeat("c", 16<<10+1))},
		want:      &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "internal error"},
		wantPolls: 1,
	}, {
		name:      "source with its own error",
		poll:      fmt.Errorf("%w: %w", secret, exhausted),
		want:      exhausted,
		wantPolls: 1,
	}, {
		name:      "source without a page",
		want:      &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "internal error"},
		wantPolls: 1,
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var polls atomic.Int32
			src := publishedSource(func(context.Context, mcpevents.PollRequest) (*mcpevents.Page, error) {
				polls.Add(1)
				return tc.page, tc.poll
			})
			src.Authorize = func(context.Context, map[string]any) error { return tc.authorize }

			_, err := connectSources(t, src).Poll(t.Context(), &mcpevents.PollEventsParams{Name: "package.published", Arguments: tc.args})
			got, ok := errors.AsType[*jsonrpc.Error](err)
			if !ok {
				t.Fatalf("Poll: got = %v, want a JSON-RPC error", err)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("error (-want, +got):\n%s", diff)
			}
			if strings.Contains(err.Error(), secret.Error()) {
				t.Errorf("the error shows the client the server's own: %v", err)
			}
			if got := polls.Load(); got != tc.wantPolls {
				t.Errorf("calls of Poll: got = %d, want = %d", got, tc.wantPolls)
			}
		})
	}
}

// TestServerHTTP sends raw requests, because Client always sends the right
// headers.
// TestServerSourceDeadline checks that a source gets a deadline that leaves
// the client time to read the answer.
func TestServerSourceDeadline(t *testing.T) {
	deadlines := make(chan time.Time, 2)
	record := func(ctx context.Context) {
		deadline, _ := ctx.Deadline()
		deadlines <- deadline
	}
	source := publishedSource(func(ctx context.Context, _ mcpevents.PollRequest) (*mcpevents.Page, error) {
		record(ctx)
		return &mcpevents.Page{}, nil
	})
	source.Authorize = func(ctx context.Context, _ map[string]any) error {
		record(ctx)
		return nil
	}
	client := connectSources(t, source)
	start := time.Now()
	if _, err := client.Poll(t.Context(), &mcpevents.PollEventsParams{Name: "package.published"}); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	authorize, poll := <-deadlines, <-deadlines
	if authorize.IsZero() || !authorize.Equal(poll) {
		t.Errorf("deadlines: got = %v for Authorize and %v for Poll, want the same one", authorize, poll)
	}
	if latest := time.Now().Add(20 * time.Second); authorize.Before(start.Add(20*time.Second)) || authorize.After(latest) {
		t.Errorf("deadline: got = %v after the start, want = 20s", authorize.Sub(start))
	}
}

// TestServerWithoutHTTP polls over a transport that has no headers to check.
func TestServerWithoutHTTP(t *testing.T) {
	source := publishedSource(func(_ context.Context, req mcpevents.PollRequest) (*mcpevents.Page, error) {
		if got := req.Arguments["package"]; got != "curl" {
			t.Errorf("package: got = %v, want = curl", got)
		}
		return &mcpevents.Page{Cursor: new("1")}, nil
	})
	server := mcpserver.FromTools("catalog", nil, mcpserver.WithEvents(source))
	serverT, clientT := mcp.NewInMemoryTransports()
	ss, err := server.Connect(t.Context(), serverT, nil)
	if err != nil {
		t.Fatalf("server.Connect: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	c := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "0"}, nil)
	if err := mcpevents.AddMethods(c); err != nil {
		t.Fatalf("AddMethods: %v", err)
	}
	cs, err := c.Connect(t.Context(), clientT, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	got, err := newClient(t, cs).Poll(t.Context(), &mcpevents.PollEventsParams{Name: "package.published", Arguments: map[string]any{"package": "curl"}})
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if got.Cursor == nil || *got.Cursor != "1" {
		t.Errorf("cursor: got = %v, want = 1", got.Cursor)
	}
}

func TestServerHTTP(t *testing.T) {
	const rightName = "package.published"
	tests := []struct {
		name    string
		method  string
		version string
		params  string
		headers http.Header
		// wantStatus is the HTTP status, and wantCode the JSON-RPC error code,
		// or 0 for a result.
		wantStatus int
		wantCode   int64
	}{{
		name:       "right headers",
		params:     `"name":"package.published","arguments":{"package":"curl","limit":5}`,
		headers:    http.Header{"Mcp-Name": {rightName}, "Mcp-Param-Package": {"curl"}, "Mcp-Param-Limit": {"5"}},
		wantStatus: http.StatusOK,
	}, {
		name:       "Base64 value and number spelled in another way",
		params:     `"name":"package.published","arguments":{"package":"café","limit":5}`,
		headers:    http.Header{"Mcp-Name": {rightName}, "Mcp-Param-Package": {"=?base64?Y2Fmw6k=?="}, "Mcp-Param-Limit": {"5.0"}},
		wantStatus: http.StatusOK,
	}, {
		name:       "no name header",
		params:     `"name":"package.published"`,
		wantStatus: http.StatusBadRequest,
		wantCode:   mcpevents.CodeHeaderMismatch,
	}, {
		name:       "other name",
		params:     `"name":"package.published"`,
		headers:    http.Header{"Mcp-Name": {"package.withdrawn"}},
		wantStatus: http.StatusBadRequest,
		wantCode:   mcpevents.CodeHeaderMismatch,
	}, {
		name:       "repeated name",
		params:     `"name":"package.published"`,
		headers:    http.Header{"Mcp-Name": {rightName, rightName}},
		wantStatus: http.StatusBadRequest,
		wantCode:   mcpevents.CodeHeaderMismatch,
	}, {
		name:       "name with invalid Base64",
		params:     `"name":"package.published"`,
		headers:    http.Header{"Mcp-Name": {"=?base64?!?="}},
		wantStatus: http.StatusBadRequest,
		wantCode:   mcpevents.CodeHeaderMismatch,
	}, {
		name:       "no argument header",
		params:     `"name":"package.published","arguments":{"package":"curl"}`,
		headers:    http.Header{"Mcp-Name": {rightName}},
		wantStatus: http.StatusBadRequest,
		wantCode:   mcpevents.CodeHeaderMismatch,
	}, {
		name:       "other argument",
		params:     `"name":"package.published","arguments":{"package":"curl"}`,
		headers:    http.Header{"Mcp-Name": {rightName}, "Mcp-Param-Package": {"wget"}},
		wantStatus: http.StatusBadRequest,
		wantCode:   mcpevents.CodeHeaderMismatch,
	}, {
		name:       "string that equals the header only as a number",
		params:     `"name":"package.published","arguments":{"package":"5"}`,
		headers:    http.Header{"Mcp-Name": {rightName}, "Mcp-Param-Package": {"5.0"}},
		wantStatus: http.StatusBadRequest,
		wantCode:   mcpevents.CodeHeaderMismatch,
	}, {
		name:       "header without its argument",
		params:     `"name":"package.published","arguments":{"package":null}`,
		headers:    http.Header{"Mcp-Name": {rightName}, "Mcp-Param-Package": {"curl"}},
		wantStatus: http.StatusBadRequest,
		wantCode:   mcpevents.CodeHeaderMismatch,
	}, {
		name:       "unknown event",
		params:     `"name":"package.publishd"`,
		headers:    http.Header{"Mcp-Name": {"package.publishd"}},
		wantStatus: http.StatusOK,
		wantCode:   mcpevents.CodeNotFound,
	}, {
		name:       "argument of the wrong type",
		params:     `"name":"package.published","arguments":{"arch":5}`,
		headers:    http.Header{"Mcp-Name": {rightName}},
		wantStatus: http.StatusBadRequest,
		wantCode:   jsonrpc.CodeInvalidParams,
	}, {
		name:       "argument that no header can carry",
		params:     `"name":"package.published","arguments":{"limit":1.5}`,
		headers:    http.Header{"Mcp-Name": {rightName}, "Mcp-Param-Limit": {"1.5"}},
		wantStatus: http.StatusBadRequest,
		wantCode:   jsonrpc.CodeInvalidParams,
	}, {
		name:       "unknown list cursor",
		method:     mcpevents.MethodList,
		params:     `"cursor":"2"`,
		wantStatus: http.StatusBadRequest,
		wantCode:   jsonrpc.CodeInvalidParams,
	}, {
		name:       "poll on an older revision",
		version:    "2025-11-25",
		params:     `"name":"package.published"`,
		headers:    http.Header{"Mcp-Name": {rightName}},
		wantStatus: http.StatusOK,
		wantCode:   jsonrpc.CodeMethodNotFound,
	}, {
		name:       "list on an older revision",
		method:     mcpevents.MethodList,
		version:    "2025-11-25",
		params:     `"cursor":""`,
		wantStatus: http.StatusOK,
		wantCode:   jsonrpc.CodeMethodNotFound,
	}}
	url := serveSources(t, publishedSource(answer(&mcpevents.Page{})))
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			method, version, meta := tc.method, tc.version, ""
			if method == "" {
				method = mcpevents.MethodPoll
			}
			if version == "" {
				version = "2026-07-28"
				meta = `,"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"test","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}`
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url,
				strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":7,"method":%q,"params":{%s%s}}`, method, tc.params, meta)))
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			maps.Copy(req.Header, tc.headers)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Mcp-Protocol-Version", version)
			req.Header.Set("Mcp-Method", method)

			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("reading the response: %v", err)
			}
			if resp.StatusCode != tc.wantStatus {
				t.Errorf("status: got = %d, want = %d", resp.StatusCode, tc.wantStatus)
			}
			// A client reads the body of an HTTP error as one JSON message.
			if ct := resp.Header.Get("Content-Type"); tc.wantStatus != http.StatusOK && ct != "application/json" {
				t.Errorf("Content-Type: got = %q, want = application/json", ct)
			}
			_, data, sse := strings.Cut(string(body), "data: ")
			if !sse {
				data = string(body)
			}
			var got struct {
				ID    int `json:"id"`
				Error struct {
					Code int64 `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal([]byte(data), &got); err != nil {
				t.Fatalf("body %q: %v", body, err)
			}
			if got.ID != 7 || got.Error.Code != tc.wantCode {
				t.Errorf("response: got = ID %d and code %d, want = 7 and %d", got.ID, got.Error.Code, tc.wantCode)
			}
		})
	}
}

// TestServerAnnotationChange changes the server's annotations under a client
// that has listed the event types.
func TestServerAnnotationChange(t *testing.T) {
	before := publishedSource(answer(&mcpevents.Page{}))
	before.Type.InputSchema = json.RawMessage(`{"type":"object","properties":{"package":{"type":"string"}}}`)
	servers := []*mcp.Server{
		mcpserver.FromTools("catalog", nil, mcpserver.WithEvents(before)),
		mcpserver.FromTools("catalog", nil, mcpserver.WithEvents(publishedSource(answer(&mcpevents.Page{})))),
	}
	var current atomic.Int32
	rec := &recorder{next: mcpserver.NewHTTPHandler(func(*http.Request) *mcp.Server { return servers[current.Load()] })}
	ts := httptest.NewServer(rec)
	t.Cleanup(ts.Close)
	session, err := mcpclient.Connect(t.Context(), "catalog", mcpclient.ServerConfig{Type: "http", URL: ts.URL}, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	client := newClient(t, session)
	params := &mcpevents.PollEventsParams{Name: "package.published", Arguments: map[string]any{"package": "curl"}}

	if _, err := client.Poll(t.Context(), params); err != nil {
		t.Fatalf("Poll before the change: %v", err)
	}
	current.Store(1)
	if _, err := client.Poll(t.Context(), params); err != nil {
		t.Fatalf("Poll after the change: %v", err)
	}

	list := seen{method: mcpevents.MethodList}
	bare := seen{method: mcpevents.MethodPoll, name: "package.published", hasName: true}
	marked := bare
	marked.params = map[string]string{"Mcp-Param-Package": "curl"}
	if diff := cmp.Diff([]seen{list, bare, bare, list, marked}, rec.eventsRequests(), compareSeen); diff != "" {
		t.Errorf("events requests (-want, +got):\n%s", diff)
	}
}

func TestAddSourcesRefusesInvalidSource(t *testing.T) {
	tests := []struct {
		name   string
		change func(*mcpevents.Source)
	}{
		{name: "no name", change: func(s *mcpevents.Source) { s.Type.Name = "" }},
		{name: "no description", change: func(s *mcpevents.Source) { s.Type.Description = "" }},
		{name: "no input schema", change: func(s *mcpevents.Source) { s.Type.InputSchema = nil }},
		{name: "no payload schema", change: func(s *mcpevents.Source) { s.Type.PayloadSchema = nil }},
		{name: "no Authorize", change: func(s *mcpevents.Source) { s.Authorize = nil }},
		{name: "no Poll", change: func(s *mcpevents.Source) { s.Poll = nil }},
		{name: "push delivery", change: func(s *mcpevents.Source) {
			s.Type.Delivery = []mcpevents.DeliveryMode{mcpevents.DeliveryPoll, mcpevents.DeliveryPush}
		}},
		{name: "input schema that is not an object", change: func(s *mcpevents.Source) {
			s.Type.InputSchema = json.RawMessage(`{"type":"string"}`)
		}},
		{name: "input schema that does not resolve", change: func(s *mcpevents.Source) {
			s.Type.InputSchema = json.RawMessage(`{"type":"object","properties":{"a":{"$ref":"#/$defs/missing"}}}`)
		}},
		{name: "default that does not match its schema", change: func(s *mcpevents.Source) {
			s.Type.InputSchema = json.RawMessage(`{"type":"object","properties":{"a":{"type":"string","default":5}}}`)
		}},
		{name: "invalid annotation", change: func(s *mcpevents.Source) {
			s.Type.InputSchema = json.RawMessage(`{"type":"object","properties":{"a":{"type":"number","x-mcp-header":"A"}}}`)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			src := publishedSource(answer(&mcpevents.Page{}))
			tc.change(&src)
			if err := mcpevents.AddSources(mcp.NewServer(&mcp.Implementation{Name: "catalog"}, nil), src); err == nil {
				t.Error("AddSources: got = nil, want an error")
			}
		})
	}
	t.Run("same name twice", func(t *testing.T) {
		src := publishedSource(answer(&mcpevents.Page{}))
		if err := mcpevents.AddSources(mcp.NewServer(&mcp.Implementation{Name: "catalog"}, nil), src, src); err == nil {
			t.Error("AddSources: got = nil, want an error")
		}
	})
}
