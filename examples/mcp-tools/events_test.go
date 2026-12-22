/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcptools

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/toolcall/mcpclient"
	"chainguard.dev/driftlessaf/agents/toolcall/mcpevents"
	"github.com/google/go-cmp/cmp"
	"golang.org/x/oauth2"
)

// terms returns the term in each event of res.
func terms(t *testing.T, res *mcpevents.PollEventsResult) []string {
	t.Helper()
	got := make([]string, 0, len(res.Events))
	for _, e := range res.Events {
		var payload termMissing
		if err := json.Unmarshal(e.Data, &payload); err != nil {
			t.Fatalf("payload of event %s: %v", e.EventID, err)
		}
		got = append(got, payload.Term)
	}
	return got
}

// TestClientPollsForMissingTerms looks terms up as the agent does, and polls
// for the ones the glossary lacks.
func TestClientPollsForMissingTerms(t *testing.T) {
	token := rand.Text()
	endpoint := newServer(t, token).URL + "/mcp"
	define := agentTools(t, endpoint, token)["glossary__define"]

	session, err := mcpclient.Connect(t.Context(), serverName,
		mcpclient.ServerConfig{Type: "http", URL: endpoint},
		mcpclient.FromTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token})))
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	client, err := mcpevents.NewClient(session)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	params := &mcpevents.PollEventsParams{Name: termMissingEvent}
	poll := func() []string {
		t.Helper()
		res, err := client.Poll(t.Context(), params)
		if err != nil {
			t.Fatalf("Poll: %v", err)
		}
		if res.Truncated {
			t.Error("Truncated: got = true, want = false")
		}
		params.Cursor = res.Cursor
		return terms(t, res)
	}

	callTool(t, define, map[string]any{"term": "before the first poll"})
	if got := poll(); len(got) != 0 {
		t.Errorf("first poll: got = %q, want no events", got)
	}
	for _, term := range []string{"Workqueue", "reconciler", " Sandbox "} {
		callTool(t, define, map[string]any{"term": term})
	}
	if diff := cmp.Diff([]string{"workqueue", "sandbox"}, poll()); diff != "" {
		t.Errorf("second poll (-want, +got):\n%s", diff)
	}
	if got := poll(); len(got) != 0 {
		t.Errorf("third poll: got = %q, want no events", got)
	}
}

func TestMissingTermsPoll(t *testing.T) {
	// The log saw events 0 to 104 and keeps 5 to 104.
	const added = maxMissing + 5
	missing := newMissingTerms()
	for i := range added {
		missing.add(fmt.Sprintf("term-%d", i))
	}
	tests := []struct {
		name   string
		cursor *string
		// wantFirst is the number of the first event, when there are events.
		wantFirst, wantEvents int
		wantCursor            string
		wantTruncated         bool
		wantHasMore           bool
	}{
		{name: "no cursor", wantCursor: missing.cursor(added)},
		{name: "end of the log", cursor: new(missing.cursor(added)), wantCursor: missing.cursor(added)},
		{name: "last events", cursor: new(missing.cursor(added - 3)), wantFirst: added - 3, wantEvents: 3, wantCursor: missing.cursor(added)},
		{name: "full page", cursor: new(missing.cursor(50)), wantFirst: 50, wantEvents: 10, wantCursor: missing.cursor(60), wantHasMore: true},
		{name: "oldest event kept", cursor: new(missing.cursor(5)), wantFirst: 5, wantEvents: 10, wantCursor: missing.cursor(15), wantHasMore: true},
		{name: "events that are gone", cursor: new(missing.cursor(4)), wantFirst: 5, wantEvents: 10, wantCursor: missing.cursor(15), wantTruncated: true, wantHasMore: true},
		{name: "past the end", cursor: new(missing.cursor(added + 1)), wantFirst: 5, wantEvents: 10, wantCursor: missing.cursor(15), wantTruncated: true, wantHasMore: true},
		{name: "negative", cursor: new(missing.cursor(-1)), wantFirst: 5, wantEvents: 10, wantCursor: missing.cursor(15), wantTruncated: true, wantHasMore: true},
		{name: "earlier process", cursor: new(newMissingTerms().cursor(added)), wantFirst: 5, wantEvents: 10, wantCursor: missing.cursor(15), wantTruncated: true, wantHasMore: true},
		{name: "not a cursor", cursor: new("x"), wantFirst: 5, wantEvents: 10, wantCursor: missing.cursor(15), wantTruncated: true, wantHasMore: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			page, err := missing.poll(t.Context(), mcpevents.PollRequest{Cursor: tt.cursor, Limit: 10})
			if err != nil {
				t.Fatalf("poll: %v", err)
			}
			if got := len(page.Events); got != tt.wantEvents {
				t.Fatalf("events: got = %d, want = %d", got, tt.wantEvents)
			}
			for i, e := range page.Events {
				if want := (termMissing{Term: fmt.Sprintf("term-%d", tt.wantFirst+i)}); e.Data != want {
					t.Errorf("event %d: got = %v, want = %v", i, e.Data, want)
				}
			}
			if page.Cursor == nil || *page.Cursor != tt.wantCursor {
				t.Errorf("cursor: got = %v, want = %q", page.Cursor, tt.wantCursor)
			}
			if page.Truncated != tt.wantTruncated {
				t.Errorf("truncated: got = %t, want = %t", page.Truncated, tt.wantTruncated)
			}
			if page.HasMore != tt.wantHasMore {
				t.Errorf("has more: got = %t, want = %t", page.HasMore, tt.wantHasMore)
			}
		})
	}
}

func TestMissingTermsSkipsLongTerms(t *testing.T) {
	missing := newMissingTerms()
	missing.add("")
	missing.add(strings.Repeat("a", maxTermBytes+1))
	missing.add(strings.Repeat("a", maxTermBytes))
	if got := len(missing.events); got != 1 {
		t.Errorf("events kept: got = %d, want = 1", got)
	}
}
