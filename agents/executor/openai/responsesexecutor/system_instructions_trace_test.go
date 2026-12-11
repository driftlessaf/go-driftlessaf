/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package responsesexecutor

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/checkpoint"
	"chainguard.dev/driftlessaf/agents/executor/internal/execshared"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"github.com/chainguard-dev/clog"
	"github.com/google/go-cmp/cmp"
)

// recordFor is the record a trace should carry for a request whose
// instructions are text, with variant as given.
func recordFor(t *testing.T, text any, variant promptbuilder.Variant) *agenttrace.SystemInstructions {
	t.Helper()
	s, ok := text.(string)
	if !ok {
		t.Fatalf("instructions: got %v, want a string", text)
	}
	return &agenttrace.SystemInstructions{Variant: string(variant), Digest: execshared.SystemInstructionsDigest(s)}
}

// TestSystemInstructionsTraceRecord pins that Execute records the variant and
// the digest of the instructions the request carries, and records nothing for
// a request without instructions.
func TestSystemInstructionsTraceRecord(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		instructions promptbuilder.Resolver
		wantVariant  promptbuilder.Variant
		wantRecord   bool
	}{{
		name:         "a ByModel records its variant",
		instructions: notesByModel(t, promptbuilder.ModelID(configuredModel)),
		wantVariant:  promptbuilder.Variant("notes=" + promptbuilder.ModelID(configuredModel).String()),
		wantRecord:   true,
	}, {
		name:         "a plain *Prompt records a digest and no variant",
		instructions: promptbuilder.MustNewPrompt("Plain rules."),
		wantRecord:   true,
	}, {
		name:         "a nil *Prompt records nothing",
		instructions: (*promptbuilder.Prompt)(nil),
	}, {
		name: "no system instructions record nothing",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := config(t)
			cfg.SystemInstructions = tc.instructions
			rec := newRecorder(t, []map[string]any{submit("s", "done")})
			tracer := new(recordingTracer)
			if _, err := serve(t, rec.handle, cfg).Execute(agenttrace.WithTracer[answer](t.Context(), tracer), request{}, nil); err != nil {
				t.Fatalf("Execute: %v", err)
			}

			bodies := rec.requests()
			if len(bodies) != 1 {
				t.Fatalf("requests: got = %d, want = 1", len(bodies))
			}
			var want *agenttrace.SystemInstructions
			if tc.wantRecord {
				want = recordFor(t, bodies[0]["instructions"], tc.wantVariant)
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
	digests := map[string]string{}
	for _, m := range []string{configuredModel, otherModel} {
		cfg := config(t)
		cfg.Attribution.LogicalModel = m
		cfg.SystemInstructions = notes
		rec := newRecorder(t, []map[string]any{submit("s", "done")})
		tracer := new(recordingTracer)
		if _, err := serve(t, rec.handle, cfg).Execute(agenttrace.WithTracer[answer](t.Context(), tracer), request{}, nil); err != nil {
			t.Fatalf("Execute(%s): %v", m, err)
		}
		si := onlyTrace(t, tracer).SystemInstructions
		if si == nil {
			t.Fatalf("%s: no SystemInstructions record", m)
		}
		digests[m] = si.Digest
	}
	if digests[configuredModel] == digests[otherModel] {
		t.Errorf("Digest: got %q for both variants, want two digests", digests[configuredModel])
	}
}

// TestSystemInstructionsTraceOnEveryRun pins that each path that starts a
// trace records the same system instructions: the parked Execute, and the
// Resume or ResumeWithResults that picks it up. The resume log line carries
// the variant too.
func TestSystemInstructionsTraceOnEveryRun(t *testing.T) {
	t.Parallel()
	variant := "notes=" + promptbuilder.ModelID(configuredModel).String()
	want := &agenttrace.SystemInstructions{
		Variant: variant,
		Digest:  execshared.SystemInstructionsDigest("Fixed rules.\nnotes for " + configuredModel),
	}
	type resumeFunc func(r interface {
		Resumer[request, answer]
		ResultResumer[request, answer]
	}, ctx context.Context, env checkpoint.Envelope) error
	for _, tc := range []struct {
		name   string
		resume resumeFunc
	}{{
		name: "Resume",
		resume: func(r interface {
			Resumer[request, answer]
			ResultResumer[request, answer]
		}, ctx context.Context, env checkpoint.Envelope) error {
			_, err := r.Resume(ctx, env, map[string]string{"q": "yes"}, map[string]toolcall.Tool[answer]{})
			return err
		},
	}, {
		name: "ResumeWithResults",
		resume: func(r interface {
			Resumer[request, answer]
			ResultResumer[request, answer]
		}, ctx context.Context, env checkpoint.Envelope) error {
			_, err := r.ResumeWithResults(ctx, env, map[string]string{"q": "yes"}, map[string]toolcall.Tool[answer]{})
			return err
		},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := suspendConfig(t)
			cfg.SystemInstructions = notesByModel(t, promptbuilder.ModelID(configuredModel))
			rec := newRecorder(t,
				[]map[string]any{ask("q", "ship it?")},
				[]map[string]any{submit("s", "resumed")},
			)
			exec := serve(t, rec.handle, cfg)

			first := new(recordingTracer)
			_, err := exec.Execute(agenttrace.WithTracer[answer](t.Context(), first), request{}, map[string]toolcall.Tool[answer]{})
			susp, ok := checkpoint.AsSuspension(err)
			if !ok {
				t.Fatalf("Execute: got = %v, want a suspension", err)
			}

			second := new(recordingTracer)
			var logs bytes.Buffer
			ctx := clog.WithLogger(agenttrace.WithTracer[answer](t.Context(), second), clog.New(slog.NewJSONHandler(&logs, nil)))
			if err := tc.resume(asResumer(t, exec), ctx, roundTrip(t, susp.Envelope)); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}

			for name, tracer := range map[string]*recordingTracer{"Execute": first, tc.name: second} {
				if diff := cmp.Diff(want, onlyTrace(t, tracer).SystemInstructions); diff != "" {
					t.Errorf("%s SystemInstructions (-want, +got):\n%s", name, diff)
				}
			}
			if got := resumeLine(t, &logs)["variant"]; got != variant {
				t.Errorf("resume line variant: got = %v, want = %q", got, variant)
			}
		})
	}
}

// onlyTrace returns the one trace tracer recorded.
func onlyTrace(t *testing.T, tracer *recordingTracer) *agenttrace.Trace[answer] {
	t.Helper()
	if tracer.count != 1 {
		t.Fatalf("traces: got = %d, want = 1", tracer.count)
	}
	return tracer.trace
}

// resumeLine returns the fields of the one resume log line in logs.
func resumeLine(t *testing.T, logs *bytes.Buffer) map[string]any {
	t.Helper()
	var found map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decoding log line %q: %v", line, err)
		}
		if rec["msg"] == "Resuming suspended Responses agent execution" {
			found = rec
		}
	}
	if found == nil {
		t.Fatal("no resume log line")
	}
	return found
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
	cfg := config(t)
	cfg.SystemInstructions = promptbuilder.MustNewPrompt("Plain rules.")
	rec := newRecorder(t, []map[string]any{submit("s", "done")})
	tracer := new(recordingTracer)
	if _, err := serve(t, rec.handle, cfg).Execute(agenttrace.WithTracer[answer](t.Context(), tracer), request{}, nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got := onlyTrace(t, tracer).SystemInstructions != nil; got != wantRecord {
		t.Errorf("SystemInstructions recorded: got = %t, want = %t", got, wantRecord)
	}
}
