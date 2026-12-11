/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package claudeexecutor_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"chainguard.dev/driftlessaf/agents/checkpoint"
	"chainguard.dev/driftlessaf/agents/executor/claudeexecutor"
	"chainguard.dev/driftlessaf/agents/model"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/toolcall/claudetool"
	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/google/go-cmp/cmp"
)

type (
	execOption = claudeexecutor.Option[errCapRequest, errCapResponse]
	execTools  = map[string]claudetool.Metadata[errCapResponse]
)

// overlayBase is the base every test ByModel shares: one fixed line and the
// notes slot.
const overlayBase = "Fixed rules.\n{{notes}}"

// notesByModel returns overlayBase with the notes slot's default, "default
// notes", and one overlay per selector, whose text is the selector's string.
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
	case promptbuilder.ModelID(configuredModel):
		return promptbuilder.NewOverlay("notes", sel, "notes for "+configuredModel)
	case promptbuilder.ModelID(fallbackModel):
		return promptbuilder.NewOverlay("notes", sel, "notes for "+fallbackModel)
	case promptbuilder.Profile(model.PromptProfileClaude55):
		return promptbuilder.NewOverlay("notes", sel, "notes for claude-5-5")
	}
	panic("overlayFor: no overlay text for " + sel.String())
}

// systemBlocks decodes a request body's system blocks.
func systemBlocks(t *testing.T, body []byte) []map[string]any {
	t.Helper()
	var req struct {
		System []map[string]any `json:"system"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("decoding a request: %v", err)
	}
	return req.System
}

// systemText is a request body's system prompt, or "" when it has none.
func systemText(t *testing.T, body []byte) string {
	t.Helper()
	blocks := systemBlocks(t, body)
	if len(blocks) == 0 {
		return ""
	}
	if len(blocks) != 1 {
		t.Fatalf("system blocks: got = %d, want = 1", len(blocks))
	}
	text, _ := blocks[0]["text"].(string)
	return text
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

// failingResolver fails to resolve for the model it names, and resolves every
// other model to a fixed prompt.
type failingResolver struct{ model string }

func (f failingResolver) Resolve(logicalModel string) (*promptbuilder.Prompt, promptbuilder.Variant, error) {
	if logicalModel == f.model {
		return nil, "", errors.New("synthetic resolve failure")
	}
	return promptbuilder.MustNewPrompt("resolved"), "", nil
}

// nilResolver resolves every model to no prompt and no error.
type nilResolver struct{}

func (nilResolver) Resolve(string) (*promptbuilder.Prompt, promptbuilder.Variant, error) {
	return nil, "", nil
}

// TestSystemInstructionsResolveForTheLogicalModel pins that a ByModel's
// overlay reaches only the model it names, that appended prompts follow the
// resolved text, and that the system block keeps its cache marker.
func TestSystemInstructionsResolveForTheLogicalModel(t *testing.T) {
	notes := notesByModel(t, promptbuilder.ModelID(configuredModel))
	contract := promptbuilder.MustNewPrompt("closing contract")
	for _, tc := range []struct {
		name  string
		model string
		opts  []execOption
		want  string
	}{{
		name:  "the model the overlay names gets the overlay",
		model: configuredModel,
		opts:  []execOption{claudeexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notes)},
		want:  "Fixed rules.\nnotes for " + configuredModel,
	}, {
		name:  "another model gets the slot default",
		model: fallbackModel,
		opts:  []execOption{claudeexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notes)},
		want:  "Fixed rules.\ndefault notes",
	}, {
		name:  "a routed model resolves against its logical model",
		model: "",
		opts: []execOption{
			claudeexecutor.WithRoutedModel[errCapRequest, errCapResponse]("opaque-provider-deployment", configuredModel),
			claudeexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notes),
		},
		want: "Fixed rules.\nnotes for " + configuredModel,
	}, {
		name:  "an appended prompt follows the resolved text",
		model: configuredModel,
		opts: []execOption{
			claudeexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notes),
			claudeexecutor.WithAppendedSystemInstructions[errCapRequest, errCapResponse](contract),
		},
		want: "Fixed rules.\nnotes for " + configuredModel + "\n\nclosing contract",
	}, {
		name:  "an appended prompt applied first still follows the resolved text",
		model: fallbackModel,
		opts: []execOption{
			claudeexecutor.WithAppendedSystemInstructions[errCapRequest, errCapResponse](contract),
			claudeexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notes),
			claudeexecutor.WithAppendedSystemInstructions[errCapRequest, errCapResponse](contract),
		},
		want: "Fixed rules.\ndefault notes\n\nclosing contract",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			client, requests := newExecTestClient(t, func(int) []string { return answerTurn })
			opts := []execOption{claudeexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0))}
			if tc.model != "" {
				opts = append(opts, claudeexecutor.WithModel[errCapRequest, errCapResponse](tc.model))
			}
			exec, err := claudeexecutor.New[errCapRequest, errCapResponse](client, promptbuilder.MustNewPrompt("go"), append(opts, tc.opts...)...)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if _, err := exec.Execute(t.Context(), errCapRequest{}, nil); err != nil {
				t.Fatalf("Execute: %v", err)
			}

			reqs := requests()
			if len(reqs) != 1 {
				t.Fatalf("requests: got = %d, want = 1", len(reqs))
			}
			if diff := cmp.Diff(tc.want, systemText(t, reqs[0])); diff != "" {
				t.Errorf("system prompt (-want, +got):\n%s", diff)
			}
			if _, ok := systemBlocks(t, reqs[0])[0]["cache_control"]; !ok {
				t.Error("system block: got no cache_control, want the system breakpoint")
			}
		})
	}
}

// TestSystemInstructionsResolvedOnce pins that New resolves the system
// instructions and nothing later does: two Execute calls, a park and a
// resume all send the prompt New resolved, and Resolve runs once.
func TestSystemInstructionsResolvedOnce(t *testing.T) {
	srv := newValidatingAnthropicServer(t, func(n int, _ []byte) []string {
		if n == 2 {
			return wrapTurn("msg_ask", toolUseBlockSSE(t, 0, "toolu_ask", askAFriendToolName, map[string]any{"question": "ship it?"})...)
		}
		return answerTurn
	})
	var bodies [][]byte
	client := anthropic.NewClient(
		option.WithBaseURL(srv.URL),
		option.WithAPIKey("test"),
		option.WithMaxRetries(0),
		option.WithMiddleware(captureBodies(&bodies)),
	)
	resolver := &countingResolver{Resolver: notesByModel(t, promptbuilder.ModelID(configuredModel))}
	exec, err := claudeexecutor.New[errCapRequest, errCapResponse](client, promptbuilder.MustNewPrompt("go"),
		claudeexecutor.WithModel[errCapRequest, errCapResponse](configuredModel),
		claudeexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
		claudeexecutor.WithSuspendTool[errCapRequest, errCapResponse](askAFriendProvider()),
		claudeexecutor.WithSystemInstructions[errCapRequest, errCapResponse](resolver),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if _, err := exec.Execute(t.Context(), errCapRequest{}, execTools{}); err != nil {
		t.Fatalf("first Execute: %v", err)
	}
	_, err = exec.Execute(t.Context(), errCapRequest{}, execTools{})
	susp, ok := checkpoint.AsSuspension(err)
	if !ok {
		t.Fatalf("second Execute: got %v, want a *checkpoint.Suspension", err)
	}
	resumer := exec.(claudeexecutor.Resumer[errCapRequest, errCapResponse])
	if _, err := resumer.Resume(t.Context(), susp.Envelope, map[string]string{"toolu_ask": "yes"}, execTools{}); err != nil {
		t.Fatalf("Resume: %v", err)
	}

	if got := resolver.calls.Load(); got != 1 {
		t.Errorf("Resolve calls: got = %d, want = 1", got)
	}
	if len(bodies) != 3 {
		t.Fatalf("requests: got = %d, want = 3", len(bodies))
	}
	for i, body := range bodies {
		if got, want := systemText(t, body), "Fixed rules.\nnotes for "+configuredModel; got != want {
			t.Errorf("request %d system prompt: got = %q, want = %q", i+1, got, want)
		}
	}
}

// captureBodies records each request body the client sends, in order.
func captureBodies(bodies *[][]byte) option.Middleware {
	return func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		*bodies = append(*bodies, body)
		req.Body = io.NopCloser(bytes.NewReader(body))
		return next(req)
	}
}

// TestSystemInstructionsVariantDriftsTheDigest pins that the checkpoint digest
// covers the resolved system prompt: on one model, two ByModels that resolve
// different variants park with different digests, and a run parked under one
// resumes only on an executor that resolves the same variant.
func TestSystemInstructionsVariantDriftsTheDigest(t *testing.T) {
	park := func(t *testing.T, client anthropic.Client, resolver promptbuilder.Resolver) (claudeexecutor.Resumer[errCapRequest, errCapResponse], checkpoint.Envelope) {
		t.Helper()
		exec, err := claudeexecutor.New[errCapRequest, errCapResponse](client, promptbuilder.MustNewPrompt("go"),
			claudeexecutor.WithModel[errCapRequest, errCapResponse](configuredModel),
			claudeexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
			claudeexecutor.WithSuspendTool[errCapRequest, errCapResponse](askAFriendProvider()),
			claudeexecutor.WithSystemInstructions[errCapRequest, errCapResponse](resolver),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = exec.Execute(t.Context(), errCapRequest{}, execTools{})
		susp, ok := checkpoint.AsSuspension(err)
		if !ok {
			t.Fatalf("Execute: got %v, want a *checkpoint.Suspension", err)
		}
		return exec.(claudeexecutor.Resumer[errCapRequest, errCapResponse]), susp.Envelope
	}
	srv := newValidatingAnthropicServer(t, func(_ int, body []byte) []string {
		if strings.Contains(string(body), "BEGIN HUMAN ANSWER") {
			return answerTurn
		}
		return wrapTurn("msg_ask", toolUseBlockSSE(t, 0, "toolu_ask", askAFriendToolName, map[string]any{"question": "ship it?"})...)
	})
	client := anthropic.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))

	// The overlay for the fallback model is dead on configuredModel, so this
	// ByModel resolves the default variant there.
	overlaid, overlaidEnv := park(t, client, notesByModel(t, promptbuilder.ModelID(configuredModel)))
	defaulted, defaultedEnv := park(t, client, notesByModel(t, promptbuilder.ModelID(fallbackModel)))

	if overlaidEnv.ConfigDigest == defaultedEnv.ConfigDigest {
		t.Fatalf("ConfigDigest: got %q for both variants, want two digests", overlaidEnv.ConfigDigest)
	}
	answers := map[string]string{"toolu_ask": "yes"}
	if _, err := defaulted.Resume(t.Context(), overlaidEnv, answers, execTools{}); !errors.Is(err, checkpoint.ErrConfigDrift) {
		t.Errorf("Resume under another variant: got %v, want checkpoint.ErrConfigDrift", err)
	}
	if _, err := overlaid.Resume(t.Context(), overlaidEnv, answers, execTools{}); err != nil {
		t.Errorf("Resume under the same variant: %v", err)
	}
}

// TestSystemInstructionsNewErrors pins the errors New returns for system
// instructions: a nil *Prompt is still rejected, and a failed resolution,
// the configured model's or the refusal fallback's, names the model.
func TestSystemInstructionsNewErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		opt     execOption
		wantErr string
	}{{
		name:    "a nil *Prompt",
		opt:     claudeexecutor.WithSystemInstructions[errCapRequest, errCapResponse]((*promptbuilder.Prompt)(nil)),
		wantErr: "system instructions prompt cannot be nil",
	}, {
		name:    "a nil Resolver",
		opt:     claudeexecutor.WithSystemInstructions[errCapRequest, errCapResponse](nil),
		wantErr: "system instructions prompt cannot be nil",
	}, {
		name:    "a failed resolution",
		opt:     claudeexecutor.WithSystemInstructions[errCapRequest, errCapResponse](failingResolver{model: configuredModel}),
		wantErr: `resolving system instructions for model "` + configuredModel + `": synthetic resolve failure`,
	}, {
		name:    "a resolver that returns no prompt",
		opt:     claudeexecutor.WithSystemInstructions[errCapRequest, errCapResponse](nilResolver{}),
		wantErr: `resolving system instructions for model "` + configuredModel + `": the resolver returned no prompt`,
	}, {
		name:    "a nil *ByModel",
		opt:     claudeexecutor.WithSystemInstructions[errCapRequest, errCapResponse]((*promptbuilder.ByModel)(nil)),
		wantErr: `resolving system instructions for model "` + configuredModel + `"`,
	}, {
		name:    "a ByModel not built with NewByModel",
		opt:     claudeexecutor.WithSystemInstructions[errCapRequest, errCapResponse](&promptbuilder.ByModel{}),
		wantErr: `resolving system instructions for model "` + configuredModel + `"`,
	}, {
		name:    "a failed resolution for the refusal fallback",
		opt:     claudeexecutor.WithSystemInstructions[errCapRequest, errCapResponse](failingResolver{model: fallbackModel}),
		wantErr: `resolving system instructions for refusal fallback "` + fallbackModel + `": synthetic resolve failure`,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			client := anthropic.NewClient(option.WithAPIKey("test"))
			_, err := claudeexecutor.New[errCapRequest, errCapResponse](client, promptbuilder.MustNewPrompt("go"),
				claudeexecutor.WithModel[errCapRequest, errCapResponse](configuredModel),
				claudeexecutor.WithRefusalFallback[errCapRequest, errCapResponse](claudeexecutor.RefusalFallback{
					Messages:        client.Messages,
					ProviderModelID: fallbackModel,
				}),
				tc.opt,
			)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("New error: got %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}

// TestSystemInstructionsRefusalFallbackVariant pins that a refusal fallback
// sends the configured model's resolved system prompt, and that Execute warns
// when the fallback's model would have resolved a different variant.
func TestSystemInstructionsRefusalFallbackVariant(t *testing.T) {
	const warning = "refusal fallback would resolve a different system instructions variant"
	for _, tc := range []struct {
		name         string
		sel          promptbuilder.Selector
		wantSystem   string
		wantWarning  bool
		wantFallback string // the start line's fallback_variant, "" for none
	}{{
		name:       "a profile overlay both models share warns of nothing",
		sel:        promptbuilder.Profile(model.PromptProfileClaude55),
		wantSystem: "Fixed rules.\nnotes for claude-5-5",
	}, {
		name:         "an overlay for the configured model only warns",
		sel:          promptbuilder.ModelID(configuredModel),
		wantSystem:   "Fixed rules.\nnotes for " + configuredModel,
		wantWarning:  true,
		wantFallback: "notes=default",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			client, configuredRequests := newExecTestClient(t, scriptedTurns(t, "configured", "r"))
			fallbackClient, fallbackRequests := newExecTestClient(t, scriptedTurns(t, "fallback", "a"))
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
			var logs bytes.Buffer
			if _, err := exec.Execute(clogJSON(t, &logs), errCapRequest{}, nil); err != nil {
				t.Fatalf("Execute: %v", err)
			}

			configured, fallback := configuredRequests(), fallbackRequests()
			if len(configured) != 1 || len(fallback) != 1 {
				t.Fatalf("requests: got %d configured and %d fallback, want 1 of each", len(configured), len(fallback))
			}
			for name, body := range map[string][]byte{"configured": configured[0], "fallback": fallback[0]} {
				if got := systemText(t, body); got != tc.wantSystem {
					t.Errorf("%s request system prompt: got = %q, want = %q", name, got, tc.wantSystem)
				}
			}

			var warnings int
			var start map[string]any
			for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
				var rec map[string]any
				if err := json.Unmarshal([]byte(line), &rec); err != nil {
					t.Fatalf("decoding log line %q: %v", line, err)
				}
				switch msg, _ := rec["msg"].(string); {
				case strings.HasPrefix(msg, warning):
					warnings++
				case msg == "Starting Claude agent execution":
					start = rec
				}
			}
			wantWarnings := 0
			if tc.wantWarning {
				wantWarnings = 1
			}
			if got, want := warnings, wantWarnings; got != want {
				t.Errorf("variant warnings: got = %d, want = %d", got, want)
			}
			if start == nil {
				t.Fatal("no start-of-run log line")
			}
			if got, want := start["variant"], "notes="+tc.sel.String(); got != want {
				t.Errorf("start line variant: got = %v, want = %q", got, want)
			}
			got, _ := start["fallback_variant"].(string)
			if got != tc.wantFallback {
				t.Errorf("start line fallback_variant: got = %q, want = %q", got, tc.wantFallback)
			}
		})
	}
}
