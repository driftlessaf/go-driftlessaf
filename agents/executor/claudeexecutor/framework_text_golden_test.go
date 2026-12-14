/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package claudeexecutor_test

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/executor/claudeexecutor"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/submitresult"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/claudetool"
	"github.com/google/go-cmp/cmp"
)

var updateFrameworkText = flag.Bool("update", false, "rewrite testdata/framework-text/*.golden from the captured requests")

// TestFrameworkTextGolden pins the framework text the executor sends to the
// model, one golden file per text, captured from the request that carries it.
// The fixtures fix every id and the submit tool's name, and cache_control
// markers are dropped from captured messages, so a golden changes only when
// the text or the message around it does.
func TestFrameworkTextGolden(t *testing.T) {
	rows := make(map[string]struct{})
	for _, tc := range []struct {
		row      string
		requests func(t *testing.T) [][]byte
		// request is the 0-based index of the request that carries the text.
		request int
		capture func(t *testing.T, body []byte) any
	}{{
		row:      "claude-tool-reasoning",
		requests: func(t *testing.T) [][]byte { return frameworkTextRun(t, submitOnly(t)) },
		capture:  reasoningProperty("lookup"),
	}, {
		row:      "claude-submit-reasoning",
		requests: func(t *testing.T) [][]byte { return frameworkTextRun(t, submitOnly(t)) },
		capture:  reasoningProperty("submit_result"),
	}, {
		row:      "submit-redirect",
		requests: func(t *testing.T) [][]byte { return frameworkTextRun(t, textThenSubmit(t)) },
		request:  1,
		capture:  message(0),
	}, {
		row: "work-first-redirect",
		requests: func(t *testing.T) [][]byte {
			// An automatic-only model with a work tool and turns to spare.
			return frameworkTextRun(t, textThenSubmit(t),
				claudeexecutor.WithModel[errCapRequest, errCapResponse]("claude-mythos-5-1"))
		},
		request: 1,
		capture: message(0),
	}, {
		row: "prompt-budget-finalize",
		requests: func(t *testing.T) [][]byte {
			return frameworkTextRun(t, lookupThenSubmit(t, 1000),
				claudeexecutor.WithPromptTokensBeforeFinalize[errCapRequest, errCapResponse](500))
		},
		request: 1,
		capture: message(0),
	}, {
		row: "deadline-finalize",
		requests: func(t *testing.T) [][]byte {
			// Each lookup takes 100s of the 360s run, so the third ends inside
			// the 110s threshold and the fourth request carries the nudge.
			result, reqs, _, err := deadlineRun{
				opts:        []claudeexecutor.Option[errCapRequest, errCapResponse]{finalizeBeforeDeadline(110 * time.Second)},
				script:      []string{"lookup", "lookup", "lookup", "done"},
				lookupTakes: 100 * time.Second,
			}.execute(t)
			if err != nil || result.Answer != "done" {
				t.Fatalf("Execute: result = %+v, err = %v, want the submitted answer", result, err)
			}
			return reqs
		},
		request: 3,
		capture: message(0),
	}, {
		row: "early-finalize",
		requests: func(t *testing.T) [][]byte {
			return frameworkTextRun(t, lookupThenSubmit(t, 0),
				claudeexecutor.WithMaxToolCallsBeforeFinalize[errCapRequest, errCapResponse](1))
		},
		request: 1,
		capture: message(0),
	}, {
		row:      "refusal-nudge",
		requests: refusalThenSubmit,
		request:  1,
		capture:  message(0),
	}, {
		row:      "refused-turn-placeholder",
		requests: refusalThenSubmit,
		request:  1,
		capture:  message(1),
	}, {
		row: "unknown-tool",
		requests: func(t *testing.T) [][]byte {
			return frameworkTextRun(t, func(n int) []string {
				if n == 1 {
					return unknownToolCallTurn("msg_1", "toolu_missing", "missing_tool")
				}
				return promptSizedToolTurn(t, n, "submit_result", submitInput("done"), 10, 0, 0)
			})
		},
		request: 1,
		capture: toolResult("toolu_missing"),
	}} {
		rows[tc.row] = struct{}{}
		t.Run(tc.row, func(t *testing.T) {
			requests := tc.requests(t)
			if tc.request >= len(requests) {
				t.Fatalf("requests: got = %d, want more than %d", len(requests), tc.request)
			}
			checkFrameworkTextGolden(t, tc.row, tc.capture(t, requests[tc.request]))
		})
	}

	// A golden that no row captures would pass unread, so a removed row
	// would stop pinning its text without any golden changing.
	goldens, err := filepath.Glob(filepath.Join("testdata", "framework-text", "*.golden"))
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range goldens {
		if _, ok := rows[strings.TrimSuffix(filepath.Base(g), ".golden")]; !ok {
			t.Errorf("%s: no row captures it", g)
		}
	}
}

// frameworkTextRun runs the executor with a lookup work tool and the real
// submit tool against the scripted turns, and returns the request bodies it
// sent. The run must end with the submitted answer "done".
func frameworkTextRun(t *testing.T, script func(n int) []string, opts ...claudeexecutor.Option[errCapRequest, errCapResponse]) [][]byte {
	t.Helper()
	client, requests := newExecTestClient(t, script)
	exec, err := claudeexecutor.New[errCapRequest, errCapResponse](client, promptbuilder.MustNewPrompt("Review this synthetic changeset."),
		append([]claudeexecutor.Option[errCapRequest, errCapResponse]{
			claudeexecutor.WithModel[errCapRequest, errCapResponse]("claude-sonnet-4-6"),
			claudeexecutor.WithMaxTurns[errCapRequest, errCapResponse](8),
			claudeexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
			claudeexecutor.WithSubmitResultProvider[errCapRequest, errCapResponse](submitresult.ClaudeToolForResponse[errCapResponse]),
		}, opts...)...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	result, err := exec.Execute(t.Context(), errCapRequest{}, map[string]claudetool.Metadata[errCapResponse]{
		"lookup": claudetool.FromTool(toolcall.Tool[errCapResponse]{
			Def: toolcall.Definition{Name: "lookup", Description: "Look up a fixture."},
			Handler: func(context.Context, toolcall.ToolCall, *agenttrace.Trace[errCapResponse], *errCapResponse) map[string]any {
				return map[string]any{"result": "evidence"}
			},
		}),
	})
	if err != nil || result.Answer != "done" {
		t.Fatalf("Execute: result = %+v, err = %v, want the submitted answer", result, err)
	}
	return requests()
}

func submitOnly(t *testing.T) func(n int) []string {
	return func(n int) []string {
		return promptSizedToolTurn(t, n, "submit_result", submitInput("done"), 10, 0, 0)
	}
}

func textThenSubmit(t *testing.T) func(n int) []string {
	return func(n int) []string {
		if n == 1 {
			return fableTestTurn(t, n, "", nil)
		}
		return fableTestTurn(t, n, "submit_result", submitInput("done"))
	}
}

// lookupThenSubmit calls lookup after a prompt with cacheRead cached input
// tokens, then submits.
func lookupThenSubmit(t *testing.T, cacheRead int) func(n int) []string {
	return func(n int) []string {
		if n == 1 {
			return promptSizedToolTurn(t, n, "lookup", map[string]any{"q": "x"}, 10, cacheRead, 0)
		}
		return promptSizedToolTurn(t, n, "submit_result", submitInput("done"), 10, 0, 0)
	}
}

// refusalThenSubmit is refused in the category "cyber", then submits.
func refusalThenSubmit(t *testing.T) [][]byte {
	return frameworkTextRun(t, func(n int) []string {
		if n == 1 {
			return refusalTurn
		}
		return promptSizedToolTurn(t, n, "submit_result", submitInput("done"), 10, 0, 0)
	}, claudeexecutor.WithRefusalNudge[errCapRequest, errCapResponse](1))
}

// message captures the message fromEnd places before the last one, counted
// from 0.
func message(fromEnd int) func(t *testing.T, body []byte) any {
	return func(t *testing.T, body []byte) any {
		t.Helper()
		messages := requestList(t, body, "messages")
		if fromEnd >= len(messages) {
			t.Fatalf("request has %d messages, want more than %d", len(messages), fromEnd)
		}
		m := messages[len(messages)-1-fromEnd]
		stripCacheControl(m)
		return m
	}
}

// toolResult captures the tool_result block answering toolUseID.
func toolResult(toolUseID string) func(t *testing.T, body []byte) any {
	return func(t *testing.T, body []byte) any {
		t.Helper()
		for _, m := range requestList(t, body, "messages") {
			content, _ := m.(map[string]any)["content"].([]any)
			for _, block := range content {
				b, _ := block.(map[string]any)
				if b["type"] == "tool_result" && b["tool_use_id"] == toolUseID {
					stripCacheControl(b)
					return b
				}
			}
		}
		t.Fatalf("request has no tool_result for %q", toolUseID)
		return nil
	}
}

// reasoningProperty captures the reasoning property of tool's input schema.
func reasoningProperty(tool string) func(t *testing.T, body []byte) any {
	return func(t *testing.T, body []byte) any {
		t.Helper()
		for _, def := range requestList(t, body, "tools") {
			d, _ := def.(map[string]any)
			if d["name"] != tool {
				continue
			}
			schema, _ := d["input_schema"].(map[string]any)
			properties, _ := schema["properties"].(map[string]any)
			if p, ok := properties["reasoning"]; ok {
				return p
			}
			t.Fatalf("tool %q has no reasoning property", tool)
		}
		t.Fatalf("request advertises no tool %q", tool)
		return nil
	}
}

// requestList decodes a request body and returns its top-level list field.
func requestList(t *testing.T, body []byte, field string) []any {
	t.Helper()
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("decoding the request: %v", err)
	}
	list, ok := req[field].([]any)
	if !ok {
		t.Fatalf("request field %s is %T, want a list", field, req[field])
	}
	return list
}

// checkFrameworkTextGolden compares got, as indented JSON with sorted keys
// and no HTML escaping, with testdata/framework-text/<row>.golden.
func checkFrameworkTextGolden(t *testing.T, row string, got any) {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(got); err != nil {
		t.Fatalf("encoding the capture: %v", err)
	}
	path := filepath.Join("testdata", "framework-text", row+".golden")
	if *updateFrameworkText {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	if diff := cmp.Diff(string(want), b.String()); diff != "" {
		t.Errorf("%s (-want, +got):\n%s", path, diff)
	}
}
