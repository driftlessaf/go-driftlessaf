/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package execshared

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"github.com/chainguard-dev/clog"
)

// systemInstructionsEnv names the variable that turns RecordSystemInstructions
// off for the process. Like callLatencyEnv, it is an operator's safety valve
// for a recorder whose table lacks the system_instructions column and rejects
// unknown keys.
const systemInstructionsEnv = "DRIFTLESSAF_TRACE_SYSTEM_INSTRUCTIONS"

// systemInstructions is the process's switch for RecordSystemInstructions.
var systemInstructions = &envSwitch{name: systemInstructionsEnv, offMessage: "System instructions recording is off", getenv: os.Getenv}

// SystemInstructionsDigest returns the system-instructions digest of text, the
// system text an executor sends: "sha256:" and the lowercase hex SHA-256 of
// text after promptbuilder.NormalizeFenceNonces. Normalizing makes two builds
// of the same instructions digest the same, although each fence gets a fresh
// nonce.
func SystemInstructionsDigest(text string) string {
	sum := sha256.Sum256([]byte(promptbuilder.NormalizeFenceNonces(text)))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// RecordSystemInstructions records on trace the variant of the system
// instructions a conversation sends and the digest of text, the system text
// itself. fallbackVariant is the refusal fallback's variant, recorded only
// when the caller passes a non-empty one. An executor calls it only when it
// sends system instructions, so a trace without them carries no record.
//
// It is best effort: a record the trace rejects, which means an executor bug
// such as a variant over the length cap, is logged at warn level and dropped,
// and never fails the run. With DRIFTLESSAF_TRACE_SYSTEM_INSTRUCTIONS=false it
// records nothing.
func RecordSystemInstructions[T any](ctx context.Context, trace *agenttrace.Trace[T], text string, variant, fallbackVariant promptbuilder.Variant) {
	recordSystemInstructionsIfEnabled(ctx, systemInstructions, trace, text, variant, fallbackVariant)
}

func recordSystemInstructionsIfEnabled[T any](ctx context.Context, sw *envSwitch, trace *agenttrace.Trace[T], text string, variant, fallbackVariant promptbuilder.Variant) {
	if !sw.enabled(ctx) {
		return
	}
	si := agenttrace.SystemInstructions{
		Variant:         string(variant),
		Digest:          SystemInstructionsDigest(text),
		FallbackVariant: string(fallbackVariant),
	}
	if err := trace.RecordSystemInstructions(si); err != nil {
		clog.WarnContext(ctx, "Dropped system instructions record", "error", err)
	}
}
