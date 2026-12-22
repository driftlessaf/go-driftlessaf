/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcptools

import (
	"context"
	"encoding/json"
	"errors"

	"chainguard.dev/driftlessaf/agents/toolcall/mcpclient"
	"chainguard.dev/driftlessaf/reconcilers/mcpeventsreconciler"
	"github.com/chainguard-dev/clog"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"
)

// missingTermsKey is the workqueue key of the follower's one subscription.
const missingTermsKey = "missing-terms"

// NewFollower returns a reconciler that follows the term.missing events of
// the glossary server at endpoint, and calls report with the terms that
// callers looked up in vain. It keeps its position in store, and sends the
// server the Bearer tokens that ts returns. endpoint must meet the same
// conditions as for NewCallbacks.
//
// Callers of the server wrote the terms, so report must treat them as
// untrusted. After an error from report, the workqueue retries, and report
// gets the same terms again. It can also get a term twice, because two callers
// can look up the same one.
func NewFollower(endpoint string, ts oauth2.TokenSource, store mcpeventsreconciler.Store, report func(ctx context.Context, terms []string) error) (*mcpeventsreconciler.Reconciler, error) {
	if err := checkEndpoint(endpoint); err != nil {
		return nil, err
	}
	if report == nil {
		return nil, errors.New("report is required")
	}
	connect := func(ctx context.Context) (*mcp.ClientSession, error) {
		return mcpclient.Connect(ctx, serverName,
			mcpclient.ServerConfig{Type: "http", URL: endpoint},
			mcpclient.FromTokenSource(ts))
	}
	handle := func(ctx context.Context, _ mcpeventsreconciler.Subscription, batch mcpeventsreconciler.Batch) error {
		if batch.Resync {
			// A handler reads the real state here, to find what it missed.
			// The server keeps no other record of the terms it lacks, so
			// this one can only say that there may be more.
			clog.WarnContextf(ctx, "Callers may have looked up terms that this follower did not see")
		}
		terms := make([]string, 0, len(batch.Events))
		for _, event := range batch.Events {
			var data termMissing
			if err := json.Unmarshal(event.Data, &data); err != nil || data.Term == "" || len(data.Term) > maxTermBytes {
				// An error would bring the same event back, so skip it.
				clog.WarnContextf(ctx, "Skipping a %s event without a valid term", termMissingEvent)
				continue
			}
			terms = append(terms, data.Term)
		}
		if len(terms) == 0 {
			return nil
		}
		return report(ctx, terms)
	}
	return mcpeventsreconciler.New(connect, store, handle, []mcpeventsreconciler.Subscription{{
		Key:   missingTermsKey,
		Event: termMissingEvent,
	}})
}
