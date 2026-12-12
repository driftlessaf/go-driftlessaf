/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package replay_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/evals/replay"
	"chainguard.dev/driftlessaf/agents/toolcall"
)

type Response struct{}

func Example() {
	ctx := context.Background()
	trace, done := agenttrace.StartTrace[*Response](ctx, "example")
	defer done(nil, nil)

	// A live tool, for example one that reads a log store.
	live := map[string]toolcall.Tool[*Response]{
		"read_logs": {
			Def: toolcall.Definition{Name: "read_logs"},
			Handler: func(context.Context, toolcall.ToolCall, *agenttrace.Trace[*Response], **Response) map[string]any {
				return map[string]any{"message": "Reconciliation failed"}
			},
		},
	}

	// Record while running against live systems.
	rec := replay.NewRecorder[*Response]()
	tools := rec.Wrap(live)
	tools["read_logs"].Handler(ctx, toolcall.ToolCall{Name: "read_logs", Args: map[string]any{"target": "checkout"}}, trace, nil)

	dir, err := os.MkdirTemp("", "replay")
	if err != nil {
		return
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "case.snapshot.yaml")
	if err := rec.Snapshot().Save(path); err != nil {
		return
	}

	// Replay offline in the eval.
	snap, err := replay.Load(path)
	if err != nil {
		return
	}
	player := replay.NewPlayer[*Response](snap)
	got := player.Tools(nil)["read_logs"].Handler(ctx, toolcall.ToolCall{Name: "read_logs", Args: map[string]any{"target": "checkout"}}, trace, nil)
	fmt.Println(got["message"], len(player.Misses()))
	// Output: Reconciliation failed 0
}

func ExampleRedact() {
	ctx := context.Background()
	trace, done := agenttrace.StartTrace[*Response](ctx, "example")
	defer done(nil, nil)

	live := map[string]toolcall.Tool[*Response]{
		"read_logs": {
			Def: toolcall.Definition{Name: "read_logs"},
			Handler: func(context.Context, toolcall.ToolCall, *agenttrace.Trace[*Response], **Response) map[string]any {
				return map[string]any{"message": "login failed", "user_email": "someone@example.com"}
			},
		},
	}

	// Drop the credential the agent passes and mask the address the tool
	// returns, before the Recorder stores the call.
	rec := replay.NewRecorder[*Response](replay.Redact(func(c replay.Call) replay.Call {
		delete(c.Args, "token")
		if _, ok := c.Response["user_email"]; ok {
			c.Response["user_email"] = "REDACTED"
		}
		return c
	}))
	args := map[string]any{"target": "checkout", "token": "example-token"}
	got := rec.Wrap(live)["read_logs"].Handler(ctx, toolcall.ToolCall{Name: "read_logs", Args: args}, trace, nil)
	fmt.Println("agent saw:", got["user_email"])

	recorded := rec.Snapshot().Calls[0]
	fmt.Println("recorded:", recorded.Response["user_email"], recorded.Args)

	// The replayed call still sends the token; OptionalArgs lets it match.
	player := replay.NewPlayer[*Response](rec.Snapshot(), replay.OptionalArgs("read_logs", "token"))
	player.Tools(nil)["read_logs"].Handler(ctx, toolcall.ToolCall{Name: "read_logs", Args: args}, trace, nil)
	fmt.Println("misses:", len(player.Misses()))
	// Output:
	// agent saw: someone@example.com
	// recorded: REDACTED map[target:checkout]
	// misses: 0
}
