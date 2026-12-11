/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package claudeexecutor_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/checkpoint"
	"chainguard.dev/driftlessaf/agents/executor/claudeexecutor"
	"chainguard.dev/driftlessaf/agents/executor/internal/execshared"
	"chainguard.dev/driftlessaf/agents/model"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/toolcall/claudetool"
	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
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
// text is text: variant and fallback as given, and the digest of that text.
func wantRecord(text string, variant, fallback promptbuilder.Variant) *agenttrace.SystemInstructions {
	return &agenttrace.SystemInstructions{
		Variant:         string(variant),
		Digest:          execshared.SystemInstructionsDigest(text),
		FallbackVariant: string(fallback),
	}
}

// TestSystemInstructionsTraceRecord pins that Execute records the variant and
// the digest of the system text the request carries, and records nothing for
// a request without system instructions.
func TestSystemInstructionsTraceRecord(t *testing.T) {
	notes := notesByModel(t, promptbuilder.ModelID(configuredModel))
	for _, tc := range []struct {
		name        string
		opts        []execOption
		wantVariant promptbuilder.Variant
		wantRecord  bool
	}{{
		name:        "a ByModel records its variant",
		opts:        []execOption{claudeexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notes)},
		wantVariant: promptbuilder.Variant("notes=" + promptbuilder.ModelID(configuredModel).String()),
		wantRecord:  true,
	}, {
		name:       "a plain *Prompt records a digest and no variant",
		opts:       []execOption{claudeexecutor.WithSystemInstructions[errCapRequest, errCapResponse](promptbuilder.MustNewPrompt("Fixed rules."))},
		wantRecord: true,
	}, {
		name:       "appended text alone records a digest",
		opts:       []execOption{claudeexecutor.WithAppendedSystemInstructions[errCapRequest, errCapResponse](promptbuilder.MustNewPrompt("closing contract"))},
		wantRecord: true,
	}, {
		name: "no system instructions record nothing",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			client, requests := newExecTestClient(t, func(int) []string { return answerTurn })
			exec, err := claudeexecutor.New[errCapRequest, errCapResponse](client, promptbuilder.MustNewPrompt("go"), append([]execOption{
				claudeexecutor.WithModel[errCapRequest, errCapResponse](configuredModel),
				claudeexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
			}, tc.opts...)...)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			ctx, tracer := tracedContext(t)
			if _, err := exec.Execute(ctx, errCapRequest{}, nil); err != nil {
				t.Fatalf("Execute: %v", err)
			}

			reqs := requests()
			if len(reqs) != 1 {
				t.Fatalf("requests: got = %d, want = 1", len(reqs))
			}
			var want *agenttrace.SystemInstructions
			if tc.wantRecord {
				want = wantRecord(systemText(t, reqs[0]), tc.wantVariant, "")
			}
			if diff := cmp.Diff(want, onlyTrace(t, tracer).SystemInstructions); diff != "" {
				t.Errorf("SystemInstructions (-want, +got):\n%s", diff)
			}
		})
	}
}

// TestSystemInstructionsTraceDigestFollowsTheVariant pins that executors whose
// models resolve different overlays record different digests.
func TestSystemInstructionsTraceDigestFollowsTheVariant(t *testing.T) {
	notes := notesByModel(t, promptbuilder.ModelID(configuredModel))
	digests := map[string]string{}
	for _, m := range []string{configuredModel, fallbackModel} {
		client, _ := newExecTestClient(t, func(int) []string { return answerTurn })
		exec, err := claudeexecutor.New[errCapRequest, errCapResponse](client, promptbuilder.MustNewPrompt("go"),
			claudeexecutor.WithModel[errCapRequest, errCapResponse](m),
			claudeexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
			claudeexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notes),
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
	if digests[configuredModel] == digests[fallbackModel] {
		t.Errorf("Digest: got %q for both variants, want two digests", digests[configuredModel])
	}
}

// TestSystemInstructionsTraceFallbackVariant pins that a trace records the
// refusal fallback's variant only when it differs from the configured
// model's.
func TestSystemInstructionsTraceFallbackVariant(t *testing.T) {
	for _, tc := range []struct {
		name         string
		sel          promptbuilder.Selector
		wantFallback promptbuilder.Variant
	}{{
		name: "a profile overlay both models share records none",
		sel:  promptbuilder.Profile(model.PromptProfileClaude55),
	}, {
		name:         "an overlay for the configured model only records the fallback's",
		sel:          promptbuilder.ModelID(configuredModel),
		wantFallback: "notes=default",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			client, requests := newExecTestClient(t, func(int) []string { return answerTurn })
			fallbackClient, _ := newExecTestClient(t, func(int) []string { return answerTurn })
			exec, err := claudeexecutor.New[errCapRequest, errCapResponse](client, promptbuilder.MustNewPrompt("go"),
				claudeexecutor.WithModel[errCapRequest, errCapResponse](configuredModel),
				claudeexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
				claudeexecutor.WithRefusalFallback[errCapRequest, errCapResponse](claudeexecutor.RefusalFallback{
					Messages:        fallbackClient.Messages,
					ProviderModelID: fallbackModel,
				}),
				claudeexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notesByModel(t, tc.sel)),
			)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			ctx, tracer := tracedContext(t)
			if _, err := exec.Execute(ctx, errCapRequest{}, nil); err != nil {
				t.Fatalf("Execute: %v", err)
			}

			want := wantRecord(systemText(t, requests()[0]), promptbuilder.Variant("notes="+tc.sel.String()), tc.wantFallback)
			if diff := cmp.Diff(want, onlyTrace(t, tracer).SystemInstructions); diff != "" {
				t.Errorf("SystemInstructions (-want, +got):\n%s", diff)
			}
		})
	}
}

// TestSystemInstructionsTraceOnEveryRun pins that each path that starts a
// trace records the same system instructions: the parked or exhausted
// Execute, and the Resume, ResumeWithResults or Continue that picks it up.
// The overlay names the configured model only, so the refusal fallback's
// variant differs, and the trace and the second run's log line carry it too.
func TestSystemInstructionsTraceOnEveryRun(t *testing.T) {
	notes := notesByModel(t, promptbuilder.ModelID(configuredModel))
	want := &agenttrace.SystemInstructions{
		Variant:         "notes=" + promptbuilder.ModelID(configuredModel).String(),
		Digest:          execshared.SystemInstructionsDigest("Fixed rules.\nnotes for " + configuredModel),
		FallbackVariant: "notes=default",
	}
	withFallback := func(t *testing.T) claudeexecutor.Option[errCapRequest, errCapResponse] {
		t.Helper()
		fallbackClient, _ := newExecTestClient(t, func(int) []string { return answerTurn })
		return claudeexecutor.WithRefusalFallback[errCapRequest, errCapResponse](claudeexecutor.RefusalFallback{
			Messages:        fallbackClient.Messages,
			ProviderModelID: fallbackModel,
		})
	}
	resumeServer := func(t *testing.T) anthropic.Client {
		t.Helper()
		srv := newValidatingAnthropicServer(t, func(_ int, body []byte) []string {
			if strings.Contains(string(body), "toolu_ask") {
				return answerTurn
			}
			return wrapTurn("msg_ask", toolUseBlockSSE(t, 0, "toolu_ask", askAFriendToolName, map[string]any{"question": "ship it?"})...)
		})
		return anthropic.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))
	}
	park := func(t *testing.T) (claudeexecutor.Interface[errCapRequest, errCapResponse], checkpoint.Envelope, *recordingTracer) {
		t.Helper()
		exec, err := claudeexecutor.New[errCapRequest, errCapResponse](resumeServer(t), promptbuilder.MustNewPrompt("go"),
			claudeexecutor.WithModel[errCapRequest, errCapResponse](configuredModel),
			claudeexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
			claudeexecutor.WithSuspendTool[errCapRequest, errCapResponse](askAFriendProvider()),
			claudeexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notes),
			withFallback(t),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ctx, tracer := tracedContext(t)
		_, err = exec.Execute(ctx, errCapRequest{}, execTools{})
		susp, ok := checkpoint.AsSuspension(err)
		if !ok {
			t.Fatalf("Execute: got %v, want a *checkpoint.Suspension", err)
		}
		return exec, susp.Envelope, tracer
	}

	for _, tc := range []struct {
		name    string
		startLn string // the log line that starts the second run
		run     func(t *testing.T, ctx context.Context) (first *recordingTracer)
	}{{
		name:    "Resume",
		startLn: "Resuming suspended Claude agent execution",
		run: func(t *testing.T, ctx context.Context) *recordingTracer {
			exec, env, first := park(t)
			resumer := exec.(claudeexecutor.Resumer[errCapRequest, errCapResponse])
			if _, err := resumer.Resume(ctx, env, map[string]string{"toolu_ask": "yes"}, execTools{}); err != nil {
				t.Fatalf("Resume: %v", err)
			}
			return first
		},
	}, {
		name:    "ResumeWithResults",
		startLn: "Resuming suspended Claude agent execution",
		run: func(t *testing.T, ctx context.Context) *recordingTracer {
			exec, env, first := park(t)
			resumer := exec.(claudeexecutor.ResultResumer[errCapRequest, errCapResponse])
			if _, err := resumer.ResumeWithResults(ctx, env, map[string]string{"toolu_ask": "yes"}, execTools{}); err != nil {
				t.Fatalf("ResumeWithResults: %v", err)
			}
			return first
		},
	}, {
		name:    "Continue",
		startLn: "Continuing turn-exhausted Claude agent execution",
		run: func(t *testing.T, ctx context.Context) *recordingTracer {
			srv := newContinueServer(t, exhaustedTurns+1)
			withNotes := claudeexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notes)
			model := claudeexecutor.WithModel[errCapRequest, errCapResponse](configuredModel)
			firstCtx, first := tracedContext(t)
			_, err := srv.executor(t, exhaustedTurns, model, withNotes, withFallback(t)).Execute(firstCtx, errCapRequest{}, map[string]claudetool.Metadata[errCapResponse]{})
			env := *exhaustedContinuation(t, err, exhaustedTurns)
			if _, err := continuer(t, srv.executor(t, 10, model, withNotes, withFallback(t))).Continue(ctx, env, map[string]claudetool.Metadata[errCapResponse]{}); err != nil {
				t.Fatalf("Continue: %v", err)
			}
			return first
		},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			second := &recordingTracer{}
			first := tc.run(t, agenttrace.WithTracer[errCapResponse](clogJSON(t, &logs), second))
			for name, tracer := range map[string]*recordingTracer{"first run": first, tc.name: second} {
				if diff := cmp.Diff(want, onlyTrace(t, tracer).SystemInstructions); diff != "" {
					t.Errorf("%s SystemInstructions (-want, +got):\n%s", name, diff)
				}
			}
			line := logLine(t, &logs, tc.startLn)
			if diff := cmp.Diff([]any{want.Variant, want.FallbackVariant}, []any{line["variant"], line["fallback_variant"]}); diff != "" {
				t.Errorf("%q variant, fallback_variant (-want, +got):\n%s", tc.startLn, diff)
			}
		})
	}
}

// logLine returns the fields of the JSON log line msg, failing the test when
// no such line was logged.
func logLine(t *testing.T, logs *bytes.Buffer, msg string) map[string]any {
	t.Helper()
	for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decoding log line %q: %v", line, err)
		}
		if rec["msg"] == msg {
			return rec
		}
	}
	t.Fatalf("no %q log line", msg)
	return nil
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
	client, _ := newExecTestClient(t, func(int) []string { return answerTurn })
	exec, err := claudeexecutor.New[errCapRequest, errCapResponse](client, promptbuilder.MustNewPrompt("go"),
		claudeexecutor.WithModel[errCapRequest, errCapResponse](configuredModel),
		claudeexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
		claudeexecutor.WithSystemInstructions[errCapRequest, errCapResponse](promptbuilder.MustNewPrompt("Fixed rules.")),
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
