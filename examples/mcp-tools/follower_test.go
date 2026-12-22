/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcptools

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/agents/toolcall/mcpevents"
	"chainguard.dev/driftlessaf/agents/toolcall/mcpserver"
	"chainguard.dev/driftlessaf/reconcilers/mcpeventsreconciler"
	"chainguard.dev/driftlessaf/store/blob"
	"chainguard.dev/driftlessaf/workqueue"
	"github.com/google/go-cmp/cmp"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"
)

// reports records what a follower reports. err, when set, is what report
// returns.
type reports struct {
	got [][]string
	err error
}

func (r *reports) report(_ context.Context, terms []string) error {
	r.got = append(r.got, terms)
	return r.err
}

// newFollower returns a follower of the server at endpoint.
func newFollower(t *testing.T, endpoint, token string, store mcpeventsreconciler.Store, r *reports) *mcpeventsreconciler.Reconciler {
	t.Helper()
	f, err := NewFollower(endpoint, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token}), store, r.report)
	if err != nil {
		t.Fatalf("NewFollower: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// follow runs one reconcile, which must ask to be requeued.
func follow(t *testing.T, f *mcpeventsreconciler.Reconciler) {
	t.Helper()
	err := f.Reconcile(t.Context(), missingTermsKey)
	if _, _, ok := workqueue.GetRequeueOptions(err); !ok {
		t.Fatalf("Reconcile: got = %v, want a requeue", err)
	}
}

func TestFollowerReportsMissingTerms(t *testing.T) {
	token := rand.Text()
	endpoint := newServer(t, token).URL + "/mcp"
	define := agentTools(t, endpoint, token)["glossary__define"]
	store, got := blob.NewMem(), &reports{}
	f := newFollower(t, endpoint, token, store, got)
	if diff := cmp.Diff([]string{missingTermsKey}, f.Keys()); diff != "" {
		t.Fatalf("keys (-want, +got):\n%s", diff)
	}

	callTool(t, define, map[string]any{"term": "before the first poll"})
	follow(t, f)
	for _, term := range []string{"Workqueue", "reconciler", " Sandbox "} {
		callTool(t, define, map[string]any{"term": term})
	}
	follow(t, f)
	follow(t, f)

	// A report that fails gets its terms again, from a follower that
	// starts with the same store.
	callTool(t, define, map[string]any{"term": "dispatcher"})
	got.err = errors.New("no")
	if err := f.Reconcile(t.Context(), missingTermsKey); !errors.Is(err, got.err) {
		t.Errorf("Reconcile with a failing report: got = %v, want = %v", err, got.err)
	}
	got.err = nil
	follow(t, newFollower(t, endpoint, token, store, got))

	want := [][]string{{"workqueue", "sandbox"}, {"dispatcher"}, {"dispatcher"}}
	if diff := cmp.Diff(want, got.got); diff != "" {
		t.Errorf("reports (-want, +got):\n%s", diff)
	}
}

// TestFollowerSkipsInvalidTerms follows a server whose events do not hold what
// the glossary's do.
func TestFollowerSkipsInvalidTerms(t *testing.T) {
	source := newMissingTerms().source()
	source.Poll = func(_ context.Context, req mcpevents.PollRequest) (*mcpevents.Page, error) {
		page := &mcpevents.Page{Cursor: new("1")}
		if req.Cursor != nil {
			page.Events = []mcpevents.Event{
				{ID: "1", Time: time.Now(), Data: map[string]any{"term": 7}},
				{ID: "2", Time: time.Now(), Data: map[string]any{}},
				{ID: "3", Time: time.Now(), Data: termMissing{Term: strings.Repeat("a", maxTermBytes+1)}},
				{ID: "4", Time: time.Now(), Data: termMissing{Term: "workqueue"}},
			}
		}
		return page, nil
	}
	server := mcpserver.FromTools(serverName, nil, mcpserver.WithEvents(source))
	ts := httptest.NewServer(mcpserver.NewHTTPHandler(func(*http.Request) *mcp.Server { return server }))
	t.Cleanup(ts.Close)

	got := &reports{}
	f := newFollower(t, ts.URL, rand.Text(), blob.NewMem(), got)
	follow(t, f)
	follow(t, f)
	if diff := cmp.Diff([][]string{{"workqueue"}}, got.got); diff != "" {
		t.Errorf("reports (-want, +got):\n%s", diff)
	}
}

func TestNewFollowerErrors(t *testing.T) {
	ts := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: rand.Text()})
	if _, err := NewFollower("http://glossary.example.com/mcp", ts, blob.NewMem(), (&reports{}).report); err == nil {
		t.Error("NewFollower with a plain http URL: got no error")
	}
	if _, err := NewFollower("https://glossary.example.com/mcp", ts, blob.NewMem(), nil); err == nil {
		t.Error("NewFollower without report: got no error")
	}
}
