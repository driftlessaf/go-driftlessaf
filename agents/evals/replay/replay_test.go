/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package replay

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/toolcall"
)

type response struct{ Text string }

// entry stands in for a typed tool result, such as a log entry struct.
type entry struct {
	Resource string `json:"resource"`
	Message  string `json:"message"`
}

// liveTools returns a read_logs tool that answers from answers by target and
// counts its calls, standing in for a tool backed by a live system.
func liveTools(answers map[string]string, calls *int) map[string]toolcall.Tool[*response] {
	return map[string]toolcall.Tool[*response]{
		"read_logs": {
			Def: toolcall.Definition{Name: "read_logs", Description: "Read logs.", Parameters: []toolcall.Parameter{{Name: "target", Type: "string", Required: true}}},
			Handler: func(_ context.Context, call toolcall.ToolCall, _ *agenttrace.Trace[*response], _ **response) map[string]any {
				*calls++
				target, _ := call.Args["target"].(string)
				return map[string]any{"entries": []entry{{Resource: target, Message: answers[target]}}, "count": 1}
			},
		},
	}
}

func newTrace(t *testing.T) *agenttrace.Trace[*response] {
	t.Helper()
	trace, done := agenttrace.StartTrace[*response](t.Context(), "test")
	t.Cleanup(func() { done(nil, nil) })
	return trace
}

func call(t *testing.T, tools map[string]toolcall.Tool[*response], trace *agenttrace.Trace[*response], name string, args map[string]any) map[string]any {
	t.Helper()
	tool, ok := tools[name]
	if !ok {
		t.Fatalf("tool %q: got = missing, want = present", name)
	}
	return tool.Handler(t.Context(), toolcall.ToolCall{ID: fmt.Sprint(rand.Int64()), Name: name, Args: args}, trace, nil)
}

func TestRecordSaveLoadReplay(t *testing.T) {
	msg := fmt.Sprintf("malformed version v%d", rand.Int64())
	live := 0
	rec := NewRecorder[*response]()
	tools := rec.Wrap(liveTools(map[string]string{"checkout": msg}, &live))
	trace := newTrace(t)

	recorded := call(t, tools, trace, "read_logs", map[string]any{"target": "checkout", "reasoning": "first look"})
	if live != 1 {
		t.Fatalf("live calls: got = %d, want = 1", live)
	}
	if _, ok := recorded["entries"].([]entry); !ok {
		t.Errorf("recorder response: got = %T, want the live handler's own value", recorded["entries"])
	}

	path := filepath.Join(t.TempDir(), "case.snapshot.yaml")
	if err := rec.Snapshot().Save(path); err != nil {
		t.Fatalf("Save: got = %v, want = nil", err)
	}
	snap, err := Load(path)
	if err != nil {
		t.Fatalf("Load: got = %v, want = nil", err)
	}
	if len(snap.Definitions) != 1 || snap.Definitions[0].Name != "read_logs" || len(snap.Definitions[0].Parameters) != 1 {
		t.Errorf("definitions: got = %+v, want the read_logs definition", snap.Definitions)
	}
	if len(snap.Calls) != 1 {
		t.Fatalf("calls: got = %d, want = 1", len(snap.Calls))
	}
	if _, ok := snap.Calls[0].Args["reasoning"]; ok {
		t.Error("recorded args: got = reasoning present, want = dropped")
	}

	player := NewPlayer[*response](snap)
	replayTrace := newTrace(t)
	got := call(t, player.Tools(nil), replayTrace, "read_logs", map[string]any{"target": "checkout", "reasoning": "a different reason"})
	entries, _ := got["entries"].([]any)
	if len(entries) != 1 || entries[0].(map[string]any)["message"] != msg {
		t.Errorf("replayed entries: got = %v, want one entry with message %q", got["entries"], msg)
	}
	if live != 1 {
		t.Errorf("live calls after replay: got = %d, want = 1", live)
	}
	if len(replayTrace.ToolCalls) != 1 || replayTrace.ToolCalls[0].Name != "read_logs" {
		t.Errorf("replay trace tool calls: got = %v, want one read_logs call", replayTrace.ToolCalls)
	}
	if m := player.Misses(); len(m) != 0 {
		t.Errorf("misses: got = %v, want none", m)
	}
}

func TestPlayerMatching(t *testing.T) {
	snap := &Snapshot{
		Definitions: []toolcall.Definition{{Name: "read_file"}},
		Calls: []Call{{
			Tool: "read_file", Args: map[string]any{"path": "a.go"}, Response: map[string]any{"content": "first"},
		}, {
			Tool: "read_file", Args: map[string]any{"path": "a.go"}, Response: map[string]any{"content": "second"},
		}, {
			Tool: "read_file", Args: map[string]any{"path": "b.go", "limit": 100}, Response: map[string]any{"content": "b"},
		}},
	}
	tests := []struct {
		name string
		args map[string]any
		want any
	}{{
		name: "first match",
		args: map[string]any{"path": "a.go"},
		want: "first",
	}, {
		name: "repeat replays in order",
		args: map[string]any{"path": "a.go"},
		want: "second",
	}, {
		name: "after every match is used, the last answers again",
		args: map[string]any{"path": "a.go"},
		want: "second",
	}, {
		// YAML decodes 100 as a float64 in some paths; values compare by JSON.
		name: "numeric widening still matches",
		args: map[string]any{"path": "b.go", "limit": float64(100)},
		want: "b",
	}, {
		name: "extra args still match a recorded subset",
		args: map[string]any{"path": "a.go", "offset": 0},
		want: "second",
	}}
	player := NewPlayer[*response](snap)
	tools := player.Tools(nil)
	trace := newTrace(t)
	for _, tt := range tests {
		got := call(t, tools, trace, "read_file", tt.args)
		if got["content"] != tt.want {
			t.Errorf("%s: got = %v, want = %v", tt.name, got["content"], tt.want)
		}
	}
	if m := player.Misses(); len(m) != 0 {
		t.Errorf("misses: got = %v, want none", m)
	}
}

func TestPlayerMiss(t *testing.T) {
	snap := &Snapshot{
		Definitions: []toolcall.Definition{{Name: "read_file"}},
		Calls:       []Call{{Tool: "read_file", Args: map[string]any{"path": "a.go"}, Response: map[string]any{"content": "a"}}},
	}
	player := NewPlayer[*response](snap)
	trace := newTrace(t)
	got := call(t, player.Tools(nil), trace, "read_file", map[string]any{"path": "missing.go", "reasoning": "x"})
	if got["error"] == nil {
		t.Errorf("miss response: got = %v, want an error", got)
	}
	misses := player.Misses()
	if len(misses) != 1 || misses[0].Args["path"] != "missing.go" {
		t.Fatalf("misses: got = %v, want one miss for missing.go", misses)
	}
	if _, ok := misses[0].Args["reasoning"]; ok {
		t.Error("miss args: got = reasoning present, want = dropped")
	}
	// A miss is a fixture gap, not an agent error, so the trace records no error.
	if len(trace.ToolCalls) != 1 || trace.ToolCalls[0].Error != nil {
		t.Errorf("trace: got = %+v, want one tool call without an error", trace.ToolCalls)
	}
}

func TestLoadRejectsNamelessCall(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.snapshot.yaml")
	if err := (&Snapshot{Calls: []Call{{Args: map[string]any{"a": 1}}}}).Save(path); err != nil {
		t.Fatalf("Save: got = %v, want = nil", err)
	}
	if _, err := Load(path); err == nil {
		t.Error("Load: got = nil, want an error for a call with no tool name")
	}
}

func TestConcurrentUse(t *testing.T) {
	var mu sync.Mutex
	live := 0
	answers := map[string]string{"t": "m"}
	rec := NewRecorder[*response]()
	inner := liveTools(answers, &live)
	handler := inner["read_logs"].Handler
	// The live counter is not concurrency-safe; guard it so only the Recorder
	// and Player are under test.
	inner["read_logs"] = toolcall.Tool[*response]{Def: inner["read_logs"].Def, Handler: func(ctx context.Context, c toolcall.ToolCall, tr *agenttrace.Trace[*response], r **response) map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return handler(ctx, c, tr, r)
	}}
	tools := rec.Wrap(inner)
	trace := newTrace(t)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			tools["read_logs"].Handler(t.Context(), toolcall.ToolCall{Name: "read_logs", Args: map[string]any{"target": "t"}}, trace, nil)
		})
	}
	wg.Wait()
	snap := rec.Snapshot()
	if len(snap.Calls) != 20 {
		t.Fatalf("recorded calls: got = %d, want = 20", len(snap.Calls))
	}
	player := NewPlayer[*response](snap)
	replayTools := player.Tools(nil)
	for range 20 {
		wg.Go(func() {
			replayTools["read_logs"].Handler(t.Context(), toolcall.ToolCall{Name: "read_logs", Args: map[string]any{"target": "t"}}, trace, nil)
		})
	}
	wg.Wait()
	if m := player.Misses(); len(m) != 0 {
		t.Errorf("misses: got = %d, want = 0", len(m))
	}
}

// grader records Grade calls.
type grader struct {
	scores []float64
}

func (g *grader) Fail(string)               { g.scores = append(g.scores, 0) }
func (g *grader) Log(string)                {}
func (g *grader) Grade(s float64, _ string) { g.scores = append(g.scores, s) }
func (g *grader) Increment()                {}
func (g *grader) Total() int64              { return 0 }

func TestPlayerApproximateMatch(t *testing.T) {
	snap := &Snapshot{
		Definitions: []toolcall.Definition{{Name: "read_file"}, {Name: "search_codebase"}, {Name: "read_logs"}},
		Calls: []Call{{
			Tool: "read_file", Args: map[string]any{"path": "a.yaml", "limit": 3000}, Response: map[string]any{"content": "a"},
		}, {
			Tool: "search_codebase", Args: map[string]any{"path": "src", "pattern": "failed to list references"}, Response: map[string]any{"matches": 1},
		}, {
			Tool: "read_logs", Args: map[string]any{"target": "svc", "key": "A"}, Response: map[string]any{"entries": "key A"},
		}},
	}
	tests := []struct {
		name       string
		tool       string
		args       map[string]any
		wantMiss   bool
		wantApprox bool
	}{{
		name: "zero offset is exact",
		tool: "read_file",
		args: map[string]any{"path": "a.yaml", "limit": 3000, "offset": 0},
	}, {
		name:       "omitted limit is approximate",
		tool:       "read_file",
		args:       map[string]any{"path": "a.yaml"},
		wantApprox: true,
	}, {
		name:       "different limit is approximate",
		tool:       "read_file",
		args:       map[string]any{"path": "a.yaml", "limit": 500},
		wantApprox: true,
	}, {
		// A different offset reads different content.
		name:     "different offset misses",
		tool:     "read_file",
		args:     map[string]any{"path": "a.yaml", "limit": 3000, "offset": 100},
		wantMiss: true,
	}, {
		// The recording has no context_lines, so its matches come back as
		// bare pointers.
		name:       "added context_lines is approximate",
		tool:       "search_codebase",
		args:       map[string]any{"path": "src", "pattern": "failed to list references", "context_lines": float64(2)},
		wantApprox: true,
	}, {
		name:       "omitted optional arg is approximate",
		tool:       "search_codebase",
		args:       map[string]any{"pattern": "failed to list references"},
		wantApprox: true,
	}, {
		name:     "conflicting value misses",
		tool:     "read_file",
		args:     map[string]any{"path": "b.yaml"},
		wantMiss: true,
	}, {
		// A filter the recording lacks changes what is read.
		name:     "extra filter misses",
		tool:     "read_logs",
		args:     map[string]any{"target": "svc", "key": "A", "trace": "T1"},
		wantMiss: true,
	}, {
		name:     "different filter misses",
		tool:     "read_logs",
		args:     map[string]any{"target": "svc", "trace": "T1"},
		wantMiss: true,
	}, {
		name:     "missing filter misses",
		tool:     "read_logs",
		args:     map[string]any{"target": "svc"},
		wantMiss: true,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			player := NewPlayer[*response](snap, OptionalArgs("search_codebase", "path"))
			trace := newTrace(t)
			got := call(t, player.Tools(nil), trace, tt.tool, tt.args)
			// The markers are for CoverageEval, on the trace; the model never
			// sees them.
			if _, ok := got[missMarker]; ok {
				t.Errorf("response to the model: got = %v, want no %s", got, missMarker)
			}
			if _, ok := got[approxMarker]; ok {
				t.Errorf("response to the model: got = %v, want no %s", got, approxMarker)
			}
			traced := trace.ToolCalls[0].Result.(map[string]any)
			if miss := traced[missMarker] == true; miss != tt.wantMiss {
				t.Errorf("miss: got = %v (%v), want = %v", miss, traced, tt.wantMiss)
			}
			if approx := traced[approxMarker] == true; approx != tt.wantApprox {
				t.Errorf("approximate: got = %v, want = %v", approx, tt.wantApprox)
			}
		})
	}
}

func TestPlayerPrefersUsedExactMatch(t *testing.T) {
	// A repeated exact call must get its own answer again, not an unused
	// recorded call that is merely compatible.
	snap := &Snapshot{
		Definitions: []toolcall.Definition{{Name: "read_logs"}},
		Calls: []Call{{
			Tool: "read_logs", Args: map[string]any{"target": "svc", "key": "A"}, Response: map[string]any{"entries": "key A"},
		}, {
			Tool: "read_logs", Args: map[string]any{"target": "svc"}, Response: map[string]any{"entries": "all"},
		}},
	}
	player := NewPlayer[*response](snap)
	tools := player.Tools(nil)
	trace := newTrace(t)
	for range 2 {
		if got := call(t, tools, trace, "read_logs", map[string]any{"target": "svc", "key": "A"}); got["entries"] != "key A" {
			t.Errorf("repeated exact call: got = %v, want = key A", got["entries"])
		}
	}
}

func TestPlayerLive(t *testing.T) {
	live := 0
	liveTools := map[string]toolcall.Tool[*response]{
		"query_events": {
			Def: toolcall.Definition{Name: "query_events"},
			// Like most live tools, the live handler records itself on the
			// trace, so the Player must not record it again.
			Handler: func(_ context.Context, call toolcall.ToolCall, trace *agenttrace.Trace[*response], _ **response) map[string]any {
				live++
				tc := trace.StartToolCall(call.ID, call.Name, call.Args)
				resp := map[string]any{"row_count": 3}
				tc.Complete(resp, nil)
				return resp
			},
		},
	}
	snap := &Snapshot{
		Definitions: []toolcall.Definition{{Name: "query_events"}},
		Calls:       []Call{{Tool: "query_events", Args: map[string]any{}, Response: map[string]any{"row_count": 99}}},
	}
	player := NewPlayer[*response](snap, Live("query_events"))
	trace := newTrace(t)
	got := call(t, player.Tools(liveTools), trace, "query_events", nil)
	if got["row_count"] != 3 || live != 1 {
		t.Errorf("live tool: got = %v after %d live calls, want = the live answer from 1 call", got, live)
	}
	if len(trace.ToolCalls) != 1 || trace.ToolCalls[0].Name != "query_events" {
		t.Errorf("trace: got = %d calls, want the live call recorded once", len(trace.ToolCalls))
	}

	// A Live tool the caller does not supply is left out and listed as a miss.
	other := NewPlayer[*response](snap, Live("query_event"))
	if _, ok := other.Tools(liveTools)["query_event"]; ok {
		t.Error("misspelled live tool: got = served, want = left out")
	}
	if misses := other.Misses(); len(misses) != 1 || misses[0].Tool != "query_event" {
		t.Errorf("misses: got = %v, want the misspelled live tool", misses)
	}
}

func TestRecorderExclude(t *testing.T) {
	live := 0
	rec := NewRecorder[*response](Exclude("read_logs"))
	tools := rec.Wrap(liveTools(map[string]string{"t": "m"}, &live))
	call(t, tools, newTrace(t), "read_logs", map[string]any{"target": "t"})
	snap := rec.Snapshot()
	if live != 1 || len(snap.Calls) != 0 || len(snap.Definitions) != 0 {
		t.Errorf("excluded tool: got %d live calls and snapshot %+v, want 1 call and nothing recorded", live, snap)
	}
}

func TestSnapshotMerge(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.snapshot.yaml")
	a := &Snapshot{
		Definitions: []toolcall.Definition{{Name: "read_logs"}},
		Calls: []Call{{
			Tool: "query_events", Args: map[string]any{}, Response: map[string]any{"row_count": 1},
		}, {
			Tool: "read_logs", Args: map[string]any{"target": "t"}, Response: map[string]any{"count": 0},
		}},
	}
	if err := a.Save(path); err != nil {
		t.Fatalf("Save: got = %v, want = nil", err)
	}
	// A saved call with no args loads with empty args, so it still dedupes.
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load: got = %v, want = nil", err)
	}
	loaded.Merge(&Snapshot{
		Definitions: []toolcall.Definition{{Name: "read_file"}, {Name: "query_events"}, {Name: "read_logs", Description: "latest"}},
		Calls: []Call{{
			Tool: "query_events", Args: map[string]any{}, Response: map[string]any{"row_count": 2},
		}, {
			Tool: "read_file", Args: map[string]any{"path": "a"}, Response: map[string]any{"content": "a"},
		}},
	})
	if len(loaded.Calls) != 3 || loaded.Calls[0].Response["row_count"] != float64(1) {
		t.Errorf("calls: got = %v, want the original query_events kept and read_file added", loaded.Calls)
	}
	var names []string
	for _, d := range loaded.Definitions {
		names = append(names, d.Name)
	}
	if want := []string{"query_events", "read_file", "read_logs"}; fmt.Sprint(names) != fmt.Sprint(want) {
		t.Errorf("definitions: got = %v, want sorted %v", names, want)
	}
	if d := loaded.Definitions[2]; d.Description != "latest" {
		t.Errorf("read_logs description: got = %q, want = the later recording's %q", d.Description, "latest")
	}
}

func TestPlayerRecordsErrorsAndCopiesResponses(t *testing.T) {
	msg := fmt.Sprintf("search needs a literal prefix %d", rand.Int64())
	snap := &Snapshot{
		Definitions: []toolcall.Definition{{Name: "search_codebase"}, {Name: "read_file"}},
		Calls: []Call{{
			Tool: "search_codebase", Args: map[string]any{"pattern": ".*"}, Response: map[string]any{"error": msg},
		}, {
			Tool: "read_file", Args: map[string]any{"path": "a"}, Response: map[string]any{"content": "a"},
		}},
	}
	player := NewPlayer[*response](snap)
	tools := player.Tools(nil)
	trace := newTrace(t)

	call(t, tools, trace, "search_codebase", map[string]any{"pattern": ".*"})
	if tc := trace.ToolCalls[0]; tc.Error == nil || tc.Error.Error() != msg {
		t.Errorf("replayed error: got = %v, want = %q on the trace", tc.Error, msg)
	}

	call(t, tools, trace, "read_file", map[string]any{"path": "a"})["content"] = "changed"
	if got := call(t, tools, trace, "read_file", map[string]any{"path": "a"}); got["content"] != "a" {
		t.Errorf("content after a caller edited a response: got = %v, want = %q", got["content"], "a")
	}
	if trace.ToolCalls[1].Error != nil {
		t.Errorf("successful call error: got = %v, want = nil", trace.ToolCalls[1].Error)
	}
}

func TestCoverageEval(t *testing.T) {
	snap := &Snapshot{
		Definitions: []toolcall.Definition{{Name: "read_file"}, {Name: "search_codebase"}},
		Calls: []Call{{
			Tool: "read_file", Args: map[string]any{"path": "a.go"}, Response: map[string]any{"content": "a"},
		}, {
			Tool: "search_codebase", Args: map[string]any{"path": "src", "pattern": "p"}, Response: map[string]any{"matches": 1},
		}},
	}
	player := NewPlayer[*response](snap, OptionalArgs("search_codebase", "path"))
	tools := player.Tools(nil)
	trace := newTrace(t)
	call(t, tools, trace, "read_file", map[string]any{"path": "a.go"})
	call(t, tools, trace, "search_codebase", map[string]any{"pattern": "p"})
	call(t, tools, trace, "read_file", map[string]any{"path": "missing.go"})
	trace.StartToolCall("live", "query_events", nil).Complete(map[string]any{"row_count": 1}, nil)

	g := &grader{}
	CoverageEval[*response]("query_events")(g, trace)
	if len(g.scores) != 1 || g.scores[0] != float64(2)/3 {
		t.Errorf("coverage: got = %v, want = [0.667] (query_events skipped)", g.scores)
	}

	empty := &grader{}
	CoverageEval[*response]()(empty, newTrace(t))
	if len(empty.scores) != 0 {
		t.Errorf("coverage with no calls: got = %v, want no grade", empty.scores)
	}
}

func TestPlayerMissingDefinition(t *testing.T) {
	// A hand-written snapshot may record calls without definitions.
	snap := &Snapshot{Calls: []Call{{
		Tool: "read_file", Args: map[string]any{"path": "a"}, Response: map[string]any{"content": "a"},
	}, {
		Tool: "read_file", Args: map[string]any{"path": "b"}, Response: map[string]any{"content": "b"},
	}}}
	player := NewPlayer[*response](snap)
	if tools := player.Tools(nil); len(tools) != 0 {
		t.Errorf("tools: got = %d, want = 0 without definitions", len(tools))
	}
	if misses := player.Misses(); len(misses) != 1 || misses[0].Tool != "read_file" {
		t.Errorf("misses: got = %v, want read_file listed once", misses)
	}
}

func TestRecorderSkipsLogPolicy(t *testing.T) {
	live := 0
	tools := liveTools(map[string]string{"t": "m"}, &live)
	tool := tools["read_logs"]
	tool.Def.LogPolicy = toolcall.NewArgLogPolicy("target")
	tools["read_logs"] = tool

	rec := NewRecorder[*response]()
	args := map[string]any{"target": "t"}
	call(t, rec.Wrap(tools), newTrace(t), "read_logs", args)
	snap := rec.Snapshot()
	if live != 1 || len(snap.Calls) != 0 || len(snap.Definitions) != 1 {
		t.Fatalf("tool with a LogPolicy: got %d live calls and snapshot %+v, want 1 call and only its definition recorded", live, snap)
	}

	// The policy survives a save and load, so the replayed tool withholds the
	// same arguments the live one did.
	path := filepath.Join(t.TempDir(), "case.snapshot.yaml")
	if err := snap.Save(path); err != nil {
		t.Fatalf("Save: got = %v, want = nil", err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load: got = %v, want = nil", err)
	}
	player := NewPlayer[*response](loaded)
	tools = player.Tools(nil)
	if pol := tools["read_logs"].Def.LogPolicy; pol == nil || !slices.Equal(pol.Loggable, []string{"target"}) {
		t.Errorf("replayed LogPolicy: got = %+v, want = Loggable [target]", pol)
	}

	// Replay still offers the tool, and the unrecorded call shows as a miss.
	trace := newTrace(t)
	call(t, tools, trace, "read_logs", args)
	if misses := player.Misses(); len(misses) != 1 || misses[0].Tool != "read_logs" {
		t.Errorf("misses: got = %v, want the read_logs call", misses)
	}
	g := &grader{}
	CoverageEval[*response]()(g, trace)
	if len(g.scores) != 1 || g.scores[0] != 0 {
		t.Errorf("coverage: got = %v, want = [0]", g.scores)
	}
}

func TestSnapshotMergeKeepsRepeats(t *testing.T) {
	first, second := fmt.Sprintf("first-%d", rand.Int64()), fmt.Sprintf("second-%d", rand.Int64())
	repeat := []Call{{
		Tool: "read_file", Args: map[string]any{"path": "a"}, Response: map[string]any{"content": first},
	}, {
		Tool: "read_file", Args: map[string]any{"path": "a"}, Response: map[string]any{"content": second},
	}}
	tests := []struct {
		name string
		base []Call
	}{{
		name: "into an empty snapshot",
	}, {
		name: "into a snapshot with one of them",
		base: repeat[:1],
	}, {
		name: "into a snapshot with both",
		base: repeat,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Snapshot{Definitions: []toolcall.Definition{{Name: "read_file"}}, Calls: slices.Clone(tt.base)}
			s.Merge(&Snapshot{Calls: repeat})
			if len(s.Calls) != 2 {
				t.Fatalf("merged calls: got = %d, want = 2", len(s.Calls))
			}
			tools := NewPlayer[*response](s).Tools(nil)
			trace := newTrace(t)
			for _, want := range []string{first, second} {
				if got := call(t, tools, trace, "read_file", map[string]any{"path": "a"}); got["content"] != want {
					t.Errorf("replayed content: got = %v, want = %q", got["content"], want)
				}
			}
		})
	}
}

func TestSnapshotLogPolicyStrictAndMerged(t *testing.T) {
	// An empty allowlist is the strictest policy, not the absence of one.
	tools := liveTools(map[string]string{"t": "m"}, new(int))
	tool := tools["read_logs"]
	tool.Def.LogPolicy = toolcall.NewArgLogPolicy()
	tools["read_logs"] = tool
	rec := NewRecorder[*response]()
	rec.Wrap(tools)
	path := filepath.Join(t.TempDir(), "case.snapshot.yaml")
	if err := rec.Snapshot().Save(path); err != nil {
		t.Fatalf("Save: got = %v, want = nil", err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load: got = %v, want = nil", err)
	}
	if pol := NewPlayer[*response](loaded).Tools(nil)["read_logs"].Def.LogPolicy; pol == nil || len(pol.Loggable) != 0 {
		t.Errorf("strict LogPolicy after a round trip: got = %+v, want = an empty allowlist", pol)
	}

	// A merged definition brings its own policy, or drops the old one.
	loaded.Merge(&Snapshot{
		Definitions: []toolcall.Definition{{Name: "read_logs"}},
		LogPolicies: map[string][]string{"read_logs": {"target"}},
	})
	if got := loaded.LogPolicies["read_logs"]; !slices.Equal(got, []string{"target"}) {
		t.Errorf("merged LogPolicy: got = %v, want = [target]", got)
	}
	loaded.Merge(&Snapshot{Definitions: []toolcall.Definition{{Name: "read_logs"}}})
	if _, ok := loaded.LogPolicies["read_logs"]; ok {
		t.Errorf("LogPolicy after merging a definition without one: got = %v, want = none", loaded.LogPolicies)
	}
}

func TestSnapshotMergeDropsCallsUnderLogPolicy(t *testing.T) {
	// A tool recorded before it declared a LogPolicy keeps no raw calls once a
	// recording with the policy merges in.
	s := &Snapshot{
		Definitions: []toolcall.Definition{{Name: "read_logs"}, {Name: "read_file"}},
		Calls: []Call{{
			Tool: "read_logs", Args: map[string]any{"target": "t"}, Response: map[string]any{"entries": "secret"},
		}, {
			Tool: "read_file", Args: map[string]any{"path": "a"}, Response: map[string]any{"content": "a"},
		}},
	}
	s.Merge(&Snapshot{
		Definitions: []toolcall.Definition{{Name: "read_logs"}},
		LogPolicies: map[string][]string{"read_logs": {"target"}},
	})
	if len(s.Calls) != 1 || s.Calls[0].Tool != "read_file" {
		t.Errorf("calls after merging a policy: got = %v, want only the read_file call", s.Calls)
	}
}

func TestRecorderRedactNeverWritesSecrets(t *testing.T) {
	token := fmt.Sprintf("token-%d", rand.Int64())
	account := fmt.Sprintf("account-%d", rand.Int64())
	message := fmt.Sprintf("password reset for user-%d", rand.Int64())
	rec := NewRecorder[*response](Redact(func(c Call) Call {
		delete(c.Args, "token")
		// An edit in place must stay in the recorded copy.
		c.Args["filter"].(map[string]any)["account"] = "REDACTED"
		for _, e := range c.Response["entries"].([]any) {
			e.(map[string]any)["message"] = "REDACTED"
		}
		return c
	}))
	tools := rec.Wrap(liveTools(map[string]string{"checkout": message}, new(int)))
	args := map[string]any{"target": "checkout", "token": token, "filter": map[string]any{"account": account}}
	got := call(t, tools, newTrace(t), "read_logs", args)

	// The agent still gets the live response, and its call keeps its arguments.
	if entries, _ := got["entries"].([]entry); len(entries) != 1 || entries[0].Message != message {
		t.Errorf("live response: got = %v, want the unredacted entry with %q", got["entries"], message)
	}
	if args["token"] != token || args["filter"].(map[string]any)["account"] != account {
		t.Errorf("live call args after recording: got = %v, want them unchanged", args)
	}

	inMemory, err := json.Marshal(rec.Snapshot())
	if err != nil {
		t.Fatalf("json.Marshal: got = %v, want = nil", err)
	}
	path := filepath.Join(t.TempDir(), "case.snapshot.yaml")
	if err := rec.Snapshot().Save(path); err != nil {
		t.Fatalf("Save: got = %v, want = nil", err)
	}
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: got = %v, want = nil", err)
	}
	for _, secret := range []string{token, account, message} {
		if strings.Contains(string(inMemory), secret) {
			t.Errorf("Recorder.Snapshot: got = contains %q, want = redacted", secret)
		}
		if strings.Contains(string(written), secret) {
			t.Errorf("written snapshot: got = contains %q, want = redacted", secret)
		}
	}
	// The call is still recorded, redacted, so the checks above are not vacuous.
	if !strings.Contains(string(written), "REDACTED") || !strings.Contains(string(written), "checkout") {
		t.Errorf("written snapshot: got = %s, want the redacted read_logs call", written)
	}
}

func TestRecorderRedactReplay(t *testing.T) {
	token := fmt.Sprintf("token-%d", rand.Int64())
	rec := NewRecorder[*response](Redact(func(c Call) Call {
		delete(c.Args, "token")
		return c
	}))
	args := map[string]any{"target": "checkout", "token": token}
	call(t, rec.Wrap(liveTools(map[string]string{"checkout": "m"}, new(int))), newTrace(t), "read_logs", args)
	snap := rec.Snapshot()

	tests := []struct {
		name       string
		opts       []PlayerOption
		wantMiss   bool
		wantApprox bool
	}{{
		// The replayed call still sends the token the recording dropped.
		name:     "deleted argument misses",
		wantMiss: true,
	}, {
		name:       "deleted argument declared optional matches",
		opts:       []PlayerOption{OptionalArgs("read_logs", "token")},
		wantApprox: true,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			player := NewPlayer[*response](snap, tt.opts...)
			trace := newTrace(t)
			call(t, player.Tools(nil), trace, "read_logs", args)
			traced := trace.ToolCalls[0].Result.(map[string]any)
			if miss := traced[missMarker] == true; miss != tt.wantMiss {
				t.Errorf("miss: got = %v, want = %v", miss, tt.wantMiss)
			}
			if approx := traced[approxMarker] == true; approx != tt.wantApprox {
				t.Errorf("approximate: got = %v, want = %v", approx, tt.wantApprox)
			}
		})
	}
}

func TestRecorderRedactOrderAndScope(t *testing.T) {
	var redacted []string
	rec := NewRecorder[*response](
		Exclude("query_events"),
		Redact(func(c Call) Call {
			redacted = append(redacted, c.Tool)
			c.Args["target"] = "first"
			c.Tool = "renamed"
			return c
		}),
		Redact(func(c Call) Call {
			c.Args["target"] = fmt.Sprint(c.Args["target"], "+second")
			return c
		}),
	)
	tools := liveTools(map[string]string{}, new(int))
	tools["query_events"] = toolcall.Tool[*response]{
		Def: toolcall.Definition{Name: "query_events"},
		Handler: func(context.Context, toolcall.ToolCall, *agenttrace.Trace[*response], **response) map[string]any {
			return map[string]any{"row_count": 1}
		},
	}
	tools["read_secret"] = toolcall.Tool[*response]{
		Def: toolcall.Definition{Name: "read_secret", LogPolicy: toolcall.NewArgLogPolicy()},
		Handler: func(context.Context, toolcall.ToolCall, *agenttrace.Trace[*response], **response) map[string]any {
			return map[string]any{"value": "s"}
		},
	}
	wrapped := rec.Wrap(tools)
	trace := newTrace(t)
	call(t, wrapped, trace, "read_logs", map[string]any{"target": "t"})
	call(t, wrapped, trace, "query_events", nil)
	call(t, wrapped, trace, "read_secret", nil)

	// Excluded tools and tools with a LogPolicy record no calls to redact.
	if want := []string{"read_logs"}; !slices.Equal(redacted, want) {
		t.Errorf("redacted tools: got = %v, want = %v", redacted, want)
	}
	snap := rec.Snapshot()
	if len(snap.Calls) != 1 {
		t.Fatalf("recorded calls: got = %d, want = 1", len(snap.Calls))
	}
	if got := snap.Calls[0]; got.Tool != "read_logs" || got.Args["target"] != "first+second" {
		t.Errorf("recorded call: got = %s %v, want = read_logs with target first+second", got.Tool, got.Args)
	}
}

// probeTools returns one tool, probe, whose handler returns resp.
func probeTools(resp map[string]any) map[string]toolcall.Tool[*response] {
	return map[string]toolcall.Tool[*response]{
		"probe": {
			Def: toolcall.Definition{Name: "probe"},
			Handler: func(context.Context, toolcall.ToolCall, *agenttrace.Trace[*response], **response) map[string]any {
				return resp
			},
		},
	}
}

func TestRecorderRedactGetsEmptyMaps(t *testing.T) {
	tests := []struct {
		name string
		args map[string]any
		resp map[string]any
	}{{
		name: "handler returns nil",
		args: map[string]any{"target": "checkout"},
	}, {
		// json.Marshal refuses an infinite number, so these arguments fail
		// the JSON round trip.
		name: "arguments fail the round trip",
		args: map[string]any{"limit": math.Inf(1)},
		resp: map[string]any{"ok": true},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// No nil check: a write to either map must not panic.
			rec := NewRecorder[*response](Redact(func(c Call) Call {
				c.Args["redacted"] = true
				c.Response["redacted"] = true
				return c
			}))
			call(t, rec.Wrap(probeTools(tt.resp)), newTrace(t), "probe", tt.args)
			calls := rec.Snapshot().Calls
			if len(calls) != 1 || calls[0].Args["redacted"] != true || calls[0].Response["redacted"] != true {
				t.Errorf("recorded calls: got = %v, want one call with both redactor writes", calls)
			}
		})
	}
}

func TestRecorderRedactEmptyResponseLeftOut(t *testing.T) {
	rec := NewRecorder[*response](Redact(func(c Call) Call { return c }))
	call(t, rec.Wrap(probeTools(nil)), newTrace(t), "probe", map[string]any{"target": "checkout"})
	path := filepath.Join(t.TempDir(), "case.snapshot.yaml")
	if err := rec.Snapshot().Save(path); err != nil {
		t.Fatalf("Save: got = %v, want = nil", err)
	}
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: got = %v, want = nil", err)
	}
	if strings.Contains(string(written), "response") {
		t.Errorf("written snapshot: got = %s, want no response for a nil handler result", written)
	}
	if !strings.Contains(string(written), "checkout") {
		t.Errorf("written snapshot: got = %s, want the probe call", written)
	}
}

func TestRedactNilPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("Redact(nil): got = no panic, want = panic")
		}
	}()
	Redact(nil)
}
