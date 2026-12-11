/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package agenttrace

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
)

// maxVariantLength bounds a recorded variant. A variant names one selector per
// slot, and a selector is a model id, a prompt profile or a backend, so even a
// base with several slots stays well under it; the cap keeps a malformed value
// from bloating every trace row and root span.
const maxVariantLength = 512

const digestPrefix = "sha256:"

// SystemInstructions identifies the system instructions one conversation
// used. It holds slot names, selectors and a digest, never prompt text, so it
// is stored and exported in plaintext, never sealed.
type SystemInstructions struct {
	// Variant records which overlay, or the default, filled each slot of the
	// base, as "slot=selector" pairs sorted by slot and joined by ";". Empty
	// when the system instructions have no slots.
	Variant string `json:"variant,omitempty"`

	// Digest is the system-instructions digest: "sha256:" and the lowercase
	// hex SHA-256 of the system text sent, after fence nonces are normalized.
	Digest string `json:"digest,omitempty"`

	// FallbackVariant is the variant the refusal fallback's model would
	// resolve. Set only when it differs from Variant.
	FallbackVariant string `json:"fallback_variant,omitempty"`
}

func (si SystemInstructions) validate() error {
	if err := validateDigest(si.Digest); err != nil {
		return fmt.Errorf("invalid Digest: %w", err)
	}
	if err := validateVariant(si.Variant); err != nil {
		return fmt.Errorf("invalid Variant: %w", err)
	}
	if err := validateVariant(si.FallbackVariant); err != nil {
		return fmt.Errorf("invalid FallbackVariant: %w", err)
	}
	if si.FallbackVariant != "" && si.FallbackVariant == si.Variant {
		return errors.New("invalid FallbackVariant: set only when it differs from Variant")
	}
	return nil
}

// validateDigest accepts "sha256:" followed by 64 lowercase hex characters.
func validateDigest(digest string) error {
	hexPart, ok := strings.CutPrefix(digest, digestPrefix)
	if !ok {
		return fmt.Errorf("must start with %q", digestPrefix)
	}
	if len(hexPart) != 64 {
		return fmt.Errorf("must have 64 hex characters after %q, got %d", digestPrefix, len(hexPart))
	}
	for _, r := range hexPart {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return fmt.Errorf("invalid character %q: want lowercase hex", r)
		}
	}
	return nil
}

// validateVariant applies the Attribution value rules, except that a variant
// may be empty, and caps its length.
func validateVariant(variant string) error {
	if variant == "" {
		return nil
	}
	if len(variant) > maxVariantLength {
		return fmt.Errorf("cannot be longer than %d bytes", maxVariantLength)
	}
	// JSON encoding replaces invalid UTF-8, so the row and the span would differ.
	if !utf8.ValidString(variant) {
		return errors.New("is not valid UTF-8")
	}
	if strings.TrimSpace(variant) != variant {
		return errors.New("cannot have leading or trailing whitespace")
	}
	if strings.IndexFunc(variant, unicode.IsControl) >= 0 {
		return errors.New("cannot contain control characters")
	}
	return nil
}

// systemInstructionsAttributes returns a root-span attribute for each
// non-empty field of si, and none when si is nil.
func systemInstructionsAttributes(si *SystemInstructions) []attribute.KeyValue {
	if si == nil {
		return nil
	}
	attrs := make([]attribute.KeyValue, 0, 3)
	for _, f := range []struct{ key, value string }{
		{AttrSystemInstructionsVariant, si.Variant},
		{AttrSystemInstructionsDigest, si.Digest},
		{AttrSystemInstructionsFallbackVariant, si.FallbackVariant},
	} {
		if f.value != "" {
			attrs = append(attrs, attribute.String(f.key, f.value))
		}
	}
	return attrs
}

// RecordSystemInstructions records which system instructions the conversation
// used. A later call replaces the earlier record whole. The record's non-empty
// fields become attributes of the root span when the trace completes or
// suspends, so the span carries the last record. It errors, changing nothing,
// on an invalid value or once the trace has finished. Safe for concurrent use.
func (t *Trace[T]) RecordSystemInstructions(si SystemInstructions) error {
	if err := si.validate(); err != nil {
		return fmt.Errorf("record system instructions: %w", err)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.finalized {
		return errors.New("record system instructions: trace has finished")
	}
	t.SystemInstructions = &si
	return nil
}
