/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package agenttrace

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	"go.opentelemetry.io/otel/attribute"
)

// testDigest is a well-formed system-instructions digest.
var testDigest = "sha256:" + strings.Repeat("0123456789abcdef", 4)

func TestRecordSystemInstructionsValidation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		si        SystemInstructions
		wantError string // empty means valid
	}{{
		name: "digest only",
		si:   SystemInstructions{Digest: testDigest},
	}, {
		name: "all fields",
		si:   SystemInstructions{Variant: "notes=profile:claude-5-5;tone=default", Digest: testDigest, FallbackVariant: "notes=default;tone=default"},
	}, {
		name: "variant at the cap",
		si:   SystemInstructions{Variant: strings.Repeat("v", maxVariantLength), Digest: testDigest},
	}, {
		name:      "empty digest",
		si:        SystemInstructions{Variant: "notes=default"},
		wantError: "invalid Digest",
	}, {
		name:      "wrong digest prefix",
		si:        SystemInstructions{Digest: "sha512:" + strings.Repeat("a", 64)},
		wantError: "invalid Digest",
	}, {
		name:      "uppercase digest",
		si:        SystemInstructions{Digest: "sha256:" + strings.Repeat("A", 64)},
		wantError: "invalid Digest",
	}, {
		name:      "short digest",
		si:        SystemInstructions{Digest: "sha256:" + strings.Repeat("a", 63)},
		wantError: "invalid Digest",
	}, {
		name:      "long digest",
		si:        SystemInstructions{Digest: "sha256:" + strings.Repeat("a", 65)},
		wantError: "invalid Digest",
	}, {
		name:      "non-hex digest",
		si:        SystemInstructions{Digest: "sha256:" + strings.Repeat("g", 64)},
		wantError: "invalid Digest",
	}, {
		name:      "variant with a control character",
		si:        SystemInstructions{Variant: "notes=default\ntone=default", Digest: testDigest},
		wantError: "invalid Variant",
	}, {
		name:      "variant with leading whitespace",
		si:        SystemInstructions{Variant: " notes=default", Digest: testDigest},
		wantError: "invalid Variant",
	}, {
		name:      "variant with trailing whitespace",
		si:        SystemInstructions{Variant: "notes=default ", Digest: testDigest},
		wantError: "invalid Variant",
	}, {
		name:      "variant over the cap",
		si:        SystemInstructions{Variant: strings.Repeat("v", maxVariantLength+1), Digest: testDigest},
		wantError: "invalid Variant",
	}, {
		name:      "variant not UTF-8",
		si:        SystemInstructions{Variant: "notes=\xff", Digest: testDigest},
		wantError: "invalid Variant",
	}, {
		name:      "fallback variant not UTF-8",
		si:        SystemInstructions{Digest: testDigest, FallbackVariant: "notes=\xff"},
		wantError: "invalid FallbackVariant",
	}, {
		name:      "fallback variant equal to variant",
		si:        SystemInstructions{Variant: "notes=default", Digest: testDigest, FallbackVariant: "notes=default"},
		wantError: "invalid FallbackVariant",
	}, {
		name: "fallback variant without a variant",
		si:   SystemInstructions{Digest: testDigest, FallbackVariant: "notes=default"},
	}, {
		name:      "fallback variant with a control character",
		si:        SystemInstructions{Digest: testDigest, FallbackVariant: "notes=default\x00"},
		wantError: "invalid FallbackVariant",
	}, {
		name:      "fallback variant with trailing whitespace",
		si:        SystemInstructions{Digest: testDigest, FallbackVariant: "notes=default\t"},
		wantError: "invalid FallbackVariant",
	}, {
		name:      "fallback variant over the cap",
		si:        SystemInstructions{Digest: testDigest, FallbackVariant: strings.Repeat("v", maxVariantLength+1)},
		wantError: "invalid FallbackVariant",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tracer := &mockTracer[string]{traces: &[]*Trace[string]{}}
			trace := tracer.NewTrace(t.Context(), randomString())

			err := trace.RecordSystemInstructions(tc.si)

			if tc.wantError == "" {
				if err != nil {
					t.Fatalf("RecordSystemInstructions: got = %v, want nil", err)
				}
				if diff := cmp.Diff(&tc.si, trace.SystemInstructions); diff != "" {
					t.Errorf("SystemInstructions (-want, +got):\n%s", diff)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Errorf("RecordSystemInstructions: got = %v, want containing %q", err, tc.wantError)
			}
			if trace.SystemInstructions != nil {
				t.Errorf("SystemInstructions: got = %+v, want nil", trace.SystemInstructions)
			}
		})
	}
}

// An invalid call after a valid one keeps the valid record.
func TestRecordSystemInstructionsInvalidKeepsRecord(t *testing.T) {
	tracer := &mockTracer[string]{traces: &[]*Trace[string]{}}
	trace := tracer.NewTrace(t.Context(), randomString())
	want := SystemInstructions{Variant: "notes=default", Digest: testDigest}
	if err := trace.RecordSystemInstructions(want); err != nil {
		t.Fatalf("RecordSystemInstructions: %v", err)
	}
	if err := trace.RecordSystemInstructions(SystemInstructions{Variant: "notes=other"}); err == nil {
		t.Fatal("RecordSystemInstructions with no digest: got = nil, want error")
	}
	if diff := cmp.Diff(&want, trace.SystemInstructions); diff != "" {
		t.Errorf("SystemInstructions (-want, +got):\n%s", diff)
	}
}

// A second call replaces the first whole: a field set only in the first is gone.
func TestRecordSystemInstructionsReplaces(t *testing.T) {
	sr := setupRecorder(t)
	otherDigest := "sha256:" + strings.Repeat("f", 64)
	second := SystemInstructions{Digest: otherDigest}

	trace, done := StartTrace[string](t.Context(), randomString())
	if err := trace.RecordSystemInstructions(SystemInstructions{
		Variant:         "notes=profile:claude-5-5",
		Digest:          testDigest,
		FallbackVariant: "notes=default",
	}); err != nil {
		t.Fatalf("first RecordSystemInstructions: %v", err)
	}
	if err := trace.RecordSystemInstructions(second); err != nil {
		t.Fatalf("second RecordSystemInstructions: %v", err)
	}
	done("ok", nil)

	if diff := cmp.Diff(&second, trace.SystemInstructions); diff != "" {
		t.Errorf("SystemInstructions (-want, +got):\n%s", diff)
	}
	ended := sr.Ended()
	if len(ended) != 1 {
		t.Fatalf("ended spans: got = %d, want = 1", len(ended))
	}
	want := map[string]string{AttrSystemInstructionsDigest: otherDigest}
	if diff := cmp.Diff(want, systemInstructionsAttrs(ended[0].Attributes())); diff != "" {
		t.Errorf("root span attributes (-want, +got):\n%s", diff)
	}
}

// The record stores a copy, so the caller's value can't change it later.
func TestRecordSystemInstructionsStoresCopy(t *testing.T) {
	tracer := &mockTracer[string]{traces: &[]*Trace[string]{}}
	trace := tracer.NewTrace(t.Context(), randomString())
	si := SystemInstructions{Variant: "notes=default", Digest: testDigest}
	if err := trace.RecordSystemInstructions(si); err != nil {
		t.Fatalf("RecordSystemInstructions: %v", err)
	}
	si.Variant = "notes=other"
	if got, want := trace.SystemInstructions.Variant, "notes=default"; got != want {
		t.Errorf("Variant: got = %q, want = %q", got, want)
	}
}

func TestRecordSystemInstructionsAfterFinish(t *testing.T) {
	for _, tc := range []struct {
		name   string
		finish func(*Trace[string], func(string, error))
	}{{
		name:   "after complete",
		finish: func(_ *Trace[string], done func(string, error)) { done("ok", nil) },
	}, {
		name:   "after suspend",
		finish: func(tr *Trace[string], _ func(string, error)) { tr.Suspend("awaiting answer") },
	}} {
		t.Run(tc.name, func(t *testing.T) {
			sr := setupRecorder(t)
			trace, done := StartTrace[string](t.Context(), randomString())
			tc.finish(trace, done)

			err := trace.RecordSystemInstructions(SystemInstructions{Variant: "notes=default", Digest: testDigest})

			if err == nil || !strings.Contains(err.Error(), "trace has finished") {
				t.Errorf("RecordSystemInstructions: got = %v, want containing %q", err, "trace has finished")
			}
			if trace.SystemInstructions != nil {
				t.Errorf("SystemInstructions: got = %+v, want nil", trace.SystemInstructions)
			}
			ended := sr.Ended()
			if len(ended) != 1 {
				t.Fatalf("ended spans: got = %d, want = 1", len(ended))
			}
			if got := systemInstructionsAttrs(ended[0].Attributes()); len(got) != 0 {
				t.Errorf("root span attributes: got = %v, want none", got)
			}
		})
	}
}

// The root span carries an attribute for each non-empty field and none for an
// empty one, whether the trace completes or suspends.
func TestRecordSystemInstructionsRootSpan(t *testing.T) {
	full := SystemInstructions{
		Variant:         "notes=profile:claude-5-5;tone=default",
		Digest:          testDigest,
		FallbackVariant: "notes=default;tone=default",
	}
	for _, tc := range []struct {
		name   string
		si     *SystemInstructions
		finish func(*Trace[string], func(string, error))
		want   map[string]string
	}{{
		name:   "unset",
		finish: func(_ *Trace[string], done func(string, error)) { done("ok", nil) },
		want:   map[string]string{},
	}, {
		name:   "digest only",
		si:     &SystemInstructions{Digest: testDigest},
		finish: func(_ *Trace[string], done func(string, error)) { done("ok", nil) },
		want:   map[string]string{AttrSystemInstructionsDigest: testDigest},
	}, {
		name:   "variant without fallback",
		si:     &SystemInstructions{Variant: full.Variant, Digest: testDigest},
		finish: func(_ *Trace[string], done func(string, error)) { done("ok", nil) },
		want: map[string]string{
			AttrSystemInstructionsVariant: full.Variant,
			AttrSystemInstructionsDigest:  testDigest,
		},
	}, {
		name:   "all fields on complete",
		si:     &full,
		finish: func(_ *Trace[string], done func(string, error)) { done("ok", nil) },
		want: map[string]string{
			AttrSystemInstructionsVariant:         full.Variant,
			AttrSystemInstructionsDigest:          testDigest,
			AttrSystemInstructionsFallbackVariant: full.FallbackVariant,
		},
	}, {
		name:   "all fields on suspend",
		si:     &full,
		finish: func(tr *Trace[string], _ func(string, error)) { tr.Suspend("awaiting answer") },
		want: map[string]string{
			AttrSystemInstructionsVariant:         full.Variant,
			AttrSystemInstructionsDigest:          testDigest,
			AttrSystemInstructionsFallbackVariant: full.FallbackVariant,
		},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			sr := setupRecorder(t)
			trace, done := StartTrace[string](t.Context(), randomString())
			if tc.si != nil {
				if err := trace.RecordSystemInstructions(*tc.si); err != nil {
					t.Fatalf("RecordSystemInstructions: %v", err)
				}
			}
			tc.finish(trace, done)

			ended := sr.Ended()
			if len(ended) != 1 {
				t.Fatalf("ended spans: got = %d, want = 1", len(ended))
			}
			if diff := cmp.Diff(tc.want, systemInstructionsAttrs(ended[0].Attributes())); diff != "" {
				t.Errorf("root span attributes (-want, +got):\n%s", diff)
			}
		})
	}
}

func TestRecordSystemInstructionsConcurrent(t *testing.T) {
	tracer := &mockTracer[string]{traces: &[]*Trace[string]{}}
	trace := tracer.NewTrace(t.Context(), randomString())

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if err := trace.RecordSystemInstructions(SystemInstructions{Digest: testDigest}); err != nil {
				t.Errorf("RecordSystemInstructions: %v", err)
			}
			_ = trace.String()
		})
	}
	wg.Wait()
	trace.complete("ok", nil)

	if diff := cmp.Diff(&SystemInstructions{Digest: testDigest}, trace.SystemInstructions); diff != "" {
		t.Errorf("SystemInstructions (-want, +got):\n%s", diff)
	}
}

// The record is structural metadata, so omitting or sealing payloads leaves it
// in plaintext.
func TestSensitiveTraceFieldsKeepSystemInstructions(t *testing.T) {
	tracer := &mockTracer[string]{traces: &[]*Trace[string]{}}
	trace := tracer.NewTrace(t.Context(), randomString())
	want := SystemInstructions{
		Variant:         "notes=profile:claude-5-5",
		Digest:          testDigest,
		FallbackVariant: "notes=default",
	}
	if err := trace.RecordSystemInstructions(want); err != nil {
		t.Fatalf("RecordSystemInstructions: %v", err)
	}
	trace.complete(randomString(), nil)
	raw, err := json.Marshal(trace)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	enc := testEncryptor(t)

	for name, transform := range map[string]func([]byte) ([]byte, error){
		"omit": omitSensitiveTraceFields,
		"seal": func(raw []byte) ([]byte, error) { return sealSensitiveTraceFields(t.Context(), enc, raw) },
	} {
		t.Run(name, func(t *testing.T) {
			out, err := transform(raw)
			if err != nil {
				t.Fatalf("transform: %v", err)
			}
			var got struct {
				SystemInstructions *SystemInstructions `json:"system_instructions"`
			}
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("Unmarshal: %v", err)
			}
			if diff := cmp.Diff(&want, got.SystemInstructions); diff != "" {
				t.Errorf("system_instructions (-want, +got):\n%s", diff)
			}
		})
	}
}

// systemInstructionsAttrs returns the system-instructions attributes among attrs.
func systemInstructionsAttrs(attrs []attribute.KeyValue) map[string]string {
	got := map[string]string{}
	for _, kv := range attrs {
		if strings.HasPrefix(string(kv.Key), "driftlessaf.system_instructions.") {
			got[string(kv.Key)] = kv.Value.AsString()
		}
	}
	return got
}

func TestTraceStringShowsSystemInstructions(t *testing.T) {
	tracer := &mockTracer[string]{traces: &[]*Trace[string]{}}
	trace := tracer.NewTrace(t.Context(), randomString())
	if strings.Contains(trace.String(), "System instructions") {
		t.Errorf("String() with no record: got a System instructions line, want none")
	}
	if err := trace.RecordSystemInstructions(SystemInstructions{Variant: "notes=default", Digest: testDigest}); err != nil {
		t.Fatalf("RecordSystemInstructions: %v", err)
	}
	got := trace.String()
	for _, want := range []string{testDigest, `"notes=default"`} {
		if !strings.Contains(got, want) {
			t.Errorf("String(): got = %q, want containing %q", got, want)
		}
	}
}
