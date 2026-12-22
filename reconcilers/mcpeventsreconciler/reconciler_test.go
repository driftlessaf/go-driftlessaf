/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpeventsreconciler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/agents/toolcall/mcpclient"
	"chainguard.dev/driftlessaf/agents/toolcall/mcpevents"
	"chainguard.dev/driftlessaf/agents/toolcall/mcpserver"
	"chainguard.dev/driftlessaf/store/blob"
	"chainguard.dev/driftlessaf/workqueue"
	"chainguard.dev/driftlessaf/workqueue/dispatcher"
	"chainguard.dev/driftlessaf/workqueue/inmem"
	"github.com/google/go-cmp/cmp"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
	grpccodes "google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const eventName = "package.published"

// upstream is an MCP server with one event type. Its cursor is the number of
// events before it. Set its fields only between reconciles.
type upstream struct {
	url string

	mu sync.Mutex
	// ids are the IDs of the events so far.
	ids []string
	// polls holds the cursor of each poll, with "now" for a nil one.
	polls []string
	// pageSize caps the events of a page, when positive.
	pageSize int
	// answer, when set, replaces the source's answer.
	answer func(mcpevents.PollRequest) (*mcpevents.Page, error)

	// connects counts the sessions opened by connect.
	connects atomic.Int32
	// down, when not zero, is the HTTP status that the server answers every
	// request with, or dropConnection.
	down atomic.Int32
}

// dropConnection makes an upstream close the connection without an answer.
const dropConnection = -1

func newUpstream(t *testing.T) *upstream {
	t.Helper()
	u := &upstream{}
	server := mcpserver.FromTools("catalog", nil, mcpserver.WithEvents(mcpevents.Source{
		Type: mcpevents.EventType{
			Name:          eventName,
			Description:   "A package version was published.",
			InputSchema:   map[string]any{"type": "object", "properties": map[string]any{"package": map[string]any{"type": "string"}}},
			PayloadSchema: map[string]any{"type": "object"},
		},
		Authorize: mcpevents.AllowAll,
		Poll:      u.poll,
	}))
	handler := mcpserver.NewHTTPHandler(func(*http.Request) *mcp.Server { return server })
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch code := int(u.down.Load()); code {
		case 0:
		case dropConnection:
			panic(http.ErrAbortHandler)
		default:
			http.Error(w, "down", code)
			return
		}
		handler.ServeHTTP(w, req)
	}))
	t.Cleanup(ts.Close)
	u.url = ts.URL
	return u
}

func (u *upstream) poll(_ context.Context, req mcpevents.PollRequest) (*mcpevents.Page, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	at := "now"
	if req.Cursor != nil {
		at = *req.Cursor
	}
	u.polls = append(u.polls, at)
	if u.answer != nil {
		return u.answer(req)
	}
	from := len(u.ids)
	if req.Cursor != nil {
		n, err := strconv.Atoi(*req.Cursor)
		if err != nil {
			return nil, err
		}
		from = n
	}
	to := len(u.ids)
	if u.pageSize > 0 {
		to = min(to, from+u.pageSize)
	}
	return &mcpevents.Page{
		Events:  eventsOf(u.ids[from:to]...),
		Cursor:  new(strconv.Itoa(to)),
		HasMore: to < len(u.ids),
	}, nil
}

func (u *upstream) connect(ctx context.Context) (*mcp.ClientSession, error) {
	u.connects.Add(1)
	return mcpclient.Connect(ctx, "catalog", mcpclient.ServerConfig{Type: "http", URL: u.url}, nil)
}

func eventsOf(ids ...string) []mcpevents.Event {
	events := make([]mcpevents.Event, 0, len(ids))
	for _, id := range ids {
		events = append(events, mcpevents.Event{ID: id, Time: time.Now(), Data: map[string]any{}})
	}
	return events
}

// call is what a handler was called with.
type call struct {
	IDs    []string
	Resync bool
}

// recorder is a Handler that records its calls and returns err.
type recorder struct {
	calls []call
	err   error
}

func (h *recorder) handle(_ context.Context, _ Subscription, batch Batch) error {
	c := call{Resync: batch.Resync}
	for _, e := range batch.Events {
		c.IDs = append(c.IDs, e.EventID)
	}
	h.calls = append(h.calls, c)
	return h.err
}

func newReconciler(t *testing.T, u *upstream, store Store, handle Handler, args map[string]any) *Reconciler {
	t.Helper()
	r, err := New(u.connect, store, handle, []Subscription{{Key: "sub", Event: eventName, Arguments: args}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return r
}

// follow runs one reconcile and fails the test unless it asks for a requeue.
func follow(t *testing.T, r *Reconciler) time.Duration {
	t.Helper()
	err := r.Reconcile(t.Context(), "sub")
	delay, floor, ok := workqueue.GetRequeueOptions(err)
	if !ok || !floor {
		t.Fatalf("Reconcile: got = %v, want a RequeueNotBefore", err)
	}
	return delay
}

func diff(t *testing.T, what string, want, got any) {
	t.Helper()
	if d := cmp.Diff(want, got); d != "" {
		t.Errorf("%s (-want, +got):\n%s", what, d)
	}
}

func TestFollow(t *testing.T) {
	u, h := newUpstream(t), &recorder{}
	u.ids = []string{"before"}
	store := blob.NewMem()
	r := newReconciler(t, u, store, h.handle, nil)

	// The first poll starts from now. The handler reads the state itself.
	follow(t, r)
	// Nothing happened.
	follow(t, r)
	u.ids = append(u.ids, "a", "b")
	follow(t, r)
	// Another process goes on from the saved cursor.
	r = newReconciler(t, u, store, h.handle, nil)
	u.ids = append(u.ids, "c")
	follow(t, r)

	diff(t, "handler calls", []call{{Resync: true}, {IDs: []string{"a", "b"}}, {IDs: []string{"c"}}}, h.calls)
	diff(t, "polled cursors", []string{"now", "1", "1", "3"}, u.polls)
}

func TestSubscriptionReachesTheServer(t *testing.T) {
	u := newUpstream(t)
	var got mcpevents.PollRequest
	u.answer = func(req mcpevents.PollRequest) (*mcpevents.Page, error) {
		got = req
		return &mcpevents.Page{Cursor: new("0")}, nil
	}
	const maxAge = time.Hour
	args := map[string]any{"package": "curl"}
	r, err := New(u.connect, blob.NewMem(), (&recorder{}).handle, []Subscription{{
		Key: "sub", Event: eventName, Arguments: args, MaxAge: maxAge, MaxEvents: 7,
	}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })

	// MaxAge applies once there is a cursor. The server turns it into a time.
	follow(t, r)
	earliest := time.Now().Add(-maxAge)
	follow(t, r)
	latest := time.Now().Add(-maxAge)

	diff(t, "arguments", args, got.Arguments)
	if got.Limit != 7 {
		t.Errorf("limit: got = %d, want = 7", got.Limit)
	}
	if got.NotBefore.Before(earliest) || got.NotBefore.After(latest) {
		t.Errorf("not before: got = %v, want between %v and %v", got.NotBefore, earliest, latest)
	}
}

func TestUnknownKeyCompletes(t *testing.T) {
	u, h := newUpstream(t), &recorder{}
	r := newReconciler(t, u, blob.NewMem(), h.handle, nil)
	resp, err := r.Process(t.Context(), &workqueue.ProcessRequest{Key: "removed"})
	if err != nil || resp.GetRequeueAfterSeconds() != 0 {
		t.Errorf("Process: got = %v, %v, want an empty response", resp, err)
	}
	if len(u.polls) != 0 || len(h.calls) != 0 {
		t.Errorf("got = %d polls and %d calls, want none", len(u.polls), len(h.calls))
	}
}

// A handler that fails sees the events again, because the cursor is saved
// after it.
func TestFailedHandlerGetsEventsAgain(t *testing.T) {
	u, h := newUpstream(t), &recorder{}
	r := newReconciler(t, u, blob.NewMem(), h.handle, nil)

	h.err = errors.New("no")
	if err := r.Reconcile(t.Context(), "sub"); !errors.Is(err, h.err) {
		t.Fatalf("Reconcile: got = %v, want = %v", err, h.err)
	}
	h.err = nil
	follow(t, r)
	u.ids = append(u.ids, "a")
	h.err = errors.New("no")
	if err := r.Reconcile(t.Context(), "sub"); !errors.Is(err, h.err) {
		t.Fatalf("Reconcile: got = %v, want = %v", err, h.err)
	}
	h.err = nil
	follow(t, r)
	follow(t, r)

	a := []string{"a"}
	diff(t, "handler calls", []call{{Resync: true}, {Resync: true}, {IDs: a}, {IDs: a}}, h.calls)
}

// An attempt that lost its lease must not move the cursor of the one that
// replaced it.
func TestStaleAttemptDoesNotSave(t *testing.T) {
	u, store := newUpstream(t), blob.NewMem()
	other := newReconciler(t, u, store, (&recorder{}).handle, nil)
	follow(t, other)
	u.ids = append(u.ids, "a")

	stale := newReconciler(t, u, store, func(context.Context, Subscription, Batch) error {
		// The other attempt reads the same event, and one more.
		u.mu.Lock()
		u.ids = append(u.ids, "b")
		u.mu.Unlock()
		follow(t, other)
		return nil
	}, nil)
	if err := stale.Reconcile(t.Context(), "sub"); !errors.Is(err, blob.ErrPreconditionFailed) {
		t.Fatalf("Reconcile: got = %v, want = %v", err, blob.ErrPreconditionFailed)
	}
	follow(t, other)
	if got := u.polls[len(u.polls)-1]; got != "2" {
		t.Errorf("cursor after the stale attempt: got = %s, want = 2", got)
	}
}

func TestResync(t *testing.T) {
	tests := []struct {
		name string
		// change is what happens after the first reconcile.
		change func(t *testing.T, u *upstream, store *blob.Mem)
		args   map[string]any
		want   []call
		// wantPolls are the cursors of the second reconcile.
		wantPolls []string
	}{{
		name:      "nothing changed",
		change:    func(*testing.T, *upstream, *blob.Mem) {},
		wantPolls: []string{"0"},
	}, {
		name: "the server skipped events",
		change: func(_ *testing.T, u *upstream, _ *blob.Mem) {
			u.answer = func(mcpevents.PollRequest) (*mcpevents.Page, error) {
				return &mcpevents.Page{Events: eventsOf("z"), Cursor: new("9"), Truncated: true}, nil
			}
		},
		want:      []call{{IDs: []string{"z"}, Resync: true}},
		wantPolls: []string{"0"},
	}, {
		name:      "the arguments changed",
		change:    func(*testing.T, *upstream, *blob.Mem) {},
		args:      map[string]any{"package": "curl"},
		want:      []call{{Resync: true}},
		wantPolls: []string{"now"},
	}, {
		name: "the saved state is not readable",
		change: func(t *testing.T, _ *upstream, store *blob.Mem) {
			if _, err := store.Put(t.Context(), objectName("sub"), []byte("{"), blob.Cond{}); err != nil {
				t.Fatalf("Put: %v", err)
			}
		},
		want:      []call{{Resync: true}},
		wantPolls: []string{"now"},
	}, {
		name: "the schema changed",
		change: func(_ *testing.T, u *upstream, _ *blob.Mem) {
			u.answer = func(req mcpevents.PollRequest) (*mcpevents.Page, error) {
				if req.Cursor != nil {
					return nil, schemaError()
				}
				return &mcpevents.Page{Cursor: new("9")}, nil
			}
		},
		want:      []call{{Resync: true}},
		wantPolls: []string{"0", "now"},
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u, h, store := newUpstream(t), &recorder{}, blob.NewMem()
			follow(t, newReconciler(t, u, store, h.handle, nil))
			h.calls, u.polls = nil, nil

			tc.change(t, u, store)
			r := newReconciler(t, u, store, h.handle, tc.args)
			follow(t, r)
			diff(t, "handler calls", tc.want, h.calls)
			diff(t, "polled cursors", tc.wantPolls, u.polls)

			// It is reported once.
			h.calls, u.answer = nil, func(mcpevents.PollRequest) (*mcpevents.Page, error) {
				return &mcpevents.Page{Cursor: new("9")}, nil
			}
			follow(t, r)
			diff(t, "handler calls after", []call(nil), h.calls)
		})
	}
}

func schemaError() error {
	return &jsonrpc.Error{Code: mcpevents.CodeUnsupported, Message: "changed", Data: json.RawMessage(`{"feature":"inputSchema","reason":"schema_changed"}`)}
}

func TestDuplicates(t *testing.T) {
	u, h := newUpstream(t), &recorder{}
	r := newReconciler(t, u, blob.NewMem(), h.handle, nil)
	follow(t, r)
	h.calls = nil
	for i, ids := range [][]string{{"a", "a", "b"}, {"b"}, {"b", "c"}} {
		u.answer = func(mcpevents.PollRequest) (*mcpevents.Page, error) {
			return &mcpevents.Page{Events: eventsOf(ids...), Cursor: new(strconv.Itoa(i))}, nil
		}
		follow(t, r)
	}
	diff(t, "handler calls", []call{{IDs: []string{"a", "b"}}, {IDs: []string{"c"}}}, h.calls)
}

func TestUnseen(t *testing.T) {
	occurrences := func(ids ...string) []*mcpevents.Occurrence {
		out := make([]*mcpevents.Occurrence, 0, len(ids))
		for _, id := range ids {
			out = append(out, &mcpevents.Occurrence{EventID: id})
		}
		return out
	}
	// Events without an ID are never duplicates.
	fresh, seen := unseen(occurrences("", ""), nil)
	if len(fresh) != 2 || len(seen) != 0 {
		t.Errorf("events without ID: got = %d fresh and %d seen, want = 2 and 0", len(fresh), len(seen))
	}

	// The oldest IDs are forgotten first, and a long ID takes no more room.
	ids := make([]string, 0, maxSeen+1)
	for i := range maxSeen + 1 {
		ids = append(ids, fmt.Sprint(i, strings.Repeat("x", 1000)))
	}
	_, seen = unseen(occurrences(ids...), nil)
	if len(seen) != maxSeen || len(seen[0]) != 32 {
		t.Fatalf("seen: got = %d hashes of %d characters, want = %d of 32", len(seen), len(seen[0]), maxSeen)
	}
	fresh, _ = unseen(occurrences(ids[0], ids[1], ids[maxSeen]), seen)
	if len(fresh) != 1 || fresh[0].EventID != ids[0] {
		t.Errorf("fresh: got = %d events, want only the forgotten one", len(fresh))
	}
}

func TestHasMore(t *testing.T) {
	const events = maxPages + 5
	tests := []struct {
		name string
		// perHandler is how long the handler takes for one batch.
		perHandler time.Duration
		// wantPages are the pages of events that each reconcile reads.
		wantPages []int
	}{{
		name:      "page limit",
		wantPages: []int{maxPages, events - maxPages},
	}, {
		name:       "time limit",
		perHandler: maxDrain / 2,
		wantPages:  []int{2, 2},
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u, h, clock := newUpstream(t), &recorder{}, time.Now()
			r := newReconciler(t, u, blob.NewMem(), func(ctx context.Context, sub Subscription, b Batch) error {
				clock = clock.Add(tc.perHandler)
				return h.handle(ctx, sub, b)
			}, nil)
			r.now = func() time.Time { return clock }
			follow(t, r)
			u.pageSize = 1
			for i := range events {
				u.ids = append(u.ids, fmt.Sprint(i))
			}
			for _, want := range tc.wantPages {
				h.calls = nil
				// The floor applies even when the server has more.
				if wait := follow(t, r); wait < defaultPollFloor {
					t.Errorf("wait: got = %v, want at least %v", wait, defaultPollFloor)
				}
				if got := len(h.calls); got != want {
					t.Errorf("pages: got = %d, want = %d", got, want)
				}
			}
		})
	}
}

func TestWait(t *testing.T) {
	tests := []struct {
		name     string
		res      mcpevents.PollEventsResult
		floor    time.Duration
		min, max time.Duration
	}{{
		name:  "the server asks for less than the floor",
		res:   mcpevents.PollEventsResult{NextPollMs: 1},
		floor: 30 * time.Second,
		min:   30 * time.Second,
		max:   33 * time.Second,
	}, {
		name:  "the server asks for more than the floor",
		res:   mcpevents.PollEventsResult{NextPollMs: 60_000},
		floor: time.Second,
		min:   time.Minute,
		max:   66 * time.Second,
	}, {
		name:  "the server asks for too much",
		res:   mcpevents.PollEventsResult{NextPollMs: math.MaxInt64},
		floor: time.Second,
		min:   workqueue.MaximumRequeueFloor,
		max:   workqueue.MaximumRequeueFloor,
	}, {
		name:  "negative",
		res:   mcpevents.PollEventsResult{NextPollMs: -1},
		floor: time.Second,
		min:   time.Second,
		max:   1100 * time.Millisecond,
	}, {
		name:  "more events ready",
		res:   mcpevents.PollEventsResult{HasMore: true, NextPollMs: 60_000},
		floor: 30 * time.Second,
		min:   30 * time.Second,
		max:   33 * time.Second,
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := &Reconciler{pollFloor: tc.floor}
			for range 100 {
				if got := r.wait(&tc.res); got < tc.min || got > tc.max {
					t.Fatalf("wait: got = %v, want between %v and %v", got, tc.min, tc.max)
				}
			}
		})
	}
}

func TestNoReplay(t *testing.T) {
	u, h := newUpstream(t), &recorder{}
	u.answer = func(mcpevents.PollRequest) (*mcpevents.Page, error) {
		return &mcpevents.Page{Truncated: true}, nil
	}
	r := newReconciler(t, u, blob.NewMem(), h.handle, nil)
	follow(t, r)
	follow(t, r)
	follow(t, r)
	diff(t, "handler calls", []call{{Resync: true}}, h.calls)
	diff(t, "polled cursors", []string{"now", "now", "now"}, u.polls)
}

func TestPollErrors(t *testing.T) {
	rpc := func(code int64) error { return &jsonrpc.Error{Code: code, Message: "refused"} }
	tests := []struct {
		name string
		err  error
		// wantEnded reports that the key goes to the dead-letter queue at once.
		wantEnded bool
		wantPolls int
	}{
		{name: "forbidden", err: rpc(mcpevents.CodeForbidden), wantEnded: true, wantPolls: 1},
		{name: "not found", err: rpc(mcpevents.CodeNotFound), wantEnded: true, wantPolls: 1},
		{name: "unsupported", err: rpc(mcpevents.CodeUnsupported), wantEnded: true, wantPolls: 1},
		{name: "invalid arguments", err: rpc(jsonrpc.CodeInvalidParams), wantEnded: true, wantPolls: 1},
		{name: "schema changed twice", err: schemaError(), wantEnded: true, wantPolls: 2},
		{name: "resource exhausted", err: rpc(mcpevents.CodeResourceExhausted), wantPolls: 1},
		{name: "internal", err: errors.New("db"), wantPolls: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u, h := newUpstream(t), &recorder{}
			r := newReconciler(t, u, blob.NewMem(), h.handle, nil)
			follow(t, r)
			h.calls, u.polls = nil, nil
			u.answer = func(mcpevents.PollRequest) (*mcpevents.Page, error) { return nil, tc.err }

			resp, err := r.Process(t.Context(), &workqueue.ProcessRequest{Key: "sub"})
			if err == nil {
				t.Fatalf("Process: got = %v, want an error", resp)
			}
			if got := workqueue.GetDeadLetterDetails(err) != nil; got != tc.wantEnded {
				t.Errorf("dead letter: got = %t, want = %t (%v)", got, tc.wantEnded, err)
			}
			if len(u.polls) != tc.wantPolls || len(h.calls) != 0 {
				t.Errorf("got = %d polls and %d calls, want = %d and 0", len(u.polls), len(h.calls), tc.wantPolls)
			}

			// The cursor did not move, and the server's answer is no reason
			// to open another session.
			u.answer, u.polls = nil, nil
			follow(t, r)
			diff(t, "polled cursors", []string{"0"}, u.polls)
			if got := u.connects.Load(); got != 1 {
				t.Errorf("connects: got = %d, want = 1", got)
			}
		})
	}
}

func TestEventTypeNotOffered(t *testing.T) {
	u := newUpstream(t)
	r, err := New(u.connect, blob.NewMem(), (&recorder{}).handle, []Subscription{{Key: "sub", Event: "package.withdrawn"}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	if err := r.Reconcile(t.Context(), "sub"); workqueue.GetDeadLetterDetails(err) == nil {
		t.Errorf("Reconcile: got = %v, want a dead letter", err)
	}
}

func TestServerWithoutEvents(t *testing.T) {
	server := mcpserver.FromTools("catalog", nil)
	ts := httptest.NewServer(mcpserver.NewHTTPHandler(func(*http.Request) *mcp.Server { return server }))
	t.Cleanup(ts.Close)
	u := &upstream{url: ts.URL}
	r := newReconciler(t, u, blob.NewMem(), (&recorder{}).handle, nil)
	if err := r.Reconcile(t.Context(), "sub"); workqueue.GetDeadLetterDetails(err) == nil {
		t.Errorf("Reconcile: got = %v, want a dead letter", err)
	}
}

func TestCursorTooLong(t *testing.T) {
	u, h := newUpstream(t), &recorder{}
	u.answer = func(mcpevents.PollRequest) (*mcpevents.Page, error) {
		return &mcpevents.Page{Cursor: new(strings.Repeat("c", maxCursorBytes+1))}, nil
	}
	r := newReconciler(t, u, blob.NewMem(), h.handle, nil)
	if err := r.Reconcile(t.Context(), "sub"); err == nil || workqueue.GetNonRetriableDetails(err) != nil {
		t.Errorf("Reconcile: got = %v, want an error to retry", err)
	}
	if len(h.calls) != 0 {
		t.Errorf("handler calls: got = %d, want = 0", len(h.calls))
	}
}

func TestServerUnreachable(t *testing.T) {
	tests := []struct {
		name string
		// fail makes the server or the session fail.
		fail func(t *testing.T, u *upstream, r *Reconciler)
		// wantConnects is how many sessions were opened after the recovery.
		wantConnects int32
	}{{
		name:         "HTTP 503",
		fail:         func(_ *testing.T, u *upstream, _ *Reconciler) { u.down.Store(http.StatusServiceUnavailable) },
		wantConnects: 1,
	}, {
		name:         "dropped connection",
		fail:         func(_ *testing.T, u *upstream, _ *Reconciler) { u.down.Store(dropConnection) },
		wantConnects: 1,
	}, {
		name: "closed session",
		fail: func(t *testing.T, _ *upstream, r *Reconciler) {
			if err := r.sessions.current.conn.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
		},
		wantConnects: 2,
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u, h := newUpstream(t), &recorder{}
			r := newReconciler(t, u, blob.NewMem(), h.handle, nil)
			follow(t, r)
			tc.fail(t, u, r)
			err := r.Reconcile(t.Context(), "sub")
			if err == nil || workqueue.GetNonRetriableDetails(err) != nil {
				t.Fatalf("Reconcile: got = %v, want an error to retry", err)
			}
			if _, ok := workqueue.GetRequeueDelay(err); ok {
				t.Fatalf("Reconcile: got = %v, want an error that counts as an attempt", err)
			}

			u.down.Store(0)
			u.ids = append(u.ids, "a")
			follow(t, r)
			diff(t, "handler calls", []call{{Resync: true}, {IDs: []string{"a"}}}, h.calls)
			if got := u.connects.Load(); got != tc.wantConnects {
				t.Errorf("connects: got = %d, want = %d", got, tc.wantConnects)
			}
		})
	}
}

// Reconciles that run together share a session, and one that finds it broken
// does not close it under the others.
func TestConcurrentReconciles(t *testing.T) {
	u := newUpstream(t)
	subs := make([]Subscription, 0, 20)
	for i := range 20 {
		subs = append(subs, Subscription{Key: fmt.Sprint(i), Event: eventName})
	}
	r, err := New(u.connect, blob.NewMem(), func(context.Context, Subscription, Batch) error { return nil }, subs)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	var wg sync.WaitGroup
	for _, key := range r.Keys() {
		wg.Go(func() {
			if _, ok := workqueue.GetRequeueDelay(r.Reconcile(t.Context(), key)); !ok {
				t.Errorf("Reconcile %s did not ask for a requeue", key)
			}
		})
	}
	wg.Wait()
	if got := u.connects.Load(); got != 1 {
		t.Errorf("connects: got = %d, want = 1", got)
	}

	first, err := r.sessions.acquire(t.Context())
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	second, err := r.sessions.acquire(t.Context())
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if err := r.sessions.release(first, true); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, err := second.client.List(t.Context()); err != nil {
		t.Errorf("List on a session that another reconcile gave up: %v", err)
	}
	if err := r.sessions.release(second, false); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, err := second.client.List(t.Context()); err == nil {
		t.Error("List on a session that nobody uses: got no error, want it closed")
	}
}

func TestHandlerErrors(t *testing.T) {
	tests := []struct {
		name string
		err  error
		// wantDelay, when not zero, is the delay of the requeue.
		wantDelay time.Duration
		wantFloor bool
		wantEnded bool
	}{
		{name: "other", err: errors.New("no")},
		{name: "requeue", err: workqueue.RequeueAfter(time.Minute), wantDelay: time.Minute},
		{name: "requeue not before", err: workqueue.RequeueNotBefore(time.Minute), wantDelay: time.Minute, wantFloor: true},
		{name: "requeue at once", err: workqueue.RequeueAfter(0), wantDelay: time.Second},
		{name: "wrapped requeue", err: fmt.Errorf("busy: %w", workqueue.RequeueAfter(time.Minute)), wantDelay: time.Minute},
		{name: "non-retriable", err: workqueue.NonRetriableError(errors.New("no"), "why"), wantEnded: true},
		{name: "dead letter", err: workqueue.DeadLetterError(errors.New("no"), "why"), wantEnded: true},
		{name: "queue keys", err: workqueue.QueueKeys(workqueue.QueueKey{Key: "other"}), wantEnded: true},
		// The code of a tool the handler called is not about the subscription.
		{name: "tool error", err: &jsonrpc.Error{Code: mcpevents.CodeForbidden, Message: "no"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u, h := newUpstream(t), &recorder{err: tc.err}
			r := newReconciler(t, u, blob.NewMem(), h.handle, nil)
			resp, err := r.Process(t.Context(), &workqueue.ProcessRequest{Key: "sub"})
			if tc.wantDelay != 0 {
				if err != nil || resp.GetRequeueAfterSeconds() != workqueue.RequeueSeconds(tc.wantDelay) || resp.GetRequeueFloor() != tc.wantFloor {
					t.Errorf("Process: got = %v, %v, want a requeue after %v", resp, err, tc.wantDelay)
				}
			} else if err == nil {
				t.Errorf("Process: got = %v, which completes the key", resp)
			}
			if got := workqueue.GetDeadLetterDetails(err) != nil; got != tc.wantEnded {
				t.Errorf("dead letter: got = %t, want = %t (%v)", got, tc.wantEnded, err)
			}

			// Nothing was saved.
			h.err, h.calls = nil, nil
			follow(t, r)
			diff(t, "handler calls after", []call{{Resync: true}}, h.calls)
		})
	}
}

// The workqueue keeps a followed subscription queued, and does not retry one
// that ended. Enqueuing its key starts it again.
func TestWorkqueue(t *testing.T) {
	ctx := t.Context()
	u, h := newUpstream(t), &recorder{}
	r := newReconciler(t, u, blob.NewMem(), h.handle, nil)
	wq := inmem.NewWorkQueue(1)
	// dispatch enqueues the key, runs it if it is due, and returns when it is
	// due next, or the zero time if it is no longer queued.
	dispatch := func() time.Time {
		t.Helper()
		if err := wq.Queue(ctx, "sub", workqueue.Options{}); err != nil {
			t.Fatalf("Queue: %v", err)
		}
		if err := dispatcher.Handle(ctx, wq, 1, 1, dispatcher.ProcessCallback(r.Process)); err != nil {
			t.Fatalf("Handle: %v", err)
		}
		key, err := wq.Get(ctx, "sub")
		if status.Code(err) == grpccodes.NotFound {
			return time.Time{}
		}
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		return time.Unix(key.GetNotBeforeTime(), 0)
	}

	u.answer = func(mcpevents.PollRequest) (*mcpevents.Page, error) {
		return nil, &jsonrpc.Error{Code: mcpevents.CodeForbidden, Message: "no"}
	}
	if due := dispatch(); !due.IsZero() {
		t.Errorf("due after the server ended the subscription: got = %v, want it not queued", due)
	}
	u.answer = nil
	start := time.Now()
	due := dispatch()
	if wait := due.Sub(start); wait < defaultPollFloor-time.Second {
		t.Errorf("wait after a poll: got = %v, want about %v", wait, defaultPollFloor)
	}
	diff(t, "handler calls", []call{{Resync: true}}, h.calls)

	// Enqueuing the key again does not shorten the wait.
	polls := len(u.polls)
	if got := dispatch(); !got.Equal(due) {
		t.Errorf("due after another enqueue: got = %v, want = %v", got, due)
	}
	if got := len(u.polls) - polls; got != 0 {
		t.Errorf("polls during the wait: got = %d, want = 0", got)
	}
}

func TestSpan(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr)))
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	u, h := newUpstream(t), &recorder{}
	r := newReconciler(t, u, blob.NewMem(), h.handle, map[string]any{"package": "secret-package"})
	follow(t, r)
	u.answer = func(mcpevents.PollRequest) (*mcpevents.Page, error) {
		return &mcpevents.Page{Events: eventsOf("a", "a", "b"), Cursor: new("1")}, nil
	}
	follow(t, r)
	u.answer = func(mcpevents.PollRequest) (*mcpevents.Page, error) {
		return nil, &jsonrpc.Error{Code: mcpevents.CodeForbidden, Message: "not secret-package"}
	}
	if err := r.Reconcile(t.Context(), "sub"); err == nil {
		t.Fatal("Reconcile: got no error")
	}
	h.err = workqueue.RequeueAfter(time.Minute)
	u.answer = func(mcpevents.PollRequest) (*mcpevents.Page, error) {
		return &mcpevents.Page{Events: eventsOf("c"), Cursor: new("2")}, nil
	}
	if err := r.Reconcile(t.Context(), "sub"); err == nil {
		t.Fatal("Reconcile: got no requeue")
	}

	attributes := func(polls, returned, duplicates int, resync bool) map[string]string {
		return map[string]string{
			"driftlessaf.mcp.event.name":        eventName,
			"driftlessaf.mcp.events.polls":      fmt.Sprint(polls),
			"driftlessaf.mcp.events.returned":   fmt.Sprint(returned),
			"driftlessaf.mcp.events.duplicates": fmt.Sprint(duplicates),
			"driftlessaf.mcp.events.resync":     fmt.Sprint(resync),
		}
	}
	failed := attributes(0, 0, 0, false)
	failed["error.type"] = fmt.Sprint(mcpevents.CodeForbidden)
	want := []map[string]string{attributes(1, 0, 0, true), attributes(1, 3, 1, false), failed, attributes(1, 1, 0, false)}

	var got []map[string]string
	var follows []oteltrace.SpanID
	for _, s := range sr.Ended() {
		if s.Name() != "follow "+eventName {
			continue
		}
		attrs := make(map[string]string, len(s.Attributes()))
		for _, a := range s.Attributes() {
			attrs[string(a.Key)] = a.Value.String()
		}
		if got, want := s.Status().Code == codes.Error, attrs["error.type"] != ""; got != want {
			t.Errorf("error status: got = %t, want = %t", got, want)
		}
		if strings.Contains(s.Status().Description, "secret-package") {
			t.Errorf("status quotes an argument: %q", s.Status().Description)
		}
		got = append(got, attrs)
		follows = append(follows, s.SpanContext().SpanID())
	}
	diff(t, "spans", want, got)
	for _, s := range sr.Ended() {
		if s.SpanKind() == oteltrace.SpanKindServer && !slices.Contains(follows, s.Parent().SpanID()) {
			t.Errorf("server span %q does not join a reconcile's span", s.Name())
		}
	}
}

func TestNew(t *testing.T) {
	u, h := &upstream{}, &recorder{}
	sub := Subscription{Key: "sub", Event: eventName}
	many := make([]Subscription, 0, defaultMaxSubscriptions+1)
	for i := range defaultMaxSubscriptions + 1 {
		many = append(many, Subscription{Key: fmt.Sprint(i), Event: eventName})
	}
	tests := []struct {
		name    string
		subs    []Subscription
		opts    []Option
		wantErr string
	}{
		{name: "valid", subs: []Subscription{sub}},
		{name: "at the limit", subs: many[1:]},
		{name: "raised limit", subs: many, opts: []Option{WithMaxSubscriptions(len(many))}},
		{name: "no key", subs: []Subscription{{Event: eventName}}, wantErr: "no key"},
		{name: "no event", subs: []Subscription{{Key: "sub"}}, wantErr: "no event"},
		{name: "same key", subs: []Subscription{sub, sub}, wantErr: "two subscriptions"},
		{name: "negative age", subs: []Subscription{{Key: "sub", Event: eventName, MaxAge: -1}}, wantErr: "negative"},
		{name: "arguments that are not JSON", subs: []Subscription{{Key: "sub", Event: eventName, Arguments: map[string]any{"f": func() {}}}}, wantErr: "arguments"},
		{name: "too many", subs: many, wantErr: "more than the limit"},
		{name: "floor too low", subs: []Subscription{sub}, opts: []Option{WithPollFloor(0)}, wantErr: "poll floor"},
		{name: "floor too high", subs: []Subscription{sub}, opts: []Option{WithPollFloor(2 * time.Hour)}, wantErr: "poll floor"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(u.connect, blob.NewMem(), h.handle, tc.subs, tc.opts...)
			if tc.wantErr == "" && err != nil {
				t.Errorf("New: %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("New: got = %v, want an error with %q", err, tc.wantErr)
			}
		})
	}
	if _, err := New(nil, blob.NewMem(), h.handle, nil); err == nil {
		t.Error("New without connect: got no error")
	}
}
