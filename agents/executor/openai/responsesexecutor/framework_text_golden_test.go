/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package responsesexecutor

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"github.com/google/go-cmp/cmp"
)

var updateFrameworkText = flag.Bool("update", false, "rewrite testdata/framework-text/*.golden from the captured requests")

// TestFrameworkTextGolden pins the framework text the executor sends to the
// model, one golden file per text, captured from the request that carries it.
// The fixtures fix every id and the submit tool's name, so a golden changes
// only when the text or the input item around it does.
func TestFrameworkTextGolden(t *testing.T) {
	rows := make(map[string]struct{})
	for _, tc := range []struct {
		row string
		// first answers the first request; the run then submits.
		first map[string]any
		// request is the 0-based index of the request that carries the text.
		request int
		capture func(t *testing.T, body map[string]any) any
	}{{
		row:     "responses-tool-reasoning",
		first:   submit("submit", "done"),
		capture: reasoningProperty("lookup"),
	}, {
		row:     "submit-reasoning",
		first:   submit("submit", "done"),
		capture: reasoningProperty("submit_result"),
	}, {
		row:     "responses-continue",
		first:   map[string]any{"id": "msg_text", "type": "message", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": "I am done.", "annotations": []any{}}}},
		request: 1,
		capture: lastInputItem,
	}, {
		row:     "responses-unknown-tool",
		first:   call("missing", "missing_tool", `{}`),
		request: 1,
		capture: lastInputItem,
	}} {
		rows[tc.row] = struct{}{}
		t.Run(tc.row, func(t *testing.T) {
			rec := newRecorder(t, []map[string]any{tc.first}, []map[string]any{submit("submit", "done")})
			e := serve(t, rec.handle, config(t))
			got, err := e.Execute(t.Context(), request{}, map[string]toolcall.Tool[answer]{
				"lookup": {
					Def: toolcall.Definition{Name: "lookup", Description: "Look up a fixture."},
					Handler: func(context.Context, toolcall.ToolCall, *agenttrace.Trace[answer], *answer) map[string]any {
						return map[string]any{"result": "evidence"}
					},
				},
			})
			if err != nil || got.Text != "done" {
				t.Fatalf("Execute: got = %+v, err = %v, want the submitted answer", got, err)
			}
			requests := rec.requests()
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

// lastInputItem captures the request's last input item.
func lastInputItem(t *testing.T, body map[string]any) any {
	t.Helper()
	items := requestList(t, body, "input")
	if len(items) == 0 {
		t.Fatal("request has no input items")
	}
	return items[len(items)-1]
}

// reasoningProperty captures the reasoning property of tool's parameters.
func reasoningProperty(tool string) func(t *testing.T, body map[string]any) any {
	return func(t *testing.T, body map[string]any) any {
		t.Helper()
		for _, def := range requestList(t, body, "tools") {
			d, _ := def.(map[string]any)
			if d["name"] != tool {
				continue
			}
			parameters, _ := d["parameters"].(map[string]any)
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

// requestList returns a request body's top-level list field.
func requestList(t *testing.T, body map[string]any, field string) []any {
	t.Helper()
	list, ok := body[field].([]any)
	if !ok {
		t.Fatalf("request field %s is %T, want a list", field, body[field])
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
