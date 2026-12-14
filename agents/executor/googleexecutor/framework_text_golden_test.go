/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package googleexecutor_test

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
	"chainguard.dev/driftlessaf/agents/executor/googleexecutor"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/submitresult"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/googletool"
	"github.com/google/go-cmp/cmp"
)

var updateFrameworkText = flag.Bool("update", false, "rewrite testdata/framework-text/*.golden from the captured requests")

const (
	// frameworkTextSubmitJSON calls the real submit tool with a payload it
	// accepts.
	frameworkTextSubmitJSON = `{
	"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_submit","name":"submit_result","args":{"reasoning":"complete","result":{"answer":"done"}}}}]}}],
	"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}
}`
	// missingFunctionTurnJSON calls a function the executor has no handler
	// for.
	missingFunctionTurnJSON = `{
	"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_missing","name":"missing_tool","args":{}}}]}}],
	"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}
}`
)

// TestFrameworkTextGolden pins the framework text the executor sends to the
// model, one golden file per text, captured from the request that carries it.
// The fixtures fix every id and the submit tool's name, so a golden changes
// only when the text or the content around it does.
func TestFrameworkTextGolden(t *testing.T) {
	rows := make(map[string]struct{})
	for _, tc := range []struct {
		row string
		// first answers the first request; the run then submits.
		first string
		// request is the 0-based index of the request that carries the text.
		request int
		capture func(t *testing.T, body []byte) any
	}{{
		row:     "tool-reasoning",
		first:   frameworkTextSubmitJSON,
		capture: reasoningProperty("lookup"),
	}, {
		row:     "submit-reasoning",
		first:   frameworkTextSubmitJSON,
		capture: reasoningProperty("submit_result"),
	}, {
		row:     "submit-redirect",
		first:   textOnlyTurnJSON,
		request: 1,
		capture: lastContent,
	}, {
		row:     "gemini-max-tokens",
		first:   maxTokensTurnJSON,
		request: 1,
		capture: lastContent,
	}, {
		row:     "gemini-malformed-call",
		first:   malformedFunctionCallJSON,
		request: 1,
		capture: lastContent,
	}, {
		row:     "gemini-empty-turn",
		first:   emptyTurnJSON,
		request: 1,
		capture: lastContent,
	}, {
		row:     "gemini-unknown-function",
		first:   missingFunctionTurnJSON,
		request: 1,
		capture: functionResponse("call_missing"),
	}} {
		rows[tc.row] = struct{}{}
		t.Run(tc.row, func(t *testing.T) {
			requests := frameworkTextRun(t, tc.first)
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
// submit tool, answering the first request with first and every later one
// with a submit call, and returns the request bodies it sent. The run must
// end with the submitted answer "done".
func frameworkTextRun(t *testing.T, first string) [][]byte {
	t.Helper()
	var mu sync.Mutex
	var requests [][]byte
	srv := newValidatingGenerateContentServer(t, nil, func(n int, body []byte) string {
		mu.Lock()
		requests = append(requests, body)
		mu.Unlock()
		if n == 1 {
			return first
		}
		return frameworkTextSubmitJSON
	})
	exec, err := googleexecutor.New[errCapRequest, errCapResponse](newTestClient(t, srv.URL), promptbuilder.MustNewPrompt("Review this synthetic changeset."),
		googleexecutor.WithModel[errCapRequest, errCapResponse]("gemini-3.8-flash"),
		googleexecutor.WithMaxTurns[errCapRequest, errCapResponse](8),
		googleexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
		// Context caching would move the tool declarations out of the
		// generateContent request.
		googleexecutor.WithoutCacheControl[errCapRequest, errCapResponse](),
		googleexecutor.WithSubmitResultProvider[errCapRequest, errCapResponse](submitresult.GoogleToolForResponse[errCapResponse]),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	result, err := exec.Execute(t.Context(), errCapRequest{}, map[string]googletool.Metadata[errCapResponse]{
		"lookup": googletool.FromTool(toolcall.Tool[errCapResponse]{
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

// lastContent captures the request's last content.
func lastContent(t *testing.T, body []byte) any {
	t.Helper()
	contents := requestList(t, body, "contents")
	if len(contents) == 0 {
		t.Fatal("request has no contents")
	}
	return contents[len(contents)-1]
}

// functionResponse captures the part carrying the function response for
// call id.
func functionResponse(id string) func(t *testing.T, body []byte) any {
	return func(t *testing.T, body []byte) any {
		t.Helper()
		for _, c := range requestList(t, body, "contents") {
			parts, _ := c.(map[string]any)["parts"].([]any)
			for _, part := range parts {
				p, _ := part.(map[string]any)
				if fr, _ := p["functionResponse"].(map[string]any); fr != nil && fr["id"] == id {
					return p
				}
			}
		}
		t.Fatalf("request has no function response for %q", id)
		return nil
	}
}

// reasoningProperty captures the reasoning property of tool's parameters.
func reasoningProperty(tool string) func(t *testing.T, body []byte) any {
	return func(t *testing.T, body []byte) any {
		t.Helper()
		for _, group := range requestList(t, body, "tools") {
			decls, _ := group.(map[string]any)["functionDeclarations"].([]any)
			for _, decl := range decls {
				d, _ := decl.(map[string]any)
				if d["name"] != tool {
					continue
				}
				parameters, _ := d["parameters"].(map[string]any)
				properties, _ := parameters["properties"].(map[string]any)
				if p, ok := properties["reasoning"]; ok {
					return p
				}
				t.Fatalf("function %q has no reasoning property", tool)
			}
		}
		t.Fatalf("request declares no function %q", tool)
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
