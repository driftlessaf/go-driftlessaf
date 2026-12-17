/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package promptbuilder_test

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"chainguard.dev/driftlessaf/agents/model"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
)

func TestDefaultSlotsByModel(t *testing.T) {
	base := promptbuilder.MustNewPrompt("{{tone}}\n" + fixedText + "{{notes}}")
	slots := []promptbuilder.Slot{promptbuilder.NewSlot("notes", "default note"), promptbuilder.NewSlot("tone", "Plain.")}
	keys := []string{
		"notes=id:claude-haiku-5-5",
		"notes=profile:gemini-4",
		"notes=backend:claude",
		"tone=profile:claude-5-5",
		"tone=backend:gemini",
	}
	bm := promptbuilder.MustNewByModel(base, slots,
		promptbuilder.NewOverlay("notes", promptbuilder.ModelID("claude-haiku-5-5"), "haiku note"),
		promptbuilder.NewOverlay("notes", promptbuilder.Profile(model.PromptProfileGemini4), "gemini-4 note"),
		promptbuilder.NewOverlay("notes", promptbuilder.Backend(model.BackendClaude), "claude note"),
		promptbuilder.NewOverlay("tone", promptbuilder.Profile(model.PromptProfileClaude55), "Warm."),
		promptbuilder.NewOverlay("tone", promptbuilder.Backend(model.BackendGemini), "Terse."),
	)

	// The base is what the ByModel itself gives an id that no overlay matches.
	wantText, wantVariant := resolveAndBuild(t, bm, "unknown-model")
	if want := "Plain.\n" + fixedText + "default note"; wantText != want {
		t.Fatalf("unmatched id: built prompt = %q, want = %q", wantText, want)
	}
	if want := promptbuilder.Variant("notes=default;tone=default"); wantVariant != want {
		t.Fatalf("unmatched id: Variant = %q, want = %q", wantVariant, want)
	}

	defaults := promptbuilder.DefaultSlots(bm)
	won := map[string]struct{}{}
	for _, id := range lookupIDs {
		t.Run(id, func(t *testing.T) {
			for name, r := range map[string]promptbuilder.Resolver{
				"DefaultSlots":               defaults,
				"DefaultSlots(DefaultSlots)": promptbuilder.DefaultSlots(defaults),
			} {
				got, v := resolveAndBuild(t, r, id)
				if diff := cmp.Diff(wantText, got); diff != "" {
					t.Errorf("%s built prompt (-want, +got):\n%s", name, diff)
				}
				if v != wantVariant {
					t.Errorf("%s Variant: got = %q, want = %q", name, v, wantVariant)
				}
			}
		})
		_, v := resolveAndBuild(t, bm, id)
		for pair := range strings.SplitSeq(string(v), ";") {
			won[pair] = struct{}{}
		}
	}
	// Each overlay wins for some id when resolved without DefaultSlots, so
	// the subtests above ran against overlays that were really there.
	for _, k := range keys {
		if _, ok := won[k]; !ok {
			t.Errorf("%s wins for no id in lookupIDs; the test checks nothing for it", k)
		}
	}
}

func TestDefaultSlotsEmptyDefault(t *testing.T) {
	bm := promptbuilder.MustNewByModel(newBase(),
		[]promptbuilder.Slot{promptbuilder.NewSlot("notes", "")},
		promptbuilder.NewOverlay("notes", promptbuilder.ModelID("claude-haiku-5-5"), "haiku note"),
	)
	got, v := resolveAndBuild(t, promptbuilder.DefaultSlots(bm), "claude-haiku-5-5")
	if got != fixedText {
		t.Errorf("built prompt: got = %q, want = %q", got, fixedText)
	}
	if want := promptbuilder.Variant("notes=default"); v != want {
		t.Errorf("Variant: got = %q, want = %q", v, want)
	}
}

func TestDefaultSlotsPrompt(t *testing.T) {
	p := promptbuilder.MustNewPrompt("Plain prompt.")
	r := promptbuilder.DefaultSlots(p)
	for _, id := range lookupIDs {
		got, v, err := r.Resolve(id)
		if err != nil {
			t.Fatalf("Resolve(%q): %v", id, err)
		}
		if got != p {
			t.Errorf("Resolve(%q): got a different *Prompt, want the one passed to DefaultSlots", id)
		}
		if v != "" {
			t.Errorf("Resolve(%q) Variant: got = %q, want empty", id, v)
		}
	}
}

// fixedResolver is a Resolver type promptbuilder does not know. It returns a
// prompt for every model, so a DefaultSlots that delegated to it would succeed.
type fixedResolver struct{ p *promptbuilder.Prompt }

func (f fixedResolver) Resolve(string) (*promptbuilder.Prompt, promptbuilder.Variant, error) {
	return f.p, "notes=id:claude-haiku-5-5", nil
}

func TestDefaultSlotsFails(t *testing.T) {
	_, _, byModelErr := (*promptbuilder.ByModel)(nil).Resolve("claude-haiku-5-5")
	if byModelErr == nil {
		t.Fatal("(*ByModel)(nil).Resolve: got nil error, want an error")
	}
	tests := []struct {
		name    string
		r       promptbuilder.Resolver
		wantErr string
	}{
		{name: "nil ByModel", r: (*promptbuilder.ByModel)(nil), wantErr: byModelErr.Error()},
		{name: "zero ByModel", r: &promptbuilder.ByModel{}, wantErr: byModelErr.Error()},
		{name: "nil Resolver", r: nil, wantErr: "the Resolver is nil"},
		{name: "unknown Resolver", r: fixedResolver{p: newBase()}, wantErr: "promptbuilder_test.fixedResolver"},
		// The table wraps r once more, so these keep the first wrap's error.
		{name: "nil Resolver wrapped twice", r: promptbuilder.DefaultSlots(nil), wantErr: "the Resolver is nil"},
		{name: "unknown Resolver wrapped twice", r: promptbuilder.DefaultSlots(fixedResolver{p: newBase()}), wantErr: "promptbuilder_test.fixedResolver"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, v, err := promptbuilder.DefaultSlots(tc.r).Resolve("claude-haiku-5-5")
			if err == nil {
				t.Fatalf("Resolve: got = (%v, %q, nil), want error containing %q", p, v, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("Resolve error: got = %q, want containing %q", err, tc.wantErr)
			}
			if p != nil || v != "" {
				t.Errorf("Resolve: got = (%v, %q), want = (nil, \"\")", p, v)
			}
		})
	}
}
