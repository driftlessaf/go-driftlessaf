/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package execshared

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/executor/internal/telemetry"
	"chainguard.dev/driftlessaf/agents/metrics"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"github.com/google/go-cmp/cmp"
)

// TestAppendUserPromptSuffix asserts the exact concatenation the executors
// perform on the built user prompt: nil suffix passes the prompt through
// unchanged, a bound suffix is appended with a blank-line separator, and an
// unbuildable suffix (unbound placeholder) surfaces as an error.
func TestAppendUserPromptSuffix(t *testing.T) {
	t.Parallel()

	suffix, err := promptbuilder.NewPrompt("lens suffix body")
	if err != nil {
		t.Fatalf("NewPrompt(suffix) error = %v", err)
	}
	unbuildable, err := promptbuilder.NewPrompt("{{unbound}}")
	if err != nil {
		t.Fatalf("NewPrompt(unbuildable) error = %v", err)
	}

	tests := []struct {
		name    string
		suffix  *promptbuilder.Prompt
		want    string
		wantErr bool
	}{
		{name: "nil suffix passes prompt through", suffix: nil, want: "changeset payload"},
		{name: "suffix appended with blank-line separator", suffix: suffix, want: "changeset payload\n\nlens suffix body"},
		{name: "unbuildable suffix returns error", suffix: unbuildable, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := AppendUserPromptSuffix("changeset payload", tt.suffix)
			if (err != nil) != tt.wantErr {
				t.Fatalf("AppendUserPromptSuffix() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			if got != tt.want {
				t.Errorf("AppendUserPromptSuffix(): got = %q, want = %q", got, tt.want)
			}
		})
	}
}

// TestDefaultResourceLabels pins the environment-derived default behavior the
// executors share: values come from the deployment env vars, unset vars fall
// back to "unknown", and custom labels override defaults on key match while
// extra keys pass through. No t.Parallel: t.Setenv forbids it.
func TestDefaultResourceLabels(t *testing.T) {
	for _, tc := range []struct {
		name    string
		service string
		job     string
		product string
		team    string
		labels  map[string]string
		want    map[string]string
	}{
		{
			name: "all env unset falls back to unknown",
			want: map[string]string{"service_name": "unknown", "product": "unknown", "team": "unknown"},
		},
		{
			name:    "defaults derived from environment",
			service: "skillup-rec",
			product: "agents",
			team:    "dev-platform",
			want:    map[string]string{"service_name": "skillup-rec", "product": "agents", "team": "dev-platform"},
		},
		{
			name: "service name falls back to CLOUD_RUN_JOB",
			job:  "requeue-cron",
			want: map[string]string{"service_name": "requeue-cron", "product": "unknown", "team": "unknown"},
		},
		{
			name:    "custom labels override defaults and add keys",
			service: "skillup-rec",
			product: "agents",
			team:    "dev-platform",
			labels:  map[string]string{"team": "platform", "model": "claude"},
			want:    map[string]string{"service_name": "skillup-rec", "product": "agents", "team": "platform", "model": "claude"},
		},
		{
			name:   "custom labels merge over unknown defaults",
			labels: map[string]string{"product": "agents"},
			want:   map[string]string{"service_name": "unknown", "product": "agents", "team": "unknown"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("K_SERVICE", tc.service)
			t.Setenv("CLOUD_RUN_JOB", tc.job)
			t.Setenv("CHAINGUARD_PRODUCT", tc.product)
			t.Setenv("CHAINGUARD_TEAM", tc.team)

			got := DefaultResourceLabels(tc.labels)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("DefaultResourceLabels() mismatch (-want, +got):\n%s", diff)
			}
		})
	}
}

// TestSubmitPredicate pins the single submit-routing rule the executors
// share: a call routes to the terminal submit tool only when its name is not
// registered as a regular tool, matches the submit tool's name, and a submit
// handler is configured.
func TestSubmitPredicate(t *testing.T) {
	t.Parallel()

	tools := map[string]struct{}{"read_file": {}, "submit_result": {}}
	tests := []struct {
		name             string
		submitToolName   string
		submitConfigured bool
		call             string
		want             bool
	}{
		{name: "submit name unregistered routes to submit", submitToolName: "finish", submitConfigured: true, call: "finish", want: true},
		{name: "registered tool takes precedence over submit name", submitToolName: "submit_result", submitConfigured: true, call: "submit_result", want: false},
		{name: "no submit handler configured", submitToolName: "finish", submitConfigured: false, call: "finish", want: false},
		{name: "unrelated name does not route to submit", submitToolName: "finish", submitConfigured: true, call: "other", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			isSubmit := SubmitPredicate(tools, tt.submitToolName, tt.submitConfigured)
			if got := isSubmit(tt.call); got != tt.want {
				t.Errorf("isSubmit(%q): got = %v, want = %v", tt.call, got, tt.want)
			}
		})
	}
}

// TestDispatchToolCallsHoldsSubmitOutOfPool asserts the submit-quiesce
// contract: every pooled handler finishes before any submit call runs, and
// each run lands in its original slot regardless of dispatch order.
func TestDispatchToolCallsHoldsSubmitOutOfPool(t *testing.T) {
	t.Parallel()

	calls := []string{"submit_result", "read_file", "list_dir", "submit_result"}
	isSubmit := func(call string) bool { return call == "submit_result" }

	var pooled atomic.Int32
	pooledDoneAtSubmit := make([]int32, 0, 2)
	slots := make([]string, len(calls))
	if err := DispatchToolCalls(calls, 4, callName, func(string) bool { return false }, isSubmit, func(i int, call string) {
		slots[i] = call
		if isSubmit(call) {
			pooledDoneAtSubmit = append(pooledDoneAtSubmit, pooled.Load())
			return
		}
		pooled.Add(1)
	}); err != nil {
		t.Fatalf("DispatchToolCalls: %v", err)
	}

	if diff := cmp.Diff(calls, slots); diff != "" {
		t.Errorf("slot order mismatch (-want, +got):\n%s", diff)
	}
	if diff := cmp.Diff([]int32{2, 2}, pooledDoneAtSubmit); diff != "" {
		t.Errorf("pooled handlers finished before each submit run (-want, +got):\n%s", diff)
	}
}

// TestDispatchToolCallsRunsAfterSiblingsBetweenPoolAndSubmit asserts the
// three tiers: afterSiblings calls start only once every pooled call has
// finished, run concurrently with each other, and finish before any held-out
// call runs, wherever the model listed them.
func TestDispatchToolCallsRunsAfterSiblingsBetweenPoolAndSubmit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := []string{"submit_result", "after_a", "pooled", "after_b"}
		after := func(call string) bool { return strings.HasPrefix(call, "after_") }
		held := func(call string) bool { return call == "submit_result" }
		// Each after call waits for the other to start, so after calls run
		// one at a time would block for good, which synctest reports.
		started := map[string]chan struct{}{"after_a": make(chan struct{}), "after_b": make(chan struct{})}
		other := map[string]string{"after_a": "after_b", "after_b": "after_a"}

		var mu sync.Mutex
		var pooledDone bool
		afterDone := 0
		var violations []string
		err := DispatchToolCalls(calls, 4, callName, after, held, func(_ int, call string) {
			if call == "pooled" {
				// The bubble's clock: calls pooled beside it run before
				// the sleep ends.
				time.Sleep(time.Second)
			}
			mu.Lock()
			defer mu.Unlock()
			switch {
			case call == "pooled":
				pooledDone = true
			case after(call):
				if !pooledDone {
					violations = append(violations, call+" started before the pooled call finished")
				}
				close(started[call])
				mu.Unlock()
				<-started[other[call]]
				mu.Lock()
				afterDone++
			case held(call):
				if afterDone != 2 {
					violations = append(violations, fmt.Sprintf("submit ran after %d of 2 after calls", afterDone))
				}
			}
		})
		if err != nil {
			t.Fatalf("DispatchToolCalls: %v", err)
		}
		for _, v := range violations {
			t.Error(v)
		}
	})
}

// TestDispatchToolCallsBoundsConcurrency asserts that no more than the
// configured number of pooled handlers run at once, and that a non-positive
// concurrency clamps to strictly sequential dispatch.
func TestDispatchToolCallsBoundsConcurrency(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name        string
		concurrency int
		wantMax     int
	}{
		{name: "bounded pool", concurrency: 2, wantMax: 2},
		{name: "non-positive clamps to sequential", concurrency: 0, wantMax: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var mu sync.Mutex
			inFlight, maxInFlight := 0, 0
			none := func(int) bool { return false }
			err := DispatchToolCalls(make([]int, 8), tt.concurrency, func(int) string { return "noop" }, none, none, func(int, int) {
				mu.Lock()
				inFlight++
				maxInFlight = max(maxInFlight, inFlight)
				mu.Unlock()

				mu.Lock()
				inFlight--
				mu.Unlock()
			})
			if err != nil {
				t.Fatalf("DispatchToolCalls: %v", err)
			}
			if maxInFlight > tt.wantMax {
				t.Errorf("max in-flight handlers: got = %d, want <= %d", maxInFlight, tt.wantMax)
			}
		})
	}
}

// callName is the tool name of a test call, which is the call itself.
func callName(call string) string { return call }

// TestDispatchToolCallsFailsTheTurnOnAPanic asserts that a call that panics,
// or ends its pool goroutine with runtime.Goexit, comes back as an error
// naming its tool, and that no call starts after it, held-out calls
// included. Calls are named for what they do: "after_" calls declare
// AfterSiblings, "submit_" calls are held out, and a call holding "panic" or
// "exit" panics or exits.
func TestDispatchToolCallsFailsTheTurnOnAPanic(t *testing.T) {
	t.Parallel()

	after := func(call string) bool { return strings.HasPrefix(call, "after_") }
	held := func(call string) bool { return strings.HasPrefix(call, "submit_") }
	for _, tt := range []struct {
		name      string
		calls     []string
		wantRan   []string
		wantErr   string
		wantStack bool
	}{{
		name:      "pooled call panics",
		calls:     []string{"submit_result", "read_a", "read_panic", "read_c", "after_gate"},
		wantRan:   []string{"read_a", "read_panic"},
		wantErr:   `tool "read_panic" panicked: boom`,
		wantStack: true,
	}, {
		name:      "after-siblings call panics",
		calls:     []string{"read_a", "after_panic", "after_gate", "submit_result"},
		wantRan:   []string{"read_a", "after_panic"},
		wantErr:   `tool "after_panic" panicked: boom`,
		wantStack: true,
	}, {
		name:      "held-out call panics",
		calls:     []string{"submit_panic", "read_a", "submit_result"},
		wantRan:   []string{"read_a", "submit_panic"},
		wantErr:   `tool "submit_panic" panicked: boom`,
		wantStack: true,
	}, {
		name:    "pooled call exits its goroutine",
		calls:   []string{"read_a", "read_exit", "read_c", "submit_result"},
		wantRan: []string{"read_a", "read_exit"},
		wantErr: `tool "read_exit" exited its goroutine without returning (runtime.Goexit)`,
	}} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var mu sync.Mutex
			var ran []string
			err := DispatchToolCalls(tt.calls, 1, callName, after, held, func(_ int, call string) {
				mu.Lock()
				ran = append(ran, call)
				mu.Unlock()
				switch {
				case strings.Contains(call, "panic"):
					panic("boom")
				case strings.Contains(call, "exit"):
					runtime.Goexit()
				}
			})
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error: got = %v, want one holding %q", err, tt.wantErr)
			}
			if got := strings.Contains(err.Error(), "runtime/debug.Stack("); got != tt.wantStack {
				t.Errorf("error holds a stack: got = %t, want = %t", got, tt.wantStack)
			}
			if diff := cmp.Diff(tt.wantRan, ran); diff != "" {
				t.Errorf("calls run (-want, +got):\n%s", diff)
			}
		})
	}
}

// TestDispatchToolCallsLetsRunningCallsFinish asserts that a panic stops no
// call that is already running: the slow call beside the one that panics
// finishes, and only the held-out call, which would start after both, is
// skipped.
func TestDispatchToolCallsLetsRunningCallsFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		var slowDone, submitted atomic.Bool
		err := DispatchToolCalls([]string{"slow", "panics", "submit_result"}, 4, callName,
			func(string) bool { return false },
			func(call string) bool { return call == "submit_result" },
			func(_ int, call string) {
				switch call {
				case "slow":
					close(started)
					// The bubble's clock: it advances once the call that
					// panics has returned.
					time.Sleep(time.Second)
					slowDone.Store(true)
				case "panics":
					<-started
					panic("boom")
				default:
					submitted.Store(true)
				}
			})
		if err == nil || !strings.Contains(err.Error(), `tool "panics" panicked: boom`) {
			t.Fatalf("error: got = %v, want the panic of the call named panics", err)
		}
		if !slowDone.Load() {
			t.Error("the slow call did not finish after its sibling panicked")
		}
		if submitted.Load() {
			t.Error("the held-out call ran after a pooled call panicked")
		}
	})
}

// TestDispatchToolCallsReportsEveryPanic asserts that calls panicking
// concurrently are all reported, not only the first.
func TestDispatchToolCallsReportsEveryPanic(t *testing.T) {
	t.Parallel()

	var bothStarted sync.WaitGroup
	bothStarted.Add(2)
	none := func(string) bool { return false }
	err := DispatchToolCalls([]string{"first", "second"}, 2, callName, none, none, func(_ int, call string) {
		bothStarted.Done()
		bothStarted.Wait()
		panic(call)
	})
	for _, want := range []string{`tool "first" panicked: first`, `tool "second" panicked: second`} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error: got = %v, want one holding %q", err, want)
		}
	}
}

// TestGuard asserts that Guard passes run's own result through and turns a
// panic into an error naming the tool, with the panic value and stack.
func TestGuard(t *testing.T) {
	t.Parallel()

	errRun := errors.New("run failed")
	tests := []struct {
		name      string
		run       func() error
		wantIs    error
		wantErr   string
		wantStack bool
	}{{
		name: "a run that succeeds",
		run:  func() error { return nil },
	}, {
		name:    "a run that fails",
		run:     func() error { return errRun },
		wantIs:  errRun,
		wantErr: "run failed",
	}, {
		name:      "a run that panics",
		run:       func() error { panic("boom") },
		wantErr:   `tool "seed" panicked: boom`,
		wantStack: true,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := Guard("seed", tt.run)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Guard: got err = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Guard: got err = %v, want one holding %q", err, tt.wantErr)
			}
			if tt.wantIs != nil && !errors.Is(err, tt.wantIs) {
				t.Errorf("Guard: got err = %v, want it to wrap %v", err, tt.wantIs)
			}
			if got := strings.Contains(err.Error(), "runtime/debug.Stack("); got != tt.wantStack {
				t.Errorf("Guard: stack in error = %t, want %t", got, tt.wantStack)
			}
		})
	}
}

// TestGateSubmissionRejectionKinds pins the trace-record kinds GateSubmission
// produces: a validator-findings rejection returns the findings to the model
// and records a recoverable tool call (the model corrects and resubmits),
// while a validator error aborts the run and records a genuine failure.
func TestGateSubmissionRejectionKinds(t *testing.T) {
	type reviewResult struct {
		Verdict string `json:"verdict"`
	}
	rec := telemetry.NewRecorder(metrics.NewGenAI("test"), "model", "", "provider", nil, nil)
	outcome := toolcall.SubmitOutcome[reviewResult]{
		Accepted:   true,
		Response:   reviewResult{Verdict: "pass"},
		Reasoning:  "all checks passed",
		ToolResult: map[string]any{"success": true},
	}

	t.Run("validator findings record a recoverable rejection", func(t *testing.T) {
		ctx := t.Context()
		trace, _ := agenttrace.StartTrace[reviewResult](ctx, "prompt")
		findingsValidator := func(context.Context, reviewResult, string) ([]callbacks.Finding, error) {
			return []callbacks.Finding{{Details: "verdict lacks evidence"}}, nil
		}

		var result reviewResult
		toolResult, committed, err := GateSubmission(ctx, outcome, trace, "call-1", "submit_result",
			map[string]any{"verdict": "pass"},
			[]callbacks.ResultValidator[reviewResult]{findingsValidator}, rec, "submit_result", &result)
		if err != nil {
			t.Fatalf("GateSubmission() error = %v, want = nil (findings reject, they do not abort)", err)
		}
		if committed {
			t.Errorf("committed: got = true, want = false")
		}
		if toolResult == nil {
			t.Errorf("tool result: got = nil, want = rejection payload for the model")
		}
		if len(trace.ToolCalls) != 1 {
			t.Fatalf("tool calls length: got = %d, want = 1", len(trace.ToolCalls))
		}
		if tc := trace.ToolCalls[0]; tc.Error == nil || !tc.Recoverable {
			t.Errorf("tool call record: got = {error: %v, recoverable: %t}, want = rejection error with recoverable = true", tc.Error, tc.Recoverable)
		}
	})

	t.Run("accepted submission records a terminal call", func(t *testing.T) {
		ctx := t.Context()
		trace, _ := agenttrace.StartTrace[reviewResult](ctx, "prompt")

		var result reviewResult
		_, committed, err := GateSubmission(ctx, outcome, trace, "call-1", "submit_result",
			map[string]any{"verdict": "pass"}, nil, rec, "submit_result", &result)
		if err != nil {
			t.Fatalf("GateSubmission() error = %v, want = nil", err)
		}
		if !committed {
			t.Errorf("committed: got = false, want = true")
		}
		if len(trace.ToolCalls) != 1 {
			t.Fatalf("tool calls length: got = %d, want = 1", len(trace.ToolCalls))
		}
		// Terminal, not merely error-free: consumers counting successful work
		// (the no-errors eval scorer) must not read the commit as work done.
		if tc := trace.ToolCalls[0]; tc.Error != nil || !tc.Terminal {
			t.Errorf("tool call record: got = {error: %v, terminal: %t}, want = no error with terminal = true", tc.Error, tc.Terminal)
		}
	})

	t.Run("validator error records a genuine failure", func(t *testing.T) {
		ctx := t.Context()
		trace, _ := agenttrace.StartTrace[reviewResult](ctx, "prompt")
		errValidator := func(context.Context, reviewResult, string) ([]callbacks.Finding, error) {
			return nil, errors.New("validator infrastructure down")
		}

		var result reviewResult
		_, committed, err := GateSubmission(ctx, outcome, trace, "call-1", "submit_result",
			map[string]any{"verdict": "pass"},
			[]callbacks.ResultValidator[reviewResult]{errValidator}, rec, "submit_result", &result)
		if err == nil {
			t.Fatalf("GateSubmission() error = nil, want = validator error (aborts the run)")
		}
		if committed {
			t.Errorf("committed: got = true, want = false")
		}
		if len(trace.ToolCalls) != 1 {
			t.Fatalf("tool calls length: got = %d, want = 1", len(trace.ToolCalls))
		}
		if tc := trace.ToolCalls[0]; tc.Error == nil || tc.Recoverable {
			t.Errorf("tool call record: got = {error: %v, recoverable: %t}, want = terminal error with recoverable = false", tc.Error, tc.Recoverable)
		}
	})
}

// TestRejectedBy asserts each distinct check is named with its finding count,
// in the order the validators raised them. The fixture is deliberately not
// alphabetical, so a sort would fail it.
func TestRejectedBy(t *testing.T) {
	t.Parallel()

	got := rejectedBy([]callbacks.Finding{
		{Identifier: "line-accounting", Details: `release line "17.0" is declared affected but no submitted range covers it`},
		{Identifier: "below-floor-line", Details: `release 17.0.5 orders BELOW this target's floor`},
		{Identifier: "line-accounting", Details: `release line "18.0" is declared affected but no submitted range covers it`},
	})
	want := []string{`"line-accounting" x2`, `"below-floor-line" x1`}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("rejectedBy mismatch (-want, +got):\n%s", diff)
	}
}

// TestRejectedByCarriesNoDetails pins the property that keeps this line safe:
// Details can quote the source under review, so it must never reach the log.
func TestRejectedByCarriesNoDetails(t *testing.T) {
	t.Parallel()

	const secret = "apiKey := \"private-source-fragment\""
	entries := rejectedBy([]callbacks.Finding{
		{Identifier: "gostandards:internal/auth/token.go:88", Details: secret},
	})
	if len(entries) != 1 {
		t.Fatalf("entries: got = %d, want = 1 (the assertion below is vacuous otherwise)", len(entries))
	}
	if strings.Contains(entries[0], secret) {
		t.Errorf("rejectedBy leaked Details into the log line: %q", entries[0])
	}
}

// TestRejectedByCapsTheList asserts the list is bounded and the elision reports
// both counts. The fixture is non-uniform because the elided check is often the
// one carrying the most findings.
func TestRejectedByCapsTheList(t *testing.T) {
	t.Parallel()

	findings := make([]callbacks.Finding, 0, maxRejectedBy+500)
	for i := range maxRejectedBy {
		findings = append(findings, callbacks.Finding{Identifier: fmt.Sprintf("lint:file%d.go:1", i)})
	}
	for range 500 {
		findings = append(findings, callbacks.Finding{Identifier: "go-vet:internal/run.go:12"})
	}

	got := rejectedBy(findings)
	if len(got) != maxRejectedBy+1 {
		t.Fatalf("entries: got = %d, want = %d", len(got), maxRejectedBy+1)
	}
	if want := "and 1 more check(s), 500 finding(s)"; got[len(got)-1] != want {
		t.Errorf("elision: got = %q, want = %q", got[len(got)-1], want)
	}
}

// TestRejectedByQuotesTheIdentifier asserts a degenerate identifier stays
// legible. A reviewer gate builds rule:path:line without checking the path is
// non-empty, so ":" is reachable from a third-party analyzer.
func TestRejectedByQuotesTheIdentifier(t *testing.T) {
	t.Parallel()

	got := rejectedBy([]callbacks.Finding{{Identifier: ""}, {Identifier: ":"}, {Identifier: ":"}})
	want := []string{`"" x1`, `":" x2`}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("rejectedBy mismatch (-want, +got):\n%s", diff)
	}
}

// TestRejectedByTruncatesALongIdentifier bounds one entry while keeping the end
// of a rule:path:line identifier, where the line number is. Head-only
// truncation renders two findings in the same long-path file identically.
func TestRejectedByTruncatesALongIdentifier(t *testing.T) {
	t.Parallel()

	id := "rule:" + strings.Repeat("a", 200) + ":412"
	head := "rule:" + strings.Repeat("a", 75)
	tail := strings.Repeat("a", 36) + ":412"

	got := rejectedBy([]callbacks.Finding{{Identifier: id}})
	want := []string{fmt.Sprintf("%q x1", head+"…"+tail)}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("rejectedBy mismatch (-want, +got):\n%s", diff)
	}
}

// TestTruncatedKeepsRuneBoundaries asserts a multi-byte identifier truncates
// without splitting a character, so %q renders no escape.
func TestTruncatedKeepsRuneBoundaries(t *testing.T) {
	t.Parallel()

	want := strings.Repeat("é", maxIdentifierRunes-identifierTailRunes) + "…" + strings.Repeat("é", identifierTailRunes)
	if got := truncated(strings.Repeat("é", 300)); got != want {
		t.Errorf("truncated(): got = %q, want = %q", got, want)
	}
}

// TestTruncatedLeavesAShortIdentifier asserts the common case is untouched.
func TestTruncatedLeavesAShortIdentifier(t *testing.T) {
	t.Parallel()

	const id = "below-floor-line"
	if got := truncated(id); got != id {
		t.Errorf("truncated(%q): got = %q, want unchanged", id, got)
	}
}

// TestRejectedByWithoutFindings asserts no findings render as no entries rather
// than one empty string, so the field is absent-shaped with nothing to report.
func TestRejectedByWithoutFindings(t *testing.T) {
	t.Parallel()

	if got := rejectedBy(nil); len(got) != 0 {
		t.Errorf("rejectedBy(nil): got = %v, want = no entries", got)
	}
}
