/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package googleexecutor_test

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/checkpoint"
	"chainguard.dev/driftlessaf/agents/executor/googleexecutor"
	"chainguard.dev/driftlessaf/agents/executor/internal/execshared"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"github.com/google/go-cmp/cmp"
)

// tracedContext returns a context whose traces land in the returned tracer.
func tracedContext(t *testing.T) (context.Context, *recordingTracer) {
	t.Helper()
	tracer := &recordingTracer{}
	return agenttrace.WithTracer[errCapResponse](t.Context(), tracer), tracer
}

// onlyTrace returns the one trace tracer recorded.
func onlyTrace(t *testing.T, tracer *recordingTracer) *agenttrace.Trace[errCapResponse] {
	t.Helper()
	if len(tracer.traces) != 1 {
		t.Fatalf("traces: got = %d, want = 1", len(tracer.traces))
	}
	return tracer.traces[0]
}

// wantRecord is the record a trace should carry for a request whose system
// instruction text is text: the variant as given, and the digest of that text.
func wantRecord(text string, variant promptbuilder.Variant) *agenttrace.SystemInstructions {
	return &agenttrace.SystemInstructions{
		Variant: string(variant),
		Digest:  execshared.SystemInstructionsDigest(text),
	}
}

// TestSystemInstructionsTraceRecord pins that Execute records the variant and
// the digest of the system instruction the request carries, and records
// nothing for a request without system instructions.
func TestSystemInstructionsTraceRecord(t *testing.T) {
	notes := notesByModel(t, promptbuilder.ModelID(gemini4Model))
	for _, tc := range []struct {
		name        string
		opts        []execOption
		wantVariant promptbuilder.Variant
		wantRecord  bool
	}{{
		name:        "a ByModel records its variant",
		opts:        []execOption{googleexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notes)},
		wantVariant: promptbuilder.Variant("notes=" + promptbuilder.ModelID(gemini4Model).String()),
		wantRecord:  true,
	}, {
		name:       "a plain *Prompt records a digest and no variant",
		opts:       []execOption{googleexecutor.WithSystemInstructions[errCapRequest, errCapResponse](promptbuilder.MustNewPrompt("Fixed rules."))},
		wantRecord: true,
	}, {
		name:       "appended text alone records a digest",
		opts:       []execOption{googleexecutor.WithAppendedSystemInstructions[errCapRequest, errCapResponse](promptbuilder.MustNewPrompt("closing contract"))},
		wantRecord: true,
	}, {
		name: "no system instructions record nothing",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			url, rec := scriptedServer(t, nil, submitTurnJSON)
			exec, err := googleexecutor.New[errCapRequest, errCapResponse](newTestClient(t, url), promptbuilder.MustNewPrompt("go"), append([]execOption{
				googleexecutor.WithModel[errCapRequest, errCapResponse](gemini4Model),
				googleexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
				googleexecutor.WithoutCacheControl[errCapRequest, errCapResponse](),
				googleexecutor.WithSubmitResultProvider[errCapRequest, errCapResponse](acceptingSubmit),
			}, tc.opts...)...)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			ctx, tracer := tracedContext(t)
			if _, err := exec.Execute(ctx, errCapRequest{}, nil); err != nil {
				t.Fatalf("Execute: %v", err)
			}

			if got, want := rec.count(), 1; got != want {
				t.Fatalf("requests: got = %d, want = %d", got, want)
			}
			var want *agenttrace.SystemInstructions
			if tc.wantRecord {
				want = wantRecord(systemInstructionText(t, rec.all()[0]), tc.wantVariant)
			}
			if diff := cmp.Diff(want, onlyTrace(t, tracer).SystemInstructions); diff != "" {
				t.Errorf("SystemInstructions (-want, +got):\n%s", diff)
			}
		})
	}
}

// TestSystemInstructionsTraceFromTheContextCache pins that a run whose system
// instruction travels in a context cache records the digest of the cached
// text.
func TestSystemInstructionsTraceFromTheContextCache(t *testing.T) {
	notes := notesByModel(t, promptbuilder.ModelID(gemini3Model))
	url, creates := cacheRecordingServer(t)
	exec, err := googleexecutor.New[errCapRequest, errCapResponse](newTestClient(t, url), promptbuilder.MustNewPrompt("go"),
		googleexecutor.WithModel[errCapRequest, errCapResponse](gemini3Model),
		googleexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
		googleexecutor.WithSubmitResultProvider[errCapRequest, errCapResponse](acceptingSubmit),
		googleexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notes),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, tracer := tracedContext(t)
	if _, err := exec.Execute(ctx, errCapRequest{}, nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	bodies := creates()
	if len(bodies) != 1 {
		t.Fatalf("cache creates: got = %d, want = 1", len(bodies))
	}
	want := wantRecord(systemInstructionText(t, bodies[0]), promptbuilder.Variant("notes="+promptbuilder.ModelID(gemini3Model).String()))
	if diff := cmp.Diff(want, onlyTrace(t, tracer).SystemInstructions); diff != "" {
		t.Errorf("SystemInstructions (-want, +got):\n%s", diff)
	}
}

// TestSystemInstructionsTraceDigestFollowsTheVariant pins that executors whose
// models resolve different overlays record different digests.
func TestSystemInstructionsTraceDigestFollowsTheVariant(t *testing.T) {
	notes := notesByModel(t, promptbuilder.ModelID(gemini4Model))
	digests := map[string]string{}
	for _, m := range []string{gemini4Model, gemini3Model} {
		url, _ := scriptedServer(t, nil, submitTurnJSON)
		exec, err := googleexecutor.New[errCapRequest, errCapResponse](newTestClient(t, url), promptbuilder.MustNewPrompt("go"),
			googleexecutor.WithModel[errCapRequest, errCapResponse](m),
			googleexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
			googleexecutor.WithoutCacheControl[errCapRequest, errCapResponse](),
			googleexecutor.WithSubmitResultProvider[errCapRequest, errCapResponse](acceptingSubmit),
			googleexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notes),
		)
		if err != nil {
			t.Fatalf("New(%s): %v", m, err)
		}
		ctx, tracer := tracedContext(t)
		if _, err := exec.Execute(ctx, errCapRequest{}, nil); err != nil {
			t.Fatalf("Execute(%s): %v", m, err)
		}
		si := onlyTrace(t, tracer).SystemInstructions
		if si == nil {
			t.Fatalf("%s: no SystemInstructions record", m)
		}
		digests[m] = si.Digest
	}
	if digests[gemini4Model] == digests[gemini3Model] {
		t.Errorf("Digest: got %q for both variants, want two digests", digests[gemini4Model])
	}
}

// TestSystemInstructionsTraceOnEveryRun pins that each path that starts a
// trace records the same system instructions: the parked Execute, and the
// Resume or ResumeWithResults that picks it up.
func TestSystemInstructionsTraceOnEveryRun(t *testing.T) {
	notes := notesByModel(t, promptbuilder.ModelID(gemini4Model))
	want := &agenttrace.SystemInstructions{
		Variant: "notes=" + promptbuilder.ModelID(gemini4Model).String(),
		Digest:  execshared.SystemInstructionsDigest("Fixed rules.\nnotes for " + gemini4Model),
	}
	for _, tc := range []struct {
		name   string
		resume func(ctx context.Context, exec suspendExecutor, env checkpoint.Envelope, answers map[string]string) error
	}{{
		name: "Resume",
		resume: func(ctx context.Context, exec suspendExecutor, env checkpoint.Envelope, answers map[string]string) error {
			_, err := exec.Resume(ctx, env, answers, lookupTools(new(int), &sync.Mutex{}))
			return err
		},
	}, {
		name: "ResumeWithResults",
		resume: func(ctx context.Context, exec suspendExecutor, env checkpoint.Envelope, answers map[string]string) error {
			_, err := exec.ResumeWithResults(ctx, env, answers, lookupTools(new(int), &sync.Mutex{}))
			return err
		},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			url, _ := scriptedServer(t, nil, parkTurnJSON, submitTurnJSON)
			exec := newSuspendExecutor(t, url,
				googleexecutor.WithModel[errCapRequest, errCapResponse](gemini4Model),
				googleexecutor.WithoutCacheControl[errCapRequest, errCapResponse](),
				googleexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notes),
			)
			firstCtx, first := tracedContext(t)
			_, err := exec.Execute(firstCtx, errCapRequest{}, lookupTools(new(int), &sync.Mutex{}))
			susp, ok := checkpoint.AsSuspension(err)
			if !ok {
				t.Fatalf("Execute: got %v, want a *checkpoint.Suspension", err)
			}
			ctx, second := tracedContext(t)
			if err := tc.resume(ctx, exec, susp.Envelope, map[string]string{"ask#1": "v2"}); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}

			for name, tracer := range map[string]*recordingTracer{"first run": first, tc.name: second} {
				if diff := cmp.Diff(want, onlyTrace(t, tracer).SystemInstructions); diff != "" {
					t.Errorf("%s SystemInstructions (-want, +got):\n%s", name, diff)
				}
			}
		})
	}
}

// killSwitchChildEnv marks the process TestSystemInstructionsTraceKillSwitch
// starts, which reads DRIFTLESSAF_TRACE_SYSTEM_INSTRUCTIONS afresh: the
// executors read it once per process.
const killSwitchChildEnv = "DRIFTLESSAF_TEST_SYSTEM_INSTRUCTIONS_CHILD"

// TestSystemInstructionsTraceKillSwitch pins that
// DRIFTLESSAF_TRACE_SYSTEM_INSTRUCTIONS=false stops the record, and that
// unset or true keeps it. Each case runs in its own test process.
func TestSystemInstructionsTraceKillSwitch(t *testing.T) {
	if want := os.Getenv(killSwitchChildEnv); want != "" {
		systemInstructionsKillSwitchChild(t, want == "record")
		return
	}
	for _, tc := range []struct {
		name  string
		value *string
		want  string
	}{
		{name: "unset", want: "record"},
		{name: "true", value: new("true"), want: "record"},
		{name: "false", value: new("false"), want: "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSystemInstructionsTraceKillSwitch$", "-test.count=1")
			env := []string{killSwitchChildEnv + "=" + tc.want}
			for _, kv := range os.Environ() {
				if !strings.HasPrefix(kv, "DRIFTLESSAF_TRACE_SYSTEM_INSTRUCTIONS=") {
					env = append(env, kv)
				}
			}
			if tc.value != nil {
				env = append(env, "DRIFTLESSAF_TRACE_SYSTEM_INSTRUCTIONS="+*tc.value)
			}
			cmd.Env = env
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("child test: %v\n%s", err, out)
			}
		})
	}
}

// systemInstructionsKillSwitchChild runs one Execute with system instructions
// and checks whether its trace carries the record.
func systemInstructionsKillSwitchChild(t *testing.T, wantRecord bool) {
	url, _ := scriptedServer(t, nil, submitTurnJSON)
	exec, err := googleexecutor.New[errCapRequest, errCapResponse](newTestClient(t, url), promptbuilder.MustNewPrompt("go"),
		googleexecutor.WithModel[errCapRequest, errCapResponse](gemini4Model),
		googleexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
		googleexecutor.WithoutCacheControl[errCapRequest, errCapResponse](),
		googleexecutor.WithSubmitResultProvider[errCapRequest, errCapResponse](acceptingSubmit),
		googleexecutor.WithSystemInstructions[errCapRequest, errCapResponse](promptbuilder.MustNewPrompt("Fixed rules.")),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, tracer := tracedContext(t)
	if _, err := exec.Execute(ctx, errCapRequest{}, nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got := onlyTrace(t, tracer).SystemInstructions != nil; got != wantRecord {
		t.Errorf("SystemInstructions recorded: got = %t, want = %t", got, wantRecord)
	}
}
