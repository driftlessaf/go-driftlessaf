/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package execshared

import (
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"github.com/google/go-cmp/cmp"
)

func TestSystemInstructionsDigest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		text string
		want string
	}{{
		// Computed with: printf '%s' 'You are a careful reviewer.' | shasum -a 256
		name: "known text",
		text: "You are a careful reviewer.",
		want: "sha256:b206334f46389172b735618eb84595bcb73bb586fd28773d0facd3a4d76e6e8d",
	}, {
		name: "empty text",
		text: "",
		want: "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := SystemInstructionsDigest(tc.text); got != tc.want {
				t.Errorf("SystemInstructionsDigest: got = %q, want = %q", got, tc.want)
			}
		})
	}
}

func TestSystemInstructionsDigestIgnoresFenceNonces(t *testing.T) {
	t.Parallel()
	build := func() string {
		fenced, err := promptbuilder.FenceUntrusted("synthetic fixture content")
		if err != nil {
			t.Fatalf("FenceUntrusted: %v", err)
		}
		return "Review the content below.\n" + fenced
	}
	first, second := build(), build()
	if first == second {
		t.Fatal("two fences got the same nonce; the test needs texts that differ")
	}
	if a, b := SystemInstructionsDigest(first), SystemInstructionsDigest(second); a != b {
		t.Errorf("digests differ for texts that differ only in a fence nonce: %q, %q", a, b)
	}
	if a, b := SystemInstructionsDigest(first), SystemInstructionsDigest(first+" "); a == b {
		t.Errorf("digests match for different texts: %q", a)
	}
}

func TestRecordSystemInstructions(t *testing.T) {
	t.Parallel()
	const text = "You are a careful reviewer."
	digest := SystemInstructionsDigest(text)
	for _, tc := range []struct {
		name     string
		switchOn string
		variant  promptbuilder.Variant
		fallback promptbuilder.Variant
		want     *agenttrace.SystemInstructions
	}{{
		name: "plain prompt",
		want: &agenttrace.SystemInstructions{Digest: digest},
	}, {
		name:    "variant",
		variant: "notes=profile:claude-5-5",
		want:    &agenttrace.SystemInstructions{Variant: "notes=profile:claude-5-5", Digest: digest},
	}, {
		name:     "fallback variant",
		variant:  "notes=profile:claude-5-5",
		fallback: "notes=default",
		want:     &agenttrace.SystemInstructions{Variant: "notes=profile:claude-5-5", Digest: digest, FallbackVariant: "notes=default"},
	}, {
		// An executor bug: the trace rejects the record, and the run goes on.
		name:    "rejected variant is dropped",
		variant: promptbuilder.Variant("notes=" + strings.Repeat("x", 600)),
	}, {
		name:     "turned off",
		switchOn: "false",
		variant:  "notes=profile:claude-5-5",
	}, {
		name:     "turned on explicitly",
		switchOn: "true",
		want:     &agenttrace.SystemInstructions{Digest: digest},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sw := &envSwitch{name: systemInstructionsEnv, getenv: func(string) string { return tc.switchOn }}
			tracer := &recordingTracer{}
			ctx := agenttrace.WithTracer[string](t.Context(), tracer)
			trace, done := agenttrace.StartTrace[string](ctx, "synthetic fixture")
			recordSystemInstructionsIfEnabled(ctx, sw, trace, text, tc.variant, tc.fallback)
			done("done", nil)

			if diff := cmp.Diff(tc.want, tracer.trace.SystemInstructions); diff != "" {
				t.Errorf("SystemInstructions (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSystemInstructionsSwitchName(t *testing.T) {
	t.Parallel()
	var keys []string
	sw := &envSwitch{name: systemInstructionsEnv, getenv: func(key string) string {
		keys = append(keys, key)
		return ""
	}}
	sw.enabled(t.Context())
	// The name is what operators set, so it is spelled out rather than read
	// from systemInstructionsEnv.
	if diff := cmp.Diff([]string{"DRIFTLESSAF_TRACE_SYSTEM_INSTRUCTIONS"}, keys); diff != "" {
		t.Errorf("getenv calls (-want +got):\n%s", diff)
	}
}
