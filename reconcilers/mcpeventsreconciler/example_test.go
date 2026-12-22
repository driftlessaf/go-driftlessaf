/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpeventsreconciler_test

import (
	"context"
	"encoding/json"
	"time"

	"chainguard.dev/driftlessaf/agents/toolcall/mcpclient"
	"chainguard.dev/driftlessaf/reconcilers/mcpeventsreconciler"
	"chainguard.dev/driftlessaf/store/blob/gcs"
	"chainguard.dev/driftlessaf/workqueue"
	"chainguard.dev/driftlessaf/workqueue/serve"
	"cloud.google.com/go/storage"
	"github.com/chainguard-dev/clog"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Example follows one event type of an MCP server. The handler enqueues each
// changed package on another queue, whose reconciler reads the real state.
func Example() {
	var (
		ctx      context.Context
		bucket   *storage.BucketHandle
		packages workqueue.Client // the queue of another reconciler
		resync   func(context.Context) error
	)

	connect := func(ctx context.Context) (*mcp.ClientSession, error) {
		return mcpclient.Connect(ctx, "catalog", mcpclient.ServerConfig{
			Type: "http",
			URL:  "https://catalog.example.com/mcp",
		}, nil)
	}
	handle := func(ctx context.Context, sub mcpeventsreconciler.Subscription, batch mcpeventsreconciler.Batch) error {
		clog.InfoContextf(ctx, "%s: %d events", sub.Key, len(batch.Events))
		if batch.Resync {
			// Events may be missing: look at every package.
			return resync(ctx)
		}
		for _, event := range batch.Events {
			var data struct {
				Package string `json:"package"`
			}
			if err := json.Unmarshal(event.Data, &data); err != nil || data.Package == "" {
				// An error would bring the same event back.
				clog.WarnContextf(ctx, "%s: skipping an event without a package", sub.Key)
				continue
			}
			// The name comes from the server, so the other reconciler
			// checks it as it does any key.
			if _, err := packages.Process(ctx, &workqueue.ProcessRequest{Key: data.Package}); err != nil {
				return err
			}
		}
		return nil
	}

	r, err := mcpeventsreconciler.New(connect, gcs.New(bucket), handle, []mcpeventsreconciler.Subscription{{
		Key:       "published-packages",
		Event:     "package.published",
		Arguments: map[string]any{"repository": "main"},
		MaxAge:    24 * time.Hour,
	}})
	if err != nil {
		clog.FatalContextf(ctx, "Creating the reconciler: %v", err)
	}
	defer func() { _ = r.Close() }()
	_ = serve.ListenAndServe(ctx, r)
}
