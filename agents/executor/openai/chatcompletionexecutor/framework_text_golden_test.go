/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package chatcompletionexecutor_test

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/executor/openai/chatcompletionexecutor"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/submitresult"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/openaistool"
	"github.com/google/go-cmp/cmp"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
)

var updateFrameworkText = flag.Bool("update", false, "rewrite testdata/framework-text/*.golden from the captured requests")

// textCompletionJSON is a completion that answers in prose instead of
// calling a tool.
const textCompletionJSON = `{
  "id": "chatcmpl-text",
  "object": "chat.completion",
  "created": 1,
  "model": "test-model",
  "choices": [{
    "index": 0,
    "finish_reason": "stop",
    "message": {"role": "assistant", "content": "I am done."}
  }],
  "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}
}`

// TestFrameworkTextGolden pins the framework text the executor sends to the
// model, one golden file per text, captured from the request that carries it.
// The fixtures fix every id and the submit tool's name, so a golden changes
// only when the text or the message around it does.
func TestFrameworkTextGolden(t *testing.T) {
	rows := make(map[string]struct{})
	for _, tc := range []struct {
		row string
		// first answers the first request; the run then submits.
		first func(t *testing.T) string
		// request is the 0-based index of the request that carries the text.
		request int
		capture func(t *testing.T, body []byte) any
	}{{
		row:     "tool-reasoning",
		first:   submitFirst,
		capture: reasoningProperty("lookup"),
	}, {
		row:     "submit-reasoning",
		first:   submitFirst,
		capture: reasoningProperty("submit_result"),
	}, {
		row:     "submit-redirect",
		first:   func(*testing.T) string { return textCompletionJSON },
		request: 1,
		capture: lastMessage,
	}, {
		row:     "chat-empty-turn",
		first:   func(t *testing.T) string { return emptyCompletionJSON(t, "stop") },
		request: 1,
		capture: lastMessage,
	}, {
		row: "chat-invalid-tool-arguments",
		first: func(t *testing.T) string {
			return toolCallCompletionJSON(t, "chatcmpl-bad", responseToolCall{id: "call_bad", name: "lookup", arguments: `{"reasoning":`})
		},
		request: 1,
		capture: lastMessage,
	}, {
		row: "unknown-tool",
		first: func(*testing.T) string {
			return unknownToolCompletionJSON("chatcmpl-missing", "call_missing", "missing_tool")
		},
		request: 1,
		capture: toolMessage("call_missing"),
	}} {
		rows[tc.row] = struct{}{}
		t.Run(tc.row, func(t *testing.T) {
			requests := frameworkTextRun(t, tc.first(t))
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

func submitFirst(t *testing.T) string {
	return submitCompletionJSON(t, "chatcmpl-submit", "call_submit", "done")
}

// frameworkTextRun runs the executor with a lookup work tool and the real
// submit tool, answering the first request with first and every later one
// with a submit call, and returns the request bodies it sent. The run must
// end with the submitted answer "done".
func frameworkTextRun(t *testing.T, first string) [][]byte {
	t.Helper()
	var mu sync.Mutex
	var requests [][]byte
	srv := newValidatingOpenAIServer(t, func(n int, body []byte) string {
		mu.Lock()
		requests = append(requests, body)
		mu.Unlock()
		if n == 1 {
			return first
		}
		return submitCompletionJSON(t, "chatcmpl-submit", "call_submit", "done")
	})
	client := openai.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))
	exec, err := chatcompletionexecutor.New[errCapRequest, errCapResponse](client, promptbuilder.MustNewPrompt("Review this synthetic changeset."),
		chatcompletionexecutor.WithMaxTurns[errCapRequest, errCapResponse](8),
		chatcompletionexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
		chatcompletionexecutor.WithSubmitResultProvider[errCapRequest, errCapResponse](submitresult.OpenAIToolForResponse[errCapResponse]),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	result, err := exec.Execute(t.Context(), errCapRequest{}, map[string]openaistool.Metadata[errCapResponse]{
		"lookup": openaistool.FromTool(toolcall.Tool[errCapResponse]{
			Def: toolcall.Definition{Name: "lookup", Description: "Look up a fixture."},
			Handler: func(context.Context, toolcall.ToolCall, *agenttrace.Trace[errCapResponse], *errCapResponse) map[string]any {
				return map[string]any{"result": "evidence"}
			},
		}),
	})
	if err != nil || result.Answer != "done" {
		t.Fatalf("Execute: result = %+v, err = %v, want the submitted answer", result, err)
	}
	mu.Lock()
	defer mu.Unlock()
	return requests
}

// lastMessage captures the request's last message.
func lastMessage(t *testing.T, body []byte) any {
	t.Helper()
	messages := requestList(t, body, "messages")
	if len(messages) == 0 {
		t.Fatal("request has no messages")
	}
	return messages[len(messages)-1]
}

// toolMessage captures the tool message answering callID.
func toolMessage(callID string) func(t *testing.T, body []byte) any {
	return func(t *testing.T, body []byte) any {
		t.Helper()
		for _, m := range requestList(t, body, "messages") {
			if msg, _ := m.(map[string]any); msg["role"] == "tool" && msg["tool_call_id"] == callID {
				return msg
			}
		}
		t.Fatalf("request has no tool message for %q", callID)
		return nil
	}
}

// reasoningProperty captures the reasoning property of tool's parameters.
func reasoningProperty(tool string) func(t *testing.T, body []byte) any {
	return func(t *testing.T, body []byte) any {
		t.Helper()
		for _, def := range requestList(t, body, "tools") {
			fn, _ := def.(map[string]any)["function"].(map[string]any)
			if fn["name"] != tool {
				continue
			}
			parameters, _ := fn["parameters"].(map[string]any)
			properties, _ := parameters["properties"].(map[string]any)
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
