/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package replay

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sync"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/evals"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"sigs.k8s.io/yaml"
)

const (
	// reasoningArg is the free-text argument models attach to every tool
	// call. It varies between runs of the same call, so it is dropped from
	// recorded args.
	reasoningArg = "reasoning"

	// missMarker flags, on the trace only, a response the Player made up for
	// an unrecorded call, so CoverageEval can tell a snapshot gap from a
	// tool's own error. The model never sees it.
	missMarker = "replay_miss"

	// approxMarker flags, on the trace only, a response recorded for a call
	// that differs from the replayed one in a size argument or in an optional
	// argument. The model never sees it.
	approxMarker = "replay_approx"
)

// sizeArgs change how much a call returns, not where a read starts or what a
// search matches, so a call that differs from a recording only in them still
// answers, approximately. Position arguments such as offset and page change
// what is read, so they must match.
var sizeArgs = map[string]struct{}{"limit": {}, "page_size": {}, "context_lines": {}}

// Call is one recorded tool invocation: the tool, the arguments it was called
// with, and the response it returned.
type Call struct {
	Tool     string         `json:"tool"`
	Args     map[string]any `json:"args,omitempty"`
	Response map[string]any `json:"response,omitempty"`
}

// Snapshot is a case's recorded tool surface: the definitions the agent saw
// and the calls it made. Definitions let a Player serve tools whose live
// provider is unavailable offline, such as MCP tools discovered at runtime.
type Snapshot struct {
	Definitions []toolcall.Definition `json:"definitions,omitempty"`
	// LogPolicies holds, by tool name, the arguments each tool's
	// toolcall.ArgLogPolicy lets an executor log. A Definition's LogPolicy is
	// not serialized, so the snapshot keeps it here and a Player restores it,
	// and a replay withholds the same arguments the live run did.
	LogPolicies map[string][]string `json:"log_policies,omitempty"`
	Calls       []Call              `json:"tool_calls"`
}

// Load reads a snapshot written by Save. An entry with no tool name can never
// match a call, so it is rejected as a malformed fixture.
func Load(path string) (*Snapshot, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var s Snapshot
	if err := yaml.UnmarshalStrict(data, &s); err != nil {
		return nil, fmt.Errorf("parse snapshot %s: %w", path, err)
	}
	for i := range s.Calls {
		if s.Calls[i].Tool == "" {
			return nil, fmt.Errorf("%s: tool_calls[%d] has no tool name", path, i)
		}
		// Save omits empty args, so a call recorded with none loads as nil.
		if s.Calls[i].Args == nil {
			s.Calls[i].Args = map[string]any{}
		}
	}
	return &s, nil
}

// Save writes the snapshot as YAML.
func (s *Snapshot) Save(path string) error {
	data, err := yaml.Marshal(s)
	if err != nil {
		return fmt.Errorf("marshal snapshot: %w", err)
	}
	return os.WriteFile(path, data, 0o600)
}

// Merge adds other's definitions and calls to s, skipping calls s already has
// with the same tool and args (counting repeats, so a run that made the same
// call twice keeps both responses), so several recorded runs of one case can
// cover the different paths an agent takes. A definition in other replaces
// s's definition of the same tool, so the latest recording's description
// wins. When that definition declares a LogPolicy, s's earlier calls to the
// tool are dropped, since they hold arguments the policy withholds.
func (s *Snapshot) Merge(other *Snapshot) {
	for _, d := range other.Definitions {
		s.Definitions = slices.DeleteFunc(s.Definitions, func(e toolcall.Definition) bool { return e.Name == d.Name })
		s.Definitions = append(s.Definitions, d)
		// The policy travels with the definition it belongs to.
		delete(s.LogPolicies, d.Name)
		if loggable, ok := other.LogPolicies[d.Name]; ok {
			if s.LogPolicies == nil {
				s.LogPolicies = map[string][]string{}
			}
			s.LogPolicies[d.Name] = loggable
			// Calls recorded before the tool declared a policy hold the
			// arguments it withholds, so they go.
			s.Calls = slices.DeleteFunc(s.Calls, func(c Call) bool { return c.Tool == d.Name })
		}
	}
	slices.SortFunc(s.Definitions, func(a, b toolcall.Definition) int { return cmp.Compare(a.Name, b.Name) })
	// The k-th of other's identical calls matches the k-th in s, so a run's
	// repeated calls keep every response, in order.
	base := slices.Clone(s.Calls)
	used := make(map[int]struct{}, len(base))
	for _, c := range other.Calls {
		matched := false
		for i, e := range base {
			if _, ok := used[i]; ok || !sameCall(e, c) {
				continue
			}
			used[i] = struct{}{}
			matched = true
			break
		}
		if !matched {
			s.Calls = append(s.Calls, c)
		}
	}
}

// sameCall reports whether two recorded calls are to the same tool with the
// same args.
func sameCall(a, b Call) bool {
	return a.Tool == b.Tool && jsonEqual(orEmpty(a.Args), orEmpty(b.Args))
}

// RecorderOption configures a Recorder.
type RecorderOption func(*recorderConfig)

type recorderConfig struct {
	exclude map[string]struct{}
	redact  []func(Call) Call
}

// Recorder captures every tool call an agent makes, for later replay. A
// Recorder is safe for concurrent use by multiple goroutines.
type Recorder[Resp any] struct {
	cfg recorderConfig

	mu   sync.Mutex
	defs map[string]toolcall.Definition
	snap Snapshot
}

// Exclude leaves the named tools out of the recording, for tools an eval runs
// live, such as one that returns the case's own input.
func Exclude(names ...string) RecorderOption {
	return func(c *recorderConfig) {
		for _, n := range names {
			c.exclude[n] = struct{}{}
		}
	}
}

// Redact rewrites each call with fn before the Recorder stores it, so a value
// fn removes never reaches a Snapshot or the file Save writes. fn receives a
// deep copy of the call's arguments and response in their JSON form, each a
// non-nil map, and returns the call to record. The agent still receives the
// live response. The call stays recorded under its own tool, whatever Tool fn
// returns. Several Redact options run in the order given. fn may be called
// from several goroutines at once.
//
// A Player matches a replayed call by its arguments, so a call whose
// arguments fn changed no longer matches. To redact an argument, delete it,
// and pass OptionalArgs for it to NewPlayer, so a replayed call that sends it
// still matches, flagged as approximate.
//
// Redact panics if fn is nil.
func Redact(fn func(Call) Call) RecorderOption {
	if fn == nil {
		panic("replay: Redact with a nil func")
	}
	return func(c *recorderConfig) {
		c.redact = append(c.redact, fn)
	}
}

// NewRecorder returns an empty Recorder. Pass Exclude to skip tools, and
// Redact to rewrite calls before they are recorded.
func NewRecorder[Resp any](opts ...RecorderOption) *Recorder[Resp] {
	r := &Recorder[Resp]{cfg: recorderConfig{exclude: map[string]struct{}{}}, defs: map[string]toolcall.Definition{}}
	for _, opt := range opts {
		opt(&r.cfg)
	}
	return r
}

// record returns the call to store for a handled tool call: its arguments
// without the reasoning argument, its normalized response, and whatever the
// Redact functions make of them.
func (c *recorderConfig) record(tool string, args, resp map[string]any) Call {
	call := Call{Tool: tool, Args: callArgs(args), Response: normalize(resp)}
	if len(c.redact) == 0 {
		return call
	}
	// callArgs copies only the top level, so a redactor gets a deep copy, and
	// an edit in place cannot reach the live call's arguments. The arguments
	// come from the model's JSON, so the round trip keeps them all.
	call.Args, _ = normalizeValue(call.Args).(map[string]any)
	// A redactor may write to either map without a nil check: a handler that
	// returns nil, or arguments that fail the round trip, give it an empty
	// map. omitempty leaves an empty map out of a saved snapshot.
	call.Args = orEmpty(call.Args)
	call.Response = responseOrEmpty(call.Response)
	for _, fn := range c.redact {
		call = fn(call)
		call.Tool = tool
	}
	return call
}

// Wrap returns tools whose handlers run the real handler and record the call
// and its response. Recorded responses are normalized through JSON, the form
// the model receives, so a replayed response matches the recorded one. A
// tool whose definition declares a LogPolicy keeps its definition but none of
// its calls, since a snapshot holds every argument and that policy forbids
// logging them; on replay the model is still offered the tool, and each call
// to it is a miss, so the gap shows in Player.Misses and CoverageEval.
func (r *Recorder[Resp]) Wrap(tools map[string]toolcall.Tool[Resp]) map[string]toolcall.Tool[Resp] {
	out := make(map[string]toolcall.Tool[Resp], len(tools))
	for name, t := range tools {
		if _, skip := r.cfg.exclude[name]; skip {
			out[name] = t
			continue
		}
		r.mu.Lock()
		r.defs[name] = t.Def
		r.mu.Unlock()
		if t.Def.LogPolicy != nil {
			out[name] = t
			continue
		}
		handler := t.Handler
		out[name] = toolcall.Tool[Resp]{
			Def: t.Def,
			Handler: func(ctx context.Context, call toolcall.ToolCall, trace *agenttrace.Trace[Resp], result *Resp) map[string]any {
				resp := handler(ctx, call, trace, result)
				recorded := r.cfg.record(call.Name, call.Args, resp)
				r.mu.Lock()
				r.snap.Calls = append(r.snap.Calls, recorded)
				r.mu.Unlock()
				return resp
			},
		}
	}
	return out
}

// Snapshot returns what has been recorded so far, with definitions sorted by
// name so repeated recordings diff cleanly.
func (r *Recorder[Resp]) Snapshot() *Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := &Snapshot{Calls: slices.Clone(r.snap.Calls)}
	for _, name := range slices.Sorted(maps.Keys(r.defs)) {
		def := r.defs[name]
		s.Definitions = append(s.Definitions, def)
		if def.LogPolicy != nil {
			if s.LogPolicies == nil {
				s.LogPolicies = map[string][]string{}
			}
			// A non-nil slice keeps a maximally strict empty policy distinct
			// from no policy once saved.
			s.LogPolicies[name] = append([]string{}, def.LogPolicy.Loggable...)
		}
	}
	return s
}

// PlayerOption configures a Player.
type PlayerOption func(*playerConfig)

type playerConfig struct {
	live     map[string]struct{}
	optional map[string]map[string]struct{}
}

// Live serves the named tools from the live tool set instead of the snapshot,
// for tools whose data comes with the case, such as its query rows. A live
// tool is served unchanged, so it records itself on the trace exactly as it
// does in a live run.
func Live(names ...string) PlayerOption {
	return func(c *playerConfig) {
		for _, n := range names {
			c.live[n] = struct{}{}
		}
	}
}

// OptionalArgs names arguments of tool that a model may set or omit without
// changing what the call returns, typically ones with a default such as a
// search root. A recorded call that differs from a replayed one only in these
// arguments (or in size arguments such as limit) still answers it, flagged as
// approximate.
func OptionalArgs(tool string, args ...string) PlayerOption {
	return func(c *playerConfig) {
		if c.optional[tool] == nil {
			c.optional[tool] = map[string]struct{}{}
		}
		for _, a := range args {
			c.optional[tool][a] = struct{}{}
		}
	}
}

// Player serves a snapshot's recorded responses in place of live tools. A
// Player is safe for concurrent use by multiple goroutines.
type Player[Resp any] struct {
	snap *Snapshot
	cfg  playerConfig

	mu     sync.Mutex
	used   []bool
	misses []Call
}

// NewPlayer returns a Player for snap.
func NewPlayer[Resp any](snap *Snapshot, opts ...PlayerOption) *Player[Resp] {
	p := &Player[Resp]{
		snap: snap,
		cfg:  playerConfig{live: map[string]struct{}{}, optional: map[string]map[string]struct{}{}},
		used: make([]bool, len(snap.Calls)),
	}
	for _, opt := range opts {
		opt(&p.cfg)
	}
	return p
}

// Tools returns the snapshot's tools, plus the live tools named by Live; its
// signature matches Recorder.Wrap so either can stand in for the other. Every
// handler records the call on the trace, as a live handler would, so scorers
// that count tool calls see replayed calls too; a recorded response with an
// "error" string is recorded as a failed call. Live tools are returned
// unchanged. A Live tool missing from live, or a recorded tool the snapshot
// has no definition for, is left out and listed by Misses.
func (p *Player[Resp]) Tools(live map[string]toolcall.Tool[Resp]) map[string]toolcall.Tool[Resp] {
	out := make(map[string]toolcall.Tool[Resp], len(p.snap.Definitions)+len(p.cfg.live))
	for _, def := range p.snap.Definitions {
		if _, ok := p.cfg.live[def.Name]; ok {
			continue
		}
		if loggable, ok := p.snap.LogPolicies[def.Name]; ok {
			def.LogPolicy = toolcall.NewArgLogPolicy(loggable...)
		}
		out[def.Name] = toolcall.Tool[Resp]{
			Def: def,
			Handler: func(_ context.Context, call toolcall.ToolCall, trace *agenttrace.Trace[Resp], _ *Resp) map[string]any {
				tc := trace.StartToolCall(call.ID, call.Name, call.Args)
				resp, marker := p.response(call.Name, callArgs(call.Args))
				// The marker goes on the trace for CoverageEval, not to the model,
				// which sees what the live tool would have returned.
				traced, err := resp, errorOf(resp)
				if marker != "" {
					traced = maps.Clone(resp)
					traced[marker] = true
				}
				if marker == missMarker {
					// A miss is a fixture gap, not an agent failure.
					err = nil
				}
				tc.Complete(traced, err)
				return resp
			},
		}
	}
	// A recorded tool needs its definition to be offered to the model.
	p.mu.Lock()
	for _, c := range p.snap.Calls {
		_, served := out[c.Tool]
		_, isLive := p.cfg.live[c.Tool]
		if !served && !isLive && !slices.ContainsFunc(p.misses, func(m Call) bool { return m.Tool == c.Tool }) {
			p.misses = append(p.misses, Call{Tool: c.Tool})
		}
	}
	p.mu.Unlock()
	for name := range p.cfg.live {
		t, ok := live[name]
		if !ok {
			p.mu.Lock()
			p.misses = append(p.misses, Call{Tool: name})
			p.mu.Unlock()
			continue
		}
		out[name] = t
	}
	return out
}

// Misses returns the calls the snapshot had no response for, in call order.
// A miss means the agent took a path the recording did not, which is a
// fixture coverage gap rather than an agent error.
func (p *Player[Resp]) Misses() []Call {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.misses)
}

// response returns the recorded response for a call. An exact match (the same
// arguments) wins over any looser one, even if it was already replayed:
// repeated identical calls replay in recorded order, then the last answers
// again. Failing that, a recorded call that differs only in optional or size
// arguments answers, flagged as approximate. An unmatched call is recorded as
// a miss and answered with an error the model can read.
func (p *Player[Resp]) response(tool string, args map[string]any) (resp map[string]any, marker string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if resp, ok := p.find(tool, args, exact); ok {
		return resp, ""
	}
	optional := p.cfg.optional[tool]
	if resp, ok := p.find(tool, args, func(recorded, call map[string]any) bool {
		return approximate(recorded, call, optional)
	}); ok {
		return resp, approxMarker
	}
	p.misses = append(p.misses, Call{Tool: tool, Args: args})
	return map[string]any{
		"error": fmt.Sprintf("no recorded response for this %s call in the replay snapshot", tool),
	}, missMarker
}

// find returns the response of the first unused recorded call to tool whose
// args match, or, once every match is used, the last match again.
func (p *Player[Resp]) find(tool string, args map[string]any, match func(recorded, call map[string]any) bool) (map[string]any, bool) {
	last := -1
	for i, c := range p.snap.Calls {
		if c.Tool != tool || !match(orEmpty(c.Args), args) {
			continue
		}
		if !p.used[i] {
			p.used[i] = true
			return maps.Clone(responseOrEmpty(c.Response)), true
		}
		last = i
	}
	if last >= 0 {
		return maps.Clone(responseOrEmpty(p.snap.Calls[last].Response)), true
	}
	return nil, false
}

// exact reports whether two calls set the same arguments to equal values. An
// offset of 0 is the same as no offset.
func exact(recorded, call map[string]any) bool {
	return jsonEqual(withoutZeroOffset(recorded), withoutZeroOffset(call))
}

// approximate reports whether two calls agree on every argument they both
// set, apart from size arguments, and differ otherwise only in size arguments
// or arguments listed as optional.
// An argument only one call sets that is not optional, such as a filter,
// changes what the call returns, so it blocks the match.
func approximate(recorded, call map[string]any, optional map[string]struct{}) bool {
	r, c := withoutSize(withoutZeroOffset(recorded)), withoutSize(withoutZeroOffset(call))
	for k, rv := range r {
		cv, ok := c[k]
		if !ok {
			if _, opt := optional[k]; !opt {
				return false
			}
			continue
		}
		if !jsonEqual(rv, cv) {
			return false
		}
	}
	for k := range c {
		if _, ok := r[k]; ok {
			continue
		}
		if _, opt := optional[k]; !opt {
			return false
		}
	}
	return true
}

// CoverageEval grades the fraction of a run's replayed tool calls the
// snapshot answered, skipping the named tools (those an eval serves Live). A
// low score means the agent took paths the recording did not, so the case's
// other scores rest on made-up "not recorded" responses; record more runs of
// the case. Approximate answers count as covered and are reported. A run with
// no replayed calls is not graded.
func CoverageEval[T any](skip ...string) evals.ObservableTraceCallback[T] {
	return func(o evals.Observer, trace *agenttrace.Trace[T]) {
		total, missed, approx := 0, 0, 0
		for _, tc := range trace.ToolCalls {
			if slices.Contains(skip, tc.Name) {
				continue
			}
			resp, ok := tc.Result.(map[string]any)
			if !ok {
				continue
			}
			total++
			switch {
			case resp[missMarker] == true:
				missed++
			case resp[approxMarker] == true:
				approx++
			}
		}
		if total == 0 {
			return
		}
		o.Grade(float64(total-missed)/float64(total),
			fmt.Sprintf("%d of %d tool calls replayed from the snapshot (%d approximately)", total-missed, total, approx))
	}
}

// callArgs returns args without the per-run reasoning argument.
func callArgs(args map[string]any) map[string]any {
	out := make(map[string]any, len(args))
	for k, v := range args {
		if k != reasoningArg {
			out[k] = v
		}
	}
	return out
}

func withoutSize(args map[string]any) map[string]any {
	out := make(map[string]any, len(args))
	for k, v := range args {
		if _, size := sizeArgs[k]; !size {
			out[k] = v
		}
	}
	return out
}

// jsonEqual compares values by their JSON form, so numeric widening between
// JSON and YAML (float64 against int) does not defeat a match.
func jsonEqual(a, b any) bool {
	ja, errA := json.Marshal(normalizeValue(a))
	jb, errB := json.Marshal(normalizeValue(b))
	return errA == nil && errB == nil && string(ja) == string(jb)
}

// normalize converts a handler response to the plain JSON value the model
// receives, so structs and typed slices record as maps and lists.
func normalize(resp map[string]any) map[string]any {
	if resp == nil {
		return nil
	}
	out, ok := normalizeValue(resp).(map[string]any)
	if !ok {
		return map[string]any{"error": "response is not a JSON object"}
	}
	return out
}

func normalizeValue(v any) any {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		return fmt.Sprintf("%v", v)
	}
	return out
}

func orEmpty(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

func responseOrEmpty(r map[string]any) map[string]any {
	if r == nil {
		return map[string]any{}
	}
	return r
}

// withoutZeroOffset drops an offset of 0, the default start of a read.
func withoutZeroOffset(args map[string]any) map[string]any {
	if v, ok := args["offset"]; !ok || !jsonEqual(v, 0) {
		return args
	}
	out := maps.Clone(args)
	delete(out, "offset")
	return out
}

// errorOf returns the error a recorded tool response reports, so a replayed
// failure lands on the trace as the live one did.
func errorOf(resp map[string]any) error {
	msg, ok := resp["error"].(string)
	if !ok {
		return nil
	}
	return errors.New(msg)
}
