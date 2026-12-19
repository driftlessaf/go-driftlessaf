/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package agenttrace

import (
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/go-cmp/cmp"
)

// toolIdentityKeys are the attributes that identify a tool call on its
// execute_tool span.
var toolIdentityKeys = []string{
	"gen_ai.operation.name",
	"gen_ai.tool.name",
	"gen_ai.tool.call.id",
	"gen_ai.tool.type",
	"tool.name",
	"tool.id",
}

// toolPayloadKeys are the payload attributes of an execute_tool span and the
// attributes that report a cut.
var toolPayloadKeys = []string{
	"gen_ai.input.messages",
	"gen_ai.output.messages",
	"driftlessaf.tool.reasoning",
	attrToolArgumentsOriginalBytes,
	attrToolResultOriginalBytes,
	attrToolReasoningOriginalBytes,
	"driftlessaf.payload.truncated",
}

// attrsSubset returns the span attributes named in keys.
func attrsSubset(attrs map[string]any, keys []string) map[string]any {
	got := make(map[string]any, len(keys))
	for _, k := range keys {
		if v, ok := attrs[k]; ok {
			got[k] = v
		}
	}
	return got
}

func TestToolCallSpanNames(t *testing.T) {
	tests := []struct {
		name   string
		record func(*Trace[string])
		span   string
		want   map[string]any
	}{{
		name: "call with an ID",
		record: func(tr *Trace[string]) {
			tr.StartToolCall("call-7f3a", "search", nil).Complete(nil, nil)
		},
		span: "execute_tool search",
		want: map[string]any{
			"gen_ai.operation.name": "execute_tool",
			"gen_ai.tool.name":      "search",
			"gen_ai.tool.call.id":   "call-7f3a",
			"gen_ai.tool.type":      "function",
			"tool.name":             "search",
			"tool.id":               "call-7f3a",
		},
	}, {
		// The GenAI conventions set gen_ai.tool.call.id only when the model
		// supplied an ID; tool.id keeps its empty value.
		name: "call without an ID",
		record: func(tr *Trace[string]) {
			tr.StartToolCall("", "search", nil).Complete(nil, nil)
		},
		span: "execute_tool search",
		want: map[string]any{
			"gen_ai.operation.name": "execute_tool",
			"gen_ai.tool.name":      "search",
			"gen_ai.tool.type":      "function",
			"tool.name":             "search",
			"tool.id":               "",
		},
	}, {
		name: "bad tool call",
		record: func(tr *Trace[string]) {
			tr.BadToolCall("call-9c1d", "lookup", nil, errors.New("missing argument"))
		},
		span: "execute_tool lookup",
		want: map[string]any{
			"gen_ai.operation.name": "execute_tool",
			"gen_ai.tool.name":      "lookup",
			"gen_ai.tool.call.id":   "call-9c1d",
			"gen_ai.tool.type":      "function",
			"tool.name":             "lookup",
			"tool.id":               "call-9c1d",
		},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sr := setupRecorder(t)
			trace := newTrace[string](t.Context(), "prompt")
			tt.record(trace)
			trace.complete("done", nil)

			span := findSpan(sr.Ended(), tt.span)
			if span == nil {
				t.Fatalf("span %q not found", tt.span)
			}
			if diff := cmp.Diff(tt.want, attrsSubset(attrsAsMap(span), toolIdentityKeys)); diff != "" {
				t.Errorf("identity attrs (-want +got):\n%s", diff)
			}
		})
	}
}

func TestToolCallPayloadLimit(t *testing.T) {
	// longQuery marshals to {"q":"aaa..."}: 6 bytes of prefix, 20000 of
	// value and 2 of suffix.
	longQuery := map[string]any{"q": strings.Repeat("a", 20000)}
	longQueryCut := `{"q":"` + strings.Repeat("a", defaultToolPayloadLimit-6)

	tests := []struct {
		name     string
		payloads bool
		// limit is passed to WithToolPayloadLimit; nil leaves it unset.
		limit  *int
		params map[string]any
		result any
		want   map[string]any
	}{{
		name:     "under the limit",
		payloads: true,
		limit:    new(64),
		params:   map[string]any{"q": "go"},
		result:   map[string]any{"out": "ok"},
		want: map[string]any{
			"gen_ai.input.messages":  `{"q":"go"}`,
			"gen_ai.output.messages": `{"out":"ok"}`,
		},
	}, {
		name:     "at the limit",
		payloads: true,
		limit:    new(len(`{"q":"go"}`)),
		params:   map[string]any{"q": "go"},
		want: map[string]any{
			"gen_ai.input.messages": `{"q":"go"}`,
		},
	}, {
		name:     "arguments over the limit",
		payloads: true,
		limit:    new(8),
		params:   map[string]any{"q": "golang"},
		want: map[string]any{
			"gen_ai.input.messages":         `{"q":"go`,
			attrToolArgumentsOriginalBytes:  int64(len(`{"q":"golang"}`)),
			"driftlessaf.payload.truncated": true,
		},
	}, {
		// Byte 11 is the second byte of the third "é", so the cut backs off
		// to the end of the second.
		name:     "cut inside a 2-byte rune",
		payloads: true,
		limit:    new(11),
		params:   map[string]any{"q": "ééé"},
		want: map[string]any{
			"gen_ai.input.messages":         `{"q":"éé`,
			attrToolArgumentsOriginalBytes:  int64(len(`{"q":"ééé"}`)),
			"driftlessaf.payload.truncated": true,
		},
	}, {
		// Bytes 6 to 9 hold the 4-byte rune, so a cut at 8 drops all of it.
		name:     "cut inside a 4-byte rune",
		payloads: true,
		limit:    new(8),
		params:   map[string]any{"q": "\U0001D11E"},
		want: map[string]any{
			"gen_ai.input.messages":         `{"q":"`,
			attrToolArgumentsOriginalBytes:  int64(len("{\"q\":\"\U0001D11E\"}")),
			"driftlessaf.payload.truncated": true,
		},
	}, {
		name:     "result over the limit",
		payloads: true,
		limit:    new(12),
		params:   map[string]any{"q": "go"},
		result:   map[string]any{"out": "golang"},
		want: map[string]any{
			"gen_ai.input.messages":         `{"q":"go"}`,
			"gen_ai.output.messages":        `{"out":"gola`,
			attrToolResultOriginalBytes:     int64(len(`{"out":"golang"}`)),
			"driftlessaf.payload.truncated": true,
		},
	}, {
		name:     "reasoning over the limit",
		payloads: true,
		limit:    new(16),
		params:   map[string]any{"reasoning": "check the build log"},
		want: map[string]any{
			"gen_ai.input.messages":         `{"reasoning":"ch`,
			attrToolArgumentsOriginalBytes:  int64(len(`{"reasoning":"check the build log"}`)),
			"driftlessaf.tool.reasoning":    "check the build ",
			attrToolReasoningOriginalBytes:  int64(len("check the build log")),
			"driftlessaf.payload.truncated": true,
		},
	}, {
		name:     "default limit when unset",
		payloads: true,
		params:   longQuery,
		want: map[string]any{
			"gen_ai.input.messages":         longQueryCut,
			attrToolArgumentsOriginalBytes:  int64(20008),
			"driftlessaf.payload.truncated": true,
		},
	}, {
		name:     "default limit for zero",
		payloads: true,
		limit:    new(0),
		params:   longQuery,
		want: map[string]any{
			"gen_ai.input.messages":         longQueryCut,
			attrToolArgumentsOriginalBytes:  int64(20008),
			"driftlessaf.payload.truncated": true,
		},
	}, {
		name:     "default limit for a negative value",
		payloads: true,
		limit:    new(-1),
		params:   longQuery,
		want: map[string]any{
			"gen_ai.input.messages":         longQueryCut,
			attrToolArgumentsOriginalBytes:  int64(20008),
			"driftlessaf.payload.truncated": true,
		},
	}, {
		name:   "payload tracing off",
		limit:  new(8),
		params: map[string]any{"q": "golang", "reasoning": "check the build log"},
		result: map[string]any{"out": "golang"},
		want:   map[string]any{},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sr := setupRecorder(t)
			ctx := WithPayloadsEnabled(t.Context(), tt.payloads)
			if tt.limit != nil {
				ctx = WithToolPayloadLimit(ctx, *tt.limit)
			}
			trace := newTrace[string](ctx, "prompt")
			trace.StartToolCall("call-1", "search", maps.Clone(tt.params)).Complete(tt.result, nil)
			trace.complete("done", nil)

			span := findSpan(sr.Ended(), "execute_tool search")
			if span == nil {
				t.Fatal("execute_tool search span not found")
			}
			got := attrsSubset(attrsAsMap(span), toolPayloadKeys)
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("payload attrs (-want +got):\n%s", diff)
			}
			for k, v := range got {
				if s, ok := v.(string); ok && !utf8.ValidString(s) {
					t.Errorf("%s: got invalid UTF-8 %q", k, s)
				}
			}

			// The trace record, which becomes the tool_calls[] row, keeps
			// the full payload whatever the span limit.
			raw, err := json.Marshal(trace)
			if err != nil {
				t.Fatalf("marshal trace: %v", err)
			}
			var record struct {
				ToolCalls []struct {
					Params map[string]any `json:"params"`
					Result any            `json:"result"`
				} `json:"tool_calls"`
			}
			if err := json.Unmarshal(raw, &record); err != nil {
				t.Fatalf("unmarshal trace: %v", err)
			}
			if len(record.ToolCalls) != 1 {
				t.Fatalf("tool_calls: got = %d, want = 1", len(record.ToolCalls))
			}
			if diff := cmp.Diff(tt.params, record.ToolCalls[0].Params); diff != "" {
				t.Errorf("record params (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tt.result, record.ToolCalls[0].Result); diff != "" {
				t.Errorf("record result (-want +got):\n%s", diff)
			}
		})
	}
}

func TestTruncateUTF8(t *testing.T) {
	tests := []struct {
		name string
		s    string
		n    int
		want string
	}{
		{name: "shorter than n", s: "abc", n: 4, want: "abc"},
		{name: "equal to n", s: "abc", n: 3, want: "abc"},
		{name: "ASCII cut", s: "abcdef", n: 4, want: "abcd"},
		{name: "cut before a rune", s: "abé", n: 2, want: "ab"},
		{name: "cut inside a 2-byte rune", s: "abé", n: 3, want: "ab"},
		{name: "cut inside a 3-byte rune", s: "a€", n: 3, want: "a"},
		{name: "cut inside a 4-byte rune", s: "a\U0001D11Eb", n: 4, want: "a"},
		{name: "cut after a 4-byte rune", s: "a\U0001D11Eb", n: 5, want: "a\U0001D11E"},
		{name: "no whole rune fits", s: "é", n: 1, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := truncateUTF8(tt.s, tt.n); got != tt.want {
				t.Errorf("truncateUTF8(%q, %d): got = %q, want = %q", tt.s, tt.n, got, tt.want)
			}
		})
	}
}
