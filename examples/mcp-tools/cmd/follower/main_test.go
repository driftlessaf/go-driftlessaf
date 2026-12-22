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
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/toolcall/mcpserver"
	mcptools "chainguard.dev/driftlessaf/examples/mcp-tools"
	"chainguard.dev/driftlessaf/reconcilers/mcpeventsreconciler"
	"chainguard.dev/driftlessaf/store/blob"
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
