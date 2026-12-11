/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package chatcompletionexecutor_test

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/executor/internal/execshared"
	"chainguard.dev/driftlessaf/agents/executor/openai/chatcompletionexecutor"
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

// onlySystemMessage returns the one system message of a request body.
func onlySystemMessage(t *testing.T, body []byte) string {
	t.Helper()
	system := systemMessages(t, body)
	if len(system) != 1 {
		t.Fatalf("system messages: got = %d, want = 1", len(system))
	}
	return system[0]
}

// TestSystemInstructionsTraceRecord pins that Execute records the variant and
// the digest of the system message the request carries, and records nothing
// for a request without system instructions.
func TestSystemInstructionsTraceRecord(t *testing.T) {
	t.Parallel()
	notes := notesByModel(t, promptbuilder.ModelID(configuredModel))
	for _, tc := range []struct {
		name        string
		opts        []sysOption
		wantVariant promptbuilder.Variant
		wantRecord  bool
	}{{
		name: "a ByModel records its variant",
		opts: []sysOption{
			attributedTo(configuredModel),
			chatcompletionexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notes),
		},
		wantVariant: promptbuilder.Variant("notes=" + promptbuilder.ModelID(configuredModel).String()),
		wantRecord:  true,
	}, {
		name: "a plain *Prompt records a digest and no variant",
		opts: []sysOption{
			attributedTo(configuredModel),
			chatcompletionexecutor.WithSystemInstructions[errCapRequest, errCapResponse](promptbuilder.MustNewPrompt("Fixed rules.")),
		},
		wantRecord: true,
	}, {
		name: "no system instructions record nothing",
		opts: []sysOption{attributedTo(configuredModel)},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv, bodies := submittingServer(t)
			exec, err := newSystemExecutor(t, srv, tc.opts...)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			ctx, tracer := tracedContext(t)
			if _, err := exec.Execute(ctx, errCapRequest{}, nil); err != nil {
				t.Fatalf("Execute: %v", err)
			}

			reqs := bodies()
			if len(reqs) != 1 {
				t.Fatalf("requests: got = %d, want = 1", len(reqs))
			}
			var want *agenttrace.SystemInstructions
			if tc.wantRecord {
				want = &agenttrace.SystemInstructions{
					Variant: string(tc.wantVariant),
					Digest:  execshared.SystemInstructionsDigest(onlySystemMessage(t, reqs[0])),
				}
			} else if got := systemMessages(t, reqs[0]); len(got) != 0 {
				t.Fatalf("system messages: got = %q, want none", got)
			}
			if diff := cmp.Diff(want, onlyTrace(t, tracer).SystemInstructions); diff != "" {
				t.Errorf("SystemInstructions (-want, +got):\n%s", diff)
			}
		})
	}
}

// TestSystemInstructionsTraceDigestFollowsTheVariant pins that executors whose
// logical models resolve different overlays record different digests.
func TestSystemInstructionsTraceDigestFollowsTheVariant(t *testing.T) {
	t.Parallel()
	notes := notesByModel(t, promptbuilder.ModelID(configuredModel))
	records := map[string]*agenttrace.SystemInstructions{}
	for _, m := range []string{configuredModel, otherModel} {
		srv, _ := submittingServer(t)
		exec, err := newSystemExecutor(t, srv,
			attributedTo(m),
			chatcompletionexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notes),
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
		records[m] = si
	}
	if got, want := records[otherModel].Variant, "notes=default"; got != want {
		t.Errorf("%s Variant: got = %q, want = %q", otherModel, got, want)
	}
	if records[configuredModel].Digest == records[otherModel].Digest {
		t.Errorf("Digest: got %q for both variants, want two digests", records[configuredModel].Digest)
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
	srv, _ := submittingServer(t)
	exec, err := newSystemExecutor(t, srv,
		attributedTo(configuredModel),
		chatcompletionexecutor.WithSystemInstructions[errCapRequest, errCapResponse](promptbuilder.MustNewPrompt("Fixed rules.")),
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
