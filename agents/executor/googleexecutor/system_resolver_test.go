/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package googleexecutor_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"chainguard.dev/driftlessaf/agents/checkpoint"
	"chainguard.dev/driftlessaf/agents/executor/googleexecutor"
	"chainguard.dev/driftlessaf/agents/model"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"github.com/chainguard-dev/clog"
	"github.com/google/go-cmp/cmp"
)

type execOption = googleexecutor.Option[errCapRequest, errCapResponse]

const (
	// gemini4Model is in the gemini-4 prompt profile, and gemini3Model is in
	// no profile and takes an explicit context cache.
	gemini4Model = "gemini-4-argon"
	gemini3Model = "gemini-3.5-flash-lite"

	// overlayBase is the base every test ByModel shares: one fixed line and
	// the notes slot.
	overlayBase = "Fixed rules.\n{{notes}}"
)

// notesByModel returns overlayBase with the notes slot's default, "default
// notes", and one overlay per selector, whose text names the selector.
func notesByModel(t *testing.T, sels ...promptbuilder.Selector) *promptbuilder.ByModel {
	t.Helper()
	overlays := make([]promptbuilder.Overlay, 0, len(sels))
	for _, sel := range sels {
		overlays = append(overlays, overlayFor(sel))
	}
	b, err := promptbuilder.NewByModel(
		promptbuilder.MustNewPrompt(overlayBase),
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
	case promptbuilder.ModelID(gemini4Model):
		return promptbuilder.NewOverlay("notes", sel, "notes for "+gemini4Model)
	case promptbuilder.ModelID(gemini3Model):
		return promptbuilder.NewOverlay("notes", sel, "notes for "+gemini3Model)
	case promptbuilder.Profile(model.PromptProfileGemini4):
		return promptbuilder.NewOverlay("notes", sel, "notes for gemini-4")
	}
	panic("overlayFor: no overlay text for " + sel.String())
}

// systemInstructionText is the text of a request body's systemInstruction,
// the generateContent and cachedContents bodies alike, or "" when it has none.
func systemInstructionText(t *testing.T, body []byte) string {
	t.Helper()
	var req struct {
		SystemInstruction *struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"systemInstruction"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("decoding a request: %v", err)
	}
	if req.SystemInstruction == nil {
		return ""
	}
	if len(req.SystemInstruction.Parts) != 1 {
		t.Fatalf("systemInstruction parts: got = %d, want = 1", len(req.SystemInstruction.Parts))
	}
	return req.SystemInstruction.Parts[0].Text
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

// failingResolver fails to resolve for every model.
type failingResolver struct{}

func (failingResolver) Resolve(string) (*promptbuilder.Prompt, promptbuilder.Variant, error) {
	return nil, "", errors.New("synthetic resolve failure")
}

// nilResolver resolves every model to no prompt and no error.
type nilResolver struct{}

func (nilResolver) Resolve(string) (*promptbuilder.Prompt, promptbuilder.Variant, error) {
	return nil, "", nil
}

// TestSystemInstructionsResolveForTheLogicalModel pins that a ByModel's
// overlay reaches only the model it names, that a routed model resolves
// against its logical model, that appended prompts follow the resolved text,
// and that the start-of-run log line names the variant.
func TestSystemInstructionsResolveForTheLogicalModel(t *testing.T) {
	notes := notesByModel(t, promptbuilder.ModelID(gemini4Model))
	contract := promptbuilder.MustNewPrompt("closing contract")
	for _, tc := range []struct {
		name        string
		opts        []execOption
		want        string
		wantVariant string
	}{{
		name:        "the model the overlay names gets the overlay",
		opts:        []execOption{googleexecutor.WithModel[errCapRequest, errCapResponse](gemini4Model), googleexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notes)},
		want:        "Fixed rules.\nnotes for " + gemini4Model,
		wantVariant: "notes=id:" + gemini4Model,
	}, {
		name:        "another model gets the slot default",
		opts:        []execOption{googleexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notes)},
		want:        "Fixed rules.\ndefault notes",
		wantVariant: "notes=default",
	}, {
		name: "a routed model resolves against its logical model",
		opts: []execOption{
			googleexecutor.WithRoutedModel[errCapRequest, errCapResponse]("opaque-provider-deployment", gemini4Model),
			googleexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notes),
		},
		want:        "Fixed rules.\nnotes for " + gemini4Model,
		wantVariant: "notes=id:" + gemini4Model,
	}, {
		name: "an appended prompt follows the resolved text",
		opts: []execOption{
			googleexecutor.WithModel[errCapRequest, errCapResponse](gemini4Model),
			googleexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notes),
			googleexecutor.WithAppendedSystemInstructions[errCapRequest, errCapResponse](contract),
		},
		want:        "Fixed rules.\nnotes for " + gemini4Model + "\n\nclosing contract",
		wantVariant: "notes=id:" + gemini4Model,
	}, {
		name: "an appended prompt applied first is replaced, and one applied after follows the resolved text",
		opts: []execOption{
			googleexecutor.WithAppendedSystemInstructions[errCapRequest, errCapResponse](contract),
			googleexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notes),
			googleexecutor.WithAppendedSystemInstructions[errCapRequest, errCapResponse](contract),
		},
		want:        "Fixed rules.\ndefault notes\n\nclosing contract",
		wantVariant: "notes=default",
	}, {
		name:        "a plain *Prompt has the empty variant",
		opts:        []execOption{googleexecutor.WithSystemInstructions[errCapRequest, errCapResponse](contract)},
		want:        "closing contract",
		wantVariant: "",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			url, rec := scriptedServer(t, nil, submitTurnJSON)
			opts := append([]execOption{
				googleexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
				googleexecutor.WithoutCacheControl[errCapRequest, errCapResponse](),
				googleexecutor.WithSubmitResultProvider[errCapRequest, errCapResponse](acceptingSubmit),
			}, tc.opts...)
			exec, err := googleexecutor.New[errCapRequest, errCapResponse](newTestClient(t, url), promptbuilder.MustNewPrompt("go"), opts...)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			var logs bytes.Buffer
			ctx := clog.WithLogger(t.Context(), clog.New(slog.NewJSONHandler(&logs, nil)))
			if _, err := exec.Execute(ctx, errCapRequest{}, nil); err != nil {
				t.Fatalf("Execute: %v", err)
			}

			if got, want := rec.count(), 1; got != want {
				t.Fatalf("requests: got = %d, want = %d", got, want)
			}
			if diff := cmp.Diff(tc.want, systemInstructionText(t, rec.all()[0])); diff != "" {
				t.Errorf("system instruction (-want, +got):\n%s", diff)
			}
			start := logLine(t, &logs, "Creating Google AI chat session")
			if got, ok := start["variant"]; !ok || got != tc.wantVariant {
				t.Errorf("start line variant: got = %v (present %t), want = %q", got, ok, tc.wantVariant)
			}
		})
	}
}

// logLine returns the first JSON log record in logs with the given message.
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
	t.Fatalf("no log line %q", msg)
	return nil
}

// all returns every request body received so far.
func (r *recordedBodies) all() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.bodies)
}

// TestSystemInstructionsResolvedOnce pins that New resolves the system
// instructions and nothing later does: two Execute calls, a park and a
// resume all send the prompt New resolved, and Resolve runs once.
func TestSystemInstructionsResolvedOnce(t *testing.T) {
	url, rec := scriptedServer(t, nil, submitTurnJSON, parkTurnJSON, submitTurnJSON)
	var mu sync.Mutex
	var lookups int
	tools := lookupTools(&lookups, &mu)
	resolver := &countingResolver{Resolver: notesByModel(t, promptbuilder.ModelID(gemini4Model))}
	exec := newSuspendExecutor(t, url,
		googleexecutor.WithModel[errCapRequest, errCapResponse](gemini4Model),
		googleexecutor.WithoutCacheControl[errCapRequest, errCapResponse](),
		googleexecutor.WithSystemInstructions[errCapRequest, errCapResponse](resolver),
	)

	if _, err := exec.Execute(t.Context(), errCapRequest{}, tools); err != nil {
		t.Fatalf("first Execute: %v", err)
	}
	susp := suspendOn(t, exec, tools)
	if _, err := exec.Resume(t.Context(), susp.Envelope, map[string]string{"ask#1": "v2"}, tools); err != nil {
		t.Fatalf("Resume: %v", err)
	}

	if got := resolver.calls.Load(); got != 1 {
		t.Errorf("Resolve calls: got = %d, want = 1", got)
	}
	if got, want := rec.count(), 3; got != want {
		t.Fatalf("requests: got = %d, want = %d", got, want)
	}
	for i, body := range rec.all() {
		if got, want := systemInstructionText(t, body), "Fixed rules.\nnotes for "+gemini4Model; got != want {
			t.Errorf("request %d system instruction: got = %q, want = %q", i+1, got, want)
		}
	}
}

// TestSystemInstructionsVariantDriftsTheDigest pins that the checkpoint digest
// covers the resolved system instruction: on one model, two ByModels that
// resolve different variants park with different digests, and a run parked
// under one resumes only on an executor that resolves the same variant.
func TestSystemInstructionsVariantDriftsTheDigest(t *testing.T) {
	url, rec := scriptedServer(t, nil, parkTurnJSON, parkTurnJSON, submitTurnJSON)
	var mu sync.Mutex
	var lookups int
	tools := lookupTools(&lookups, &mu)
	executorFor := func(sel promptbuilder.Selector) suspendExecutor {
		return newSuspendExecutor(t, url,
			googleexecutor.WithModel[errCapRequest, errCapResponse](gemini4Model),
			googleexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notesByModel(t, sel)),
		)
	}

	// The overlay for gemini3Model is dead on gemini4Model, so this ByModel
	// resolves the default variant there.
	overlaid, defaulted := executorFor(promptbuilder.ModelID(gemini4Model)), executorFor(promptbuilder.ModelID(gemini3Model))
	overlaidEnv, defaultedEnv := suspendOn(t, overlaid, tools).Envelope, suspendOn(t, defaulted, tools).Envelope

	if overlaidEnv.ConfigDigest == defaultedEnv.ConfigDigest {
		t.Fatalf("ConfigDigest: got %q for both variants, want two digests", overlaidEnv.ConfigDigest)
	}
	answers := map[string]string{"ask#1": "v2"}
	if _, err := defaulted.Resume(t.Context(), overlaidEnv, answers, tools); !errors.Is(err, checkpoint.ErrConfigDrift) {
		t.Errorf("Resume under another variant: got %v, want checkpoint.ErrConfigDrift", err)
	}
	if got, want := rec.count(), 2; got != want {
		t.Errorf("requests after the drifted resume: got = %d, want = %d (a drifted resume must send nothing)", got, want)
	}
	if _, err := overlaid.Resume(t.Context(), overlaidEnv, answers, tools); err != nil {
		t.Errorf("Resume under the same variant: %v", err)
	}
}

// TestSystemInstructionsNewErrors pins the errors New returns for system
// instructions: a nil *Prompt is still rejected, and a failed resolution
// names the logical model, not the wire model.
func TestSystemInstructionsNewErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		opt     execOption
		wantErr string
	}{{
		name:    "a nil *Prompt",
		opt:     googleexecutor.WithSystemInstructions[errCapRequest, errCapResponse]((*promptbuilder.Prompt)(nil)),
		wantErr: "system instructions prompt cannot be nil",
	}, {
		name:    "a nil Resolver",
		opt:     googleexecutor.WithSystemInstructions[errCapRequest, errCapResponse](nil),
		wantErr: "system instructions prompt cannot be nil",
	}, {
		name:    "a failed resolution",
		opt:     googleexecutor.WithSystemInstructions[errCapRequest, errCapResponse](failingResolver{}),
		wantErr: `resolving system instructions for model "` + gemini4Model + `": synthetic resolve failure`,
	}, {
		name:    "a resolver that returns no prompt",
		opt:     googleexecutor.WithSystemInstructions[errCapRequest, errCapResponse](nilResolver{}),
		wantErr: `resolving system instructions for model "` + gemini4Model + `": the resolver returned no prompt`,
	}, {
		name:    "a nil *ByModel",
		opt:     googleexecutor.WithSystemInstructions[errCapRequest, errCapResponse]((*promptbuilder.ByModel)(nil)),
		wantErr: `resolving system instructions for model "` + gemini4Model + `"`,
	}, {
		name:    "a ByModel not built with NewByModel",
		opt:     googleexecutor.WithSystemInstructions[errCapRequest, errCapResponse](&promptbuilder.ByModel{}),
		wantErr: `resolving system instructions for model "` + gemini4Model + `"`,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := googleexecutor.New[errCapRequest, errCapResponse](nil, promptbuilder.MustNewPrompt("go"),
				googleexecutor.WithRoutedModel[errCapRequest, errCapResponse]("opaque-provider-deployment", gemini4Model),
				tc.opt,
			)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("New error: got %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}

// cacheRecordingServer stands in for the Gemini API: it records the body of
// each cachedContents create, and answers every generateContent request with
// a submit turn.
func cacheRecordingServer(t *testing.T) (string, func() [][]byte) {
	t.Helper()
	var mu sync.Mutex
	var creates [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "cachedContents") {
			mu.Lock()
			creates = append(creates, body)
			mu.Unlock()
			_, _ = io.WriteString(w, cachedContentReply)
			return
		}
		_, _ = io.WriteString(w, submitTurnJSON)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() [][]byte {
		mu.Lock()
		defer mu.Unlock()
		return creates
	}
}

// TestSystemInstructionsCachedContentFollowsTheVariant pins that the context
// cache holds the resolved system instruction: one ByModel shared by
// executors for different models caches different text for different
// variants and the same text for the same variant. Gemini 4 ids take no
// explicit cache, so the overlay names a model id outside that profile.
func TestSystemInstructionsCachedContentFollowsTheVariant(t *testing.T) {
	notes := notesByModel(t, promptbuilder.ModelID(gemini3Model))
	cachedFor := func(t *testing.T, modelID string) string {
		t.Helper()
		url, creates := cacheRecordingServer(t)
		exec, err := googleexecutor.New[errCapRequest, errCapResponse](newTestClient(t, url), promptbuilder.MustNewPrompt("go"),
			googleexecutor.WithModel[errCapRequest, errCapResponse](modelID),
			googleexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
			googleexecutor.WithSubmitResultProvider[errCapRequest, errCapResponse](acceptingSubmit),
			googleexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notes),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := exec.Execute(t.Context(), errCapRequest{}, nil); err != nil {
			t.Fatalf("Execute: %v", err)
		}
		bodies := creates()
		if len(bodies) != 1 {
			t.Fatalf("cache creates: got = %d, want = 1", len(bodies))
		}
		return systemInstructionText(t, bodies[0])
	}

	overlaid, pro, preview := cachedFor(t, gemini3Model), cachedFor(t, "gemini-2.5-pro"), cachedFor(t, "gemini-3-flash-preview")
	if want := "Fixed rules.\nnotes for " + gemini3Model; overlaid != want {
		t.Errorf("cached system instruction for the overlay's model: got = %q, want = %q", overlaid, want)
	}
	if want := "Fixed rules.\ndefault notes"; pro != want || preview != want {
		t.Errorf("cached system instruction for the default variant: got %q and %q, want %q for both", pro, preview, want)
	}
}
