/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package main

import (
	"context"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/agents/toolcall/mcpserver"
	mcptools "chainguard.dev/driftlessaf/examples/mcp-tools"
	"chainguard.dev/driftlessaf/reconcilers/mcpeventsreconciler"
	"chainguard.dev/driftlessaf/store/blob"
	"chainguard.dev/driftlessaf/workqueue"
	"chainguard.dev/driftlessaf/workqueue/inmem"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"
)

func newFollower(t *testing.T, endpoint, token string, store mcpeventsreconciler.Store) *mcpeventsreconciler.Reconciler {
	t.Helper()
	f, err := mcptools.NewFollower(endpoint, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token}), store,
		func(context.Context, []string) error { return nil })
	if err != nil {
		t.Fatalf("NewFollower: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// cancelOnPut ends a run after the follower saved its first position.
type cancelOnPut struct {
	*blob.Mem
	cancel context.CancelFunc
}

func (s cancelOnPut) Put(ctx context.Context, name string, data []byte, cond blob.Cond) (blob.Gen, error) {
	defer s.cancel()
	return s.Mem.Put(ctx, name, data, cond)
}

func TestRunStopsWithItsContext(t *testing.T) {
	token := rand.Text()
	verifier, err := mcptools.StaticTokenVerifier(token)
	if err != nil {
		t.Fatalf("StaticTokenVerifier: %v", err)
	}
	ts := httptest.NewServer(mcptools.NewHandler(verifier))
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := run(ctx, newFollower(t, ts.URL, token, cancelOnPut{blob.NewMem(), cancel})); err != nil {
		t.Errorf("run: got = %v, want nil", err)
	}
	if ctx.Err() == nil {
		t.Error("run returned before the follower saved its position")
	}
}

func TestRunFailsWhenTheSubscriptionEnds(t *testing.T) {
	// This server offers no events, which ends the subscription.
	server := mcpserver.FromTools("glossary", nil)
	ts := httptest.NewServer(mcpserver.NewHTTPHandler(func(*http.Request) *mcp.Server { return server }))
	t.Cleanup(ts.Close)

	err := run(t.Context(), newFollower(t, ts.URL, rand.Text(), blob.NewMem()))
	if err == nil || !strings.Contains(err.Error(), `subscription "missing-terms" ended`) {
		t.Errorf("run: got = %v, want an error about the subscription", err)
	}
}

func TestNextWake(t *testing.T) {
	// The queue gives times in whole seconds.
	now := time.Now().Truncate(time.Second)
	for _, tc := range []struct {
		name string
		// due holds the time from now at which each key is due.
		due  []time.Duration
		want time.Duration
	}{{
		name: "due later",
		due:  []time.Duration{40 * time.Second},
		want: 40 * time.Second,
	}, {
		name: "already due",
		due:  []time.Duration{-time.Minute},
		want: time.Second,
	}, {
		name: "the first of two keys",
		due:  []time.Duration{50 * time.Second, 20 * time.Second},
		want: 20 * time.Second,
	}, {
		name: "later than the longest requeue",
		due:  []time.Duration{2 * workqueue.MaximumRequeueFloor},
		want: workqueue.MaximumRequeueFloor,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			wq := inmem.NewWorkQueue(len(tc.due))
			keys := make([]string, 0, len(tc.due))
			for i, due := range tc.due {
				key := strconv.Itoa(i)
				if err := wq.Queue(t.Context(), key, workqueue.Options{NotBefore: now.Add(due)}); err != nil {
					t.Fatalf("Queue: %v", err)
				}
				keys = append(keys, key)
			}
			got, err := nextWake(t.Context(), wq, keys, now)
			if err != nil || got != tc.want {
				t.Errorf("nextWake: got = %v, %v, want = %v", got, err, tc.want)
			}
		})
	}
}
