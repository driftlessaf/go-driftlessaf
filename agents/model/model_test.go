/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package model_test

import (
	"fmt"
	"testing"

	"chainguard.dev/driftlessaf/agents/effort"
	"chainguard.dev/driftlessaf/agents/model"
	"github.com/google/go-cmp/cmp"
)

func TestResolve(t *testing.T) {
	t.Parallel()

	fullScale := []effort.Level{effort.Low, effort.Medium, effort.High, effort.XHigh, effort.Max}
	preXHigh := []effort.Level{effort.Low, effort.Medium, effort.High, effort.Max}

	claudeNoEffort := model.Info{
		Backend:                model.BackendClaude,
		SamplingParams:         true,
		ExtendedThinkingBudget: true,
	}
	claudePreXHigh := model.Info{
		Backend:                model.BackendClaude,
		Efforts:                preXHigh,
		SamplingParams:         true,
		ExtendedThinkingBudget: true,
	}
	// claudeAdaptiveBudget is the Claude 4.6 surface, which takes both
	// adaptive thinking and the extended-thinking budget.
	claudeAdaptiveBudget := claudePreXHigh
	claudeAdaptiveBudget.AdaptiveThinking = true
	claudeAdaptive := model.Info{
		Backend:          model.BackendClaude,
		Efforts:          fullScale,
		AdaptiveThinking: true,
	}
	// claudeAutoToolChoice is the adaptive surface for models that also reject
	// a forced tool_choice: Fable 5.1 and 5.2, Mythos 5.2, Opus 5.5, and
	// Sonnet 5.5.
	claudeAutoToolChoice := claudeAdaptive
	claudeAutoToolChoice.AutomaticToolChoiceOnly = true
	// claudeNoToolReasoning is the auto-tool-choice surface for Fable 5.2,
	// Mythos 5.2 and the 5.5 models, which also leave the injected tool
	// reasoning parameter out.
	claudeNoToolReasoning := claudeAutoToolChoice
	claudeNoToolReasoning.OmitToolReasoning = true
	claudeOpus55 := claudeNoToolReasoning
	claudeOpus55.ContextWindow = 1_000_000
	// Mythos 5.1 is Fable 5.1 under another id, with its window listed.
	claudeMythos51 := claudeAutoToolChoice
	claudeMythos51.ContextWindow = 1_000_000
	claudeOpus48 := claudeAdaptive
	claudeOpus48.ContextWindow = 1_000_000
	claudeHaiku55 := claudeAdaptive
	claudeHaiku55.ContextWindow = 1_000_000
	claudeHaiku55.OmitToolReasoning = true
	geminiBudget := model.Info{
		Backend:         model.BackendGemini,
		Efforts:         fullScale,
		SamplingParams:  true,
		ThinkingControl: model.ThinkingControlBudget,
	}
	geminiLevel := model.Info{
		Backend:         model.BackendGemini,
		Efforts:         fullScale,
		SamplingParams:  true,
		ThinkingControl: model.ThinkingControlLevel,
	}
	// gemini4 is the Gemini 4 surface: thinking levels only, no explicit
	// context cache, long decodes up to the shared 1,048,576-token window,
	// tools without the injected reasoning parameter, and no thinking summaries.
	gemini4 := geminiLevel
	gemini4.NoThinkingBudget = true
	gemini4.SamplingParams = false
	gemini4.NoExplicitContextCache = true
	gemini4.MaxOutputTokens = 1_048_576
	gemini4.LongDecode = true
	gemini4.OmitToolReasoning = true
	gemini4.OmitThinkingSummaries = true
	gemini4Argon := gemini4
	gemini4Argon.ContextWindow = 1_048_576
	// Neon and Hydrogen also take the XHIGH thinking level.
	gemini4XHigh := gemini4Argon
	gemini4XHigh.XHighThinkingLevel = true
	openAICompat := model.Info{
		Backend:        model.BackendOpenAICompat,
		Efforts:        fullScale,
		SamplingParams: true,
	}
	openAICompatExplicitRoute := openAICompat
	openAICompatExplicitRoute.ExplicitRouteOnly = true
	systemOne := model.Info{Backend: model.BackendSystemOne}

	tests := []struct {
		id   string
		want model.Info
	}{
		// Backend routing shapes, including unknown ids.
		{"gemini-2.5-flash", geminiBudget},
		{"claude-fable-5", claudeAdaptive},
		{"claude-mythos-5-1", claudeMythos51},
		{"claude-fable-5-1", claudeAutoToolChoice},
		// Haiku 5.5 takes the adaptive surface but accepts a forced tool_choice.
		{"claude-haiku-5-5", claudeHaiku55},
		{"claude-haiku-5-5@default", claudeHaiku55},
		{"anthropic.claude-haiku-5-5", claudeHaiku55},
		{"claude-fable-5-1@default", claudeAutoToolChoice},
		{"anthropic.claude-fable-5-1", claudeAutoToolChoice},
		{"claude-fable-5-10", claudeAdaptive},
		{"claude-fable-5-2", claudeNoToolReasoning},
		{"claude-fable-5-2@default", claudeNoToolReasoning},
		{"anthropic.claude-fable-5-2", claudeNoToolReasoning},
		{"claude-fable-5-20", claudeAdaptive},
		{"claude-mythos-5-2", claudeNoToolReasoning},
		{"claude-mythos-5-2@default", claudeNoToolReasoning},
		{"anthropic.claude-mythos-5-2", claudeNoToolReasoning},
		{"claude-opus-5-5", claudeOpus55},
		{"claude-opus-5-5@default", claudeOpus55},
		{"claude-opus-5", claudeAdaptive},
		{"claude-sonnet-5-5", claudeNoToolReasoning},
		{"claude-sonnet-5-5@default", claudeNoToolReasoning},
		{"anthropic.claude-sonnet-5-5", claudeNoToolReasoning},
		{"anthropic.claude-sonnet-5", claudeAdaptive},
		{"anthropic.claude-sonnet-4-6", claudeAdaptiveBudget},
		{"meta/llama-3.3-70b-instruct-maas", openAICompat},
		{"mistralai/mistral-large", openAICompat},
		{"google/gemini-3.5-flash", openAICompat},
		{"gpt-4o", openAICompat},
		{"gpt-5", openAICompat},
		{"gpt-5.6-terra", openAICompat},
		{"GPT-5.6-TERRA", openAICompat},
		// xAI ids need an explicit route; the publisher match is
		// case-insensitive, like the backend routing shapes.
		{"xai/grok-4.7", openAICompatExplicitRoute},
		{"XAI/Grok-4.7", openAICompatExplicitRoute},
		// System One ids carry no parameter surface; aliases and versioned ids
		// resolve alike and the prefix match is case-insensitive.
		{"jev-latest", systemOne},
		{"jev-preview", systemOne},
		{"jev-1.13.0", systemOne},
		{"JEV-LATEST", systemOne},
		{"hopper", systemOne},
		{"decision-models/baseten-groundhog-latest", systemOne},
		{"decision-models/baseten-bison-latest", systemOne},
		{"decision-models/baseten-elephant-9b-latest", systemOne},
		{"decision-models/baseten-mammoth-27b-latest", systemOne},
		{"decision-models/baseten-joey-2b-latest", systemOne},
		{"another-publisher/groundhog", openAICompat},
		{"jev", model.Info{}},
		{"us.openai.gpt-5.6-terra", model.Info{}},
		{"text-bison", model.Info{}},
		{"", model.Info{}},
		// Backend routing is case-insensitive, matching the metaagent
		// dispatch. Capability tables match case-sensitively against the id
		// as given, mirroring the executors: an upper-cased Claude id misses
		// the exception prefixes and keeps the default surface, and an
		// upper-cased Gemini id has no parseable major version so it falls
		// back to the budget control.
		{"CLAUDE-FABLE-5", model.Info{
			Backend:                model.BackendClaude,
			Efforts:                fullScale,
			SamplingParams:         true,
			ExtendedThinkingBudget: true,
		}},
		{"Gemini-3-Pro", geminiBudget},
		// Claude ids that predate the effort parameter.
		{"claude-3-5-sonnet-20241022", claudeNoEffort},
		{"claude-3-5-haiku@20241022", claudeNoEffort},
		{"claude-haiku-4-5", claudeNoEffort},
		{"claude-haiku-4-5@20251001", claudeNoEffort},
		{"anthropic.claude-haiku-4-5", claudeNoEffort},
		{"claude-sonnet-4@default", claudeNoEffort},
		{"claude-sonnet-4-5", claudeNoEffort},
		{"claude-sonnet-4-5@20250929", claudeNoEffort},
		{"claude-opus-4@20250514", claudeNoEffort},
		{"claude-opus-4-1", claudeNoEffort},
		{"claude-opus-4-1@default", claudeNoEffort},
		{"claude-opus-4-1@20250805", claudeNoEffort},
		{"anthropic.claude-opus-4-1-20250805-v1:0", claudeNoEffort},
		{"anthropic.claude-sonnet-4-20250514-v1:0", claudeNoEffort},
		{"anthropic.claude-opus-4-20250514-v1:0", claudeNoEffort},
		// Claude ids that take effort but predate the xhigh level.
		{"claude-sonnet-4-6", claudeAdaptiveBudget},
		{"claude-sonnet-4-6@default", claudeAdaptiveBudget},
		{"claude-opus-4-5", claudePreXHigh},
		{"claude-opus-4-5@20251101", claudePreXHigh},
		{"claude-opus-4-6@default", claudeAdaptiveBudget},
		// Claude ids with the Opus 4.7 surface: full effort scale, sampling
		// params and extended-thinking budget removed.
		{"claude-opus-4-7", claudeAdaptive},
		{"claude-opus-4-8@default", claudeOpus48},
		{"claude-fable-5@default", claudeAdaptive},
		{"claude-mythos-5-1@default", claudeMythos51},
		{"claude-sonnet-5@20260301", claudeAdaptive},
		// Future Claude ids keep the newest surface by default; they miss
		// the sampling-removed table too, so those parameters stay accepted
		// until the id is verified to reject them.
		{"claude-sonnet-6", model.Info{
			Backend:                model.BackendClaude,
			Efforts:                fullScale,
			SamplingParams:         true,
			ExtendedThinkingBudget: true,
		}},
		// Opus 5 is a known 5-series model: it shares the adaptive-thinking
		// surface (sampling params and the thinking-budget param removed),
		// like Opus 4.8, Sonnet 5, and Fable 5.
		{"claude-opus-5", claudeAdaptive},
		// Gemini thinking-knob generations.
		{"gemini-1.5-pro", geminiBudget},
		{"gemini-2.5-pro", geminiBudget},
		{"gemini-3-pro-preview", geminiLevel},
		{"gemini-3.5-flash", geminiLevel},
		// A versionless id listed as a thinking-level model.
		{"gemini-pro-early-exp3", geminiLevel},
		{"gemini-4-argon", gemini4Argon},
		{"gemini-4-argon-cyber-permissive", gemini4Argon},
		{"gemini-4-neon", gemini4XHigh},
		{"gemini-4-neon-cyber-permissive", gemini4XHigh},
		{"gemini-4-hydrogen", gemini4XHigh},
		// A Gemini 4 id with no table entries takes the family surface, an
		// unknown context window and no XHIGH level, even next to a listed id.
		{"gemini-4-ultra", gemini4},
		{"gemini-4-carbon", gemini4},
		{"gemini-4-neon-exp", gemini4},
		// Unparseable Gemini versions fall back to the budget control.
		{"gemini-ultra", geminiBudget},
		{"gemini-exp-1206", geminiBudget},
	}
	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			t.Parallel()
			if diff := cmp.Diff(tt.want, model.Resolve(tt.id)); diff != "" {
				t.Errorf("Resolve(%q) mismatch (-want, +got):\n%s", tt.id, diff)
			}
		})
	}
}

func TestInfoSupportsEffort(t *testing.T) {
	t.Parallel()

	tests := []struct {
		id    string
		level effort.Level
		want  bool
	}{
		{"claude-fable-5", effort.XHigh, true},
		{"claude-fable-5", effort.Max, true},
		{"claude-opus-4-6", effort.XHigh, false},
		{"claude-opus-4-6", effort.Max, true},
		{"claude-sonnet-4-5", effort.High, false},
		{"claude-sonnet-4-5", effort.Low, false},
		{"gemini-2.5-flash", effort.Max, true},
		{"gemini-3-pro-preview", effort.XHigh, true},
		{"meta/llama-3.3-70b-instruct-maas", effort.XHigh, true},
		{"gpt-5.6-terra", effort.Low, true},
		{"gpt-5.6-terra", effort.Max, true},
		{"gpt-5.5-cyber-preview", effort.XHigh, true},
		{"gpt-5.5-cyber-preview", effort.Max, false},
		{"GPT-5.5-CYBER-PREVIEW", effort.Max, false},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s@%s", tt.id, tt.level), func(t *testing.T) {
			t.Parallel()
			if got := model.Resolve(tt.id).SupportsEffort(tt.level); got != tt.want {
				t.Errorf("Resolve(%q).SupportsEffort(%q) = %v, want %v", tt.id, tt.level, got, tt.want)
			}
		})
	}
}

// TestResolveContextWindow pins that only verified base ids report a window:
// a neighbouring id, an older family member or an unknown id reports 0, so an
// input budget cannot run on a guessed limit.
func TestResolveContextWindow(t *testing.T) {
	t.Parallel()

	tests := []struct {
		id   string
		want int64
	}{
		{"claude-opus-5-5", 1_000_000},
		{"claude-opus-5-5@default", 1_000_000},
		{"anthropic.claude-opus-5-5", 1_000_000},
		{"claude-opus-4-8", 1_000_000},
		{"claude-opus-4-8@20260101", 1_000_000},
		{"claude-opus-4-8-1", 0},
		{"claude-haiku-5-5", 1_000_000},
		{"claude-haiku-5-5@default", 1_000_000},
		{"claude-mythos-5-1", 1_000_000},
		{"claude-mythos-5-1@default", 1_000_000},
		{"claude-mythos-5", 0},
		{"claude-fable-5-1", 0},
		{"claude-opus-4-7", 0},
		{"claude-opus-5", 0},
		{"claude-sonnet-4-6", 0},
		{"claude-sonnet-5-5@default", 0},
		{"gemini-2.5-pro", 0},
		{"gemini-4-neon", 1_048_576},
		{"gemini-4-neon-cyber-permissive", 1_048_576},
		{"gemini-4-hydrogen", 1_048_576},
		{"gemini-4-neon-exp", 0},
		{"made-up-model-7", 0},
	}
	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			t.Parallel()
			if got := model.Resolve(tt.id).ContextWindow; got != tt.want {
				t.Errorf("Resolve(%q).ContextWindow: got = %d, want = %d", tt.id, got, tt.want)
			}
		})
	}
}

// TestResolveXHighThinkingLevel pins which models take the XHIGH thinking
// level: only listed ids, so a Gemini 4 id that stops at HIGH, a Gemini 3 id,
// a neighbouring id and a non-Gemini id all report false.
func TestResolveXHighThinkingLevel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		id   string
		want bool
	}{
		{"gemini-4-neon", true},
		{"gemini-4-neon-cyber-permissive", true},
		{"gemini-4-hydrogen", true},
		{"gemini-4-argon", false},
		{"gemini-4-argon-cyber-permissive", false},
		{"gemini-4-carbon", false},
		{"gemini-4-neon-exp", false},
		{"gemini-3.8-flash", false},
		{"gemini-2.5-pro", false},
		{"claude-opus-5-5", false},
	}
	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			t.Parallel()
			if got := model.Resolve(tt.id).XHighThinkingLevel; got != tt.want {
				t.Errorf("Resolve(%q).XHighThinkingLevel: got = %t, want = %t", tt.id, got, tt.want)
			}
		})
	}
}
