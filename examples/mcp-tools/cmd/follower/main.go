/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Command follower prints the terms that callers of the glossary server
// looked up in vain, one per line, until it is interrupted.
//
// It runs the workqueue and keeps its position in memory, so that it needs no
// other service. Each start follows the server from that moment on. A deployed
// follower keeps its position in a bucket and serves a durable workqueue: see
// the README.
//
// Configuration (env): GLOSSARY_TOKEN (required) and GLOSSARY_URL (default
// http://127.0.0.1:8080/mcp).
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	mcptools "chainguard.dev/driftlessaf/examples/mcp-tools"
	"chainguard.dev/driftlessaf/reconcilers/mcpeventsreconciler"
	"chainguard.dev/driftlessaf/store/blob"
	"chainguard.dev/driftlessaf/workqueue"
	"chainguard.dev/driftlessaf/workqueue/dispatcher"
	"chainguard.dev/driftlessaf/workqueue/inmem"
	"github.com/chainguard-dev/clog"
	"github.com/sethvargo/go-envconfig"
	"golang.org/x/oauth2"
)

// GLOSSARY_TOKEN is required; enforced in main(). No required tag is used
// here: a package-level MustProcess runs during package init, before
// TestMain, so a required tag panics a same-package test binary before any
// test runs.
var env = envconfig.MustProcess(context.Background(), &struct {
	URL   string `env:"GLOSSARY_URL,default=http://127.0.0.1:8080/mcp"`
	Token string `env:"GLOSSARY_TOKEN"` // required; enforced in main()
}{})

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if env.Token == "" {
		clog.FatalContextf(ctx, "GLOSSARY_TOKEN is required")
	}

	report := func(_ context.Context, terms []string) error {
		for _, term := range terms {
			// A caller of the server wrote the term: %q escapes any control
			// characters in it.
			if _, err := fmt.Printf("%q\n", term); err != nil {
				return err
			}
		}
		return nil
	}
	follower, err := mcptools.NewFollower(env.URL, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: env.Token}), blob.NewMem(), report)
	if err != nil {
		clog.FatalContextf(ctx, "creating the follower: %v", err)
	}
	err = run(ctx, follower)
	if closeErr := follower.Close(); closeErr != nil {
		clog.WarnContextf(ctx, "closing the MCP session: %v", closeErr)
	}
	if err != nil {
		clog.FatalContextf(ctx, "following the glossary: %v", err)
	}
}

// run dispatches the keys of r from a workqueue in memory. It returns nil when
// ctx ends, and an error when a subscription ends.
func run(ctx context.Context, r *mcpeventsreconciler.Reconciler) error {
	keys := r.Keys()
	wq := inmem.NewWorkQueue(len(keys))
	for _, key := range keys {
		if err := wq.Queue(ctx, key, workqueue.Options{}); err != nil {
			return fmt.Errorf("enqueue %q: %w", key, err)
		}
	}
	for {
		// Handle runs the keys that are due. The others wait in the queue.
		err := dispatcher.Handle(ctx, wq, len(keys), len(keys), dispatcher.ProcessCallback(r.Process))
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return fmt.Errorf("dispatch: %w", err)
		}
		wait, err := nextWake(ctx, wq, keys, time.Now())
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

// nextWake returns the time from now until the first of keys is due, which is
// at least a second. It returns an error when a subscription ended.
func nextWake(ctx context.Context, wq workqueue.Interface, keys []string, now time.Time) (time.Duration, error) {
	wait := workqueue.MaximumRequeueFloor
	for _, key := range keys {
		// The queue in memory drops a dead-lettered key.
		state, err := wq.Get(ctx, key)
		if err != nil {
			return 0, fmt.Errorf("subscription %q ended, the log has the reason: %w", key, err)
		}
		wait = min(wait, time.Unix(state.GetNotBeforeTime(), 0).Sub(now))
	}
	// The queue gives the time in whole seconds, so a key can be due a little
	// later than it says.
	return max(wait, time.Second), nil
}
