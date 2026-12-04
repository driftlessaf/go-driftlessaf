/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package responsesexecutor

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"

	"chainguard.dev/driftlessaf/agents/checkpoint"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"github.com/chainguard-dev/clog"
	"github.com/google/go-cmp/cmp"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"
)

// configuredModel is the logical model config(t) attributes; otherModel is
// another GPT id.
const (
	configuredModel = "gpt-5.6-sol"
	otherModel      = "gpt-5.5"
)

// notesByModel is a base with one fixed line and the notes slot, whose
// default is "default notes", and one overlay per selector, whose text names
// the selector.
func notesByModel(t *testing.T, sels ...promptbuilder.Selector) *promptbuilder.ByModel {
	t.Helper()
	overlays := make([]promptbuilder.Overlay, 0, len(sels))
	for _, sel := range sels {
		overlays = append(overlays, overlayFor(sel))
	}
	b, err := promptbuilder.NewByModel(
		promptbuilder.MustNewPrompt("Fixed rules.\n{{notes}}"),
		[]promptbuilder.Slot{promptbuilder.NewSlot("notes", "default notes")},
		overlays...,
	)
	if err != nil {
		t.Fatalf("NewByModel: %v", err)
	}
	return b
}

// overlayFor is the notes overlay whose text names sel. NewOverlay takes only
// literals, so each selector a test uses is listed here.
func overlayFor(sel promptbuilder.Selector) promptbuilder.Overlay {
	switch sel {
	case promptbuilder.ModelID(configuredModel):
		return promptbuilder.NewOverlay("notes", sel, "notes for "+configuredModel)
	case promptbuilder.ModelID(otherModel):
		return promptbuilder.NewOverlay("notes", sel, "notes for "+otherModel)
	}
	panic("overlayFor: no overlay text for " + sel.String())
}

// countingResolver counts calls to Resolve and answers each from the
// Resolver it wraps.
type countingResolver struct {
	promptbuilder.Resolver
	calls atomic.Int32
}

func (c *countingResolver) Resolve(logicalModel string) (*promptbuilder.Prompt, promptbuilder.Variant, error) {
	c.calls.Add(1)
	return c.Resolver.Resolve(logicalModel)
}

// failingResolver fails to resolve every model.
type failingResolver struct{}

func (failingResolver) Resolve(string) (*promptbuilder.Prompt, promptbuilder.Variant, error) {
	return nil, "", errors.New("synthetic resolve failure")
}

// nilResolver resolves every model to no prompt and no error.
type nilResolver struct{}

func (nilResolver) Resolve(string) (*promptbuilder.Prompt, promptbuilder.Variant, error) {
	return nil, "", nil
}

// startLine returns the fields of the one start-of-run log line in logs.
func startLine(t *testing.T, logs *bytes.Buffer) map[string]any {
	t.Helper()
	var start map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decoding log line %q: %v", line, err)
		}
		if rec["msg"] == "Starting Responses agent execution" {
			if start != nil {
				t.Fatal("more than one start-of-run log line")
			}
			start = rec
		}
	}
	if start == nil {
		t.Fatal("no start-of-run log line")
	}
	return start
}

// TestSystemInstructionsResolveForTheLogicalModel pins that a ByModel's
// overlay reaches only the logical model it names, that New resolves against
// the logical model rather than the provider model, and that a nil *Prompt
// still sends no instructions.
func TestSystemInstructionsResolveForTheLogicalModel(t *testing.T) {
	t.Parallel()
	notes := notesByModel(t, promptbuilder.ModelID(configuredModel))
	for _, tc := range []struct {
		name         string
		logicalModel string
		instructions promptbuilder.Resolver
		want         any // the request's instructions; nil for none
		wantVariant  string
	}{{
		name:         "the model the overlay names gets the overlay",
		logicalModel: configuredModel,
		instructions: notes,
		want:         "Fixed rules.\nnotes for " + configuredModel,
		wantVariant:  "notes=" + promptbuilder.ModelID(configuredModel).String(),
	}, {
		name:         "another model gets the slot default",
		logicalModel: otherModel,
		instructions: notes,
		want:         "Fixed rules.\ndefault notes",
		wantVariant:  "notes=default",
	}, {
		name:         "a plain prompt sends its own bytes",
		logicalModel: configuredModel,
		instructions: promptbuilder.MustNewPrompt("Plain rules."),
		want:         "Plain rules.",
	}, {
		name:         "a nil *Prompt sends no instructions",
		logicalModel: configuredModel,
		instructions: (*promptbuilder.Prompt)(nil),
	}, {
		name:         "no system instructions sends none",
		logicalModel: configuredModel,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := config(t)
			// The provider model is an opaque deployment name: the overlay must
			// follow the logical model.
			cfg.Model = "opaque-provider-deployment"
			cfg.Attribution.LogicalModel = tc.logicalModel
			cfg.SystemInstructions = tc.instructions
			rec := newRecorder(t, []map[string]any{submit("s", "done")})
			var logs bytes.Buffer
			ctx := clog.WithLogger(t.Context(), clog.New(slog.NewJSONHandler(&logs, nil)))
			if _, err := serve(t, rec.handle, cfg).Execute(ctx, request{}, nil); err != nil {
				t.Fatalf("Execute: %v", err)
			}

			bodies := rec.requests()
			if len(bodies) != 1 {
				t.Fatalf("requests: got = %d, want = 1", len(bodies))
			}
			if diff := cmp.Diff(tc.want, bodies[0]["instructions"]); diff != "" {
				t.Errorf("instructions (-want, +got):\n%s", diff)
			}
			if got := startLine(t, &logs)["variant"]; got != tc.wantVariant {
				t.Errorf("start line variant: got = %v, want = %q", got, tc.wantVariant)
			}
		})
	}
}

// TestSystemInstructionsResolvedOnce pins that New resolves the system
// instructions and nothing later does: two Execute calls, a park and a
// resume all send the instructions New resolved, and Resolve runs once.
func TestSystemInstructionsResolvedOnce(t *testing.T) {
	t.Parallel()
	rec := newRecorder(t,
		[]map[string]any{submit("s1", "first")},
		[]map[string]any{ask("q", "ship it?")},
		[]map[string]any{submit("s2", "resumed")},
	)
	resolver := &countingResolver{Resolver: notesByModel(t, promptbuilder.ModelID(configuredModel))}
	cfg := suspendConfig(t)
	cfg.SystemInstructions = resolver
	exec := serve(t, rec.handle, cfg)

	if _, err := exec.Execute(t.Context(), request{}, map[string]toolcall.Tool[answer]{}); err != nil {
		t.Fatalf("first Execute: %v", err)
	}
	_, err := exec.Execute(t.Context(), request{}, map[string]toolcall.Tool[answer]{})
	susp, ok := checkpoint.AsSuspension(err)
	if !ok {
		t.Fatalf("second Execute: got = %v, want a suspension", err)
	}
	if _, err := asResumer(t, exec).Resume(t.Context(), roundTrip(t, susp.Envelope), map[string]string{"q": "yes"}, map[string]toolcall.Tool[answer]{}); err != nil {
		t.Fatalf("Resume: %v", err)
	}

	if got := resolver.calls.Load(); got != 1 {
		t.Errorf("Resolve calls: got = %d, want = 1", got)
	}
	bodies := rec.requests()
	if len(bodies) != 3 {
		t.Fatalf("requests: got = %d, want = 3", len(bodies))
	}
	for i, body := range bodies {
		if got, want := body["instructions"], "Fixed rules.\nnotes for "+configuredModel; got != want {
			t.Errorf("request %d instructions: got = %v, want = %q", i+1, got, want)
		}
	}
}

// TestSystemInstructionsVariantDriftsTheDigest pins that the checkpoint digest
// covers the resolved instructions: on one model, two ByModels that resolve
// different variants park with different digests, and a run parked under one
// resumes only on an executor that resolves the same variant.
func TestSystemInstructionsVariantDriftsTheDigest(t *testing.T) {
	t.Parallel()
	park := func(t *testing.T, resolver promptbuilder.Resolver) checkpoint.Envelope {
		t.Helper()
		cfg := suspendConfig(t)
		cfg.SystemInstructions = resolver
		rec := newRecorder(t, []map[string]any{ask("q", "ship it?")})
		_, err := serve(t, rec.handle, cfg).Execute(t.Context(), request{}, map[string]toolcall.Tool[answer]{})
		susp, ok := checkpoint.AsSuspension(err)
		if !ok {
			t.Fatalf("Execute: got = %v, want a suspension", err)
		}
		return roundTrip(t, susp.Envelope)
	}
	resumer := func(t *testing.T, resolver promptbuilder.Resolver, script ...[]map[string]any) (Resumer[request, answer], *recorder) {
		t.Helper()
		cfg := suspendConfig(t)
		cfg.SystemInstructions = resolver
		rec := newRecorder(t, script...)
		return asResumer(t, serve(t, rec.handle, cfg)), rec
	}

	// The overlay for otherModel is dead on configuredModel, so this ByModel
	// resolves the default variant there.
	overlaid := notesByModel(t, promptbuilder.ModelID(configuredModel))
	defaulted := notesByModel(t, promptbuilder.ModelID(otherModel))
	overlaidEnv, defaultedEnv := park(t, overlaid), park(t, defaulted)
	if overlaidEnv.ConfigDigest == defaultedEnv.ConfigDigest {
		t.Fatalf("ConfigDigest: got %q for both variants, want two digests", overlaidEnv.ConfigDigest)
	}

	answers := map[string]string{"q": "yes"}
	drifted, driftedRec := resumer(t, defaulted)
	if _, err := drifted.Resume(t.Context(), overlaidEnv, answers, map[string]toolcall.Tool[answer]{}); !errors.Is(err, checkpoint.ErrConfigDrift) {
		t.Errorf("Resume under another variant: got = %v, want checkpoint.ErrConfigDrift", err)
	}
	if n := len(driftedRec.requests()); n != 0 {
		t.Errorf("requests after drift: got = %d, want = 0", n)
	}
	same, _ := resumer(t, overlaid, []map[string]any{submit("s", "done")})
	if _, err := same.Resume(t.Context(), overlaidEnv, answers, map[string]toolcall.Tool[answer]{}); err != nil {
		t.Errorf("Resume under the same variant: %v", err)
	}
}

// TestSystemInstructionsNewErrors pins that a failed resolution fails New
// with an error naming the logical model.
func TestSystemInstructionsNewErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		instructions promptbuilder.Resolver
		wantErr      string
	}{{
		name:         "a failed resolution",
		instructions: failingResolver{},
		wantErr:      `resolving system instructions for model "` + configuredModel + `": synthetic resolve failure`,
	}, {
		name:         "a resolver that returns no prompt",
		instructions: nilResolver{},
		wantErr:      `resolving system instructions for model "` + configuredModel + `": the resolver returned no prompt`,
	}, {
		name:         "a ByModel not built with NewByModel",
		instructions: &promptbuilder.ByModel{},
		wantErr:      `resolving system instructions for model "` + configuredModel + `"`,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := config(t)
			cfg.SystemInstructions = tc.instructions
			_, err := New[request](responses.NewResponseService(option.WithAPIKey("test")), cfg)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("New error: got = %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}
