/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package model

import (
	"slices"
	"strconv"
	"strings"

	"chainguard.dev/driftlessaf/agents/effort"
)

// Backend identifies the provider surface a model id routes to.
type Backend string

const (
	// BackendClaude covers ids with the "claude-" prefix and AWS Bedrock's
	// corresponding "anthropic.claude-" prefix.
	BackendClaude Backend = "claude"
	// BackendGemini covers ids with the "gemini-" prefix, served by the
	// Google Generative AI API.
	BackendGemini Backend = "gemini"
	// BackendOpenAICompat covers "gpt-*", "ergo-*" and "publisher/model" ids,
	// served by an OpenAI-compatible endpoint.
	BackendOpenAICompat Backend = "openai-compat"
	// BackendSystemOne covers Jev ids and Hopper: models that answer typed
	// questions with calibrated probabilities
	// and take none of the conversational request parameters.
	BackendSystemOne Backend = "system-one"
	// BackendUnknown is the zero value, for ids that match no known routing
	// shape.
	BackendUnknown Backend = ""
)

// ThinkingControl identifies which generation of Gemini thinking knob a
// model takes.
type ThinkingControl string

const (
	// ThinkingControlNone marks backends without a Gemini-style knob.
	ThinkingControlNone ThinkingControl = ""
	// ThinkingControlBudget marks Gemini models before 3.x, which take a
	// thinkingBudget token count.
	ThinkingControlBudget ThinkingControl = "budget"
	// ThinkingControlLevel marks Gemini 3.x and later, which take a discrete
	// thinkingLevel enum.
	ThinkingControlLevel ThinkingControl = "level"
)

// PromptProfile names a group of models that take the same prompt text. A
// prompt overlay can target a profile instead of listing each model id.
type PromptProfile string

const (
	// PromptProfileNone is the zero value, for ids in no profile.
	PromptProfileNone PromptProfile = ""
	// PromptProfileClaude52 covers Fable 5.2 and Mythos 5.2.
	PromptProfileClaude52 PromptProfile = "claude-5-2"
	// PromptProfileClaude55 covers Opus 5.5, Sonnet 5.5 and Haiku 5.5.
	PromptProfileClaude55 PromptProfile = "claude-5-5"
	// PromptProfileGemini4 covers every id with the Gemini 4 request surface.
	PromptProfileGemini4 PromptProfile = "gemini-4"
)

// Info describes the provider-side capabilities of a model.
type Info struct {
	// Backend is the provider surface the model id routes to.
	Backend Backend
	// Efforts lists the effort levels the provider accepts natively; empty
	// means the effort parameter is unsupported.
	Efforts []effort.Level
	// SamplingParams reports whether temperature/top_p/top_k are accepted.
	SamplingParams bool
	// ExtendedThinkingBudget reports whether the Claude thinking.budget_tokens
	// parameter is accepted.
	ExtendedThinkingBudget bool
	// AdaptiveThinking reports whether the Claude thinking.type="adaptive"
	// parameter is accepted. Models that predate it return a 400.
	AdaptiveThinking bool
	// AutomaticToolChoiceOnly reports that tool use cannot be forced to a
	// specific tool (or to any tool). Callers must prompt with auto selection.
	AutomaticToolChoiceOnly bool
	// ThinkingControl is the Gemini thinking-knob generation the model takes.
	ThinkingControl ThinkingControl
	// XHighThinkingLevel reports that a thinking-level model accepts the
	// XHIGH thinking level, one step above HIGH. Other thinking-level models
	// accept HIGH at most.
	XHighThinkingLevel bool
	// ContextWindow is the serving context window in tokens, covering input
	// and output together. Zero means unknown: callers that enforce an input
	// budget must supply the window themselves.
	ContextWindow int64
	// ExplicitRouteOnly reports that the model must be constructed from a
	// route that names its protocol. Only OpenAI Responses preserves these
	// models' native effort scale; Chat Completions maps xhigh and max to
	// high. A constructor that infers the protocol from the id shape must
	// reject them rather than pick one.
	ExplicitRouteOnly bool
	// NoThinkingBudget reports that a thinking-level model rejects the
	// thinkingBudget parameter with a 400 instead of mapping it to a level.
	NoThinkingBudget bool
	// NoExplicitContextCache reports that the provider rejects explicit
	// context caches (Vertex AI CachedContent). Shared prompt prefixes are
	// still cached implicitly.
	NoExplicitContextCache bool
	// MaxOutputTokens is the largest output-token limit a request may set.
	// Zero means unknown: callers keep their own cap.
	MaxOutputTokens int64
	// LongDecode reports that the provider continues a generation past its
	// per-request output cap across requests, linked by a continuation token,
	// up to MaxOutputTokens.
	LongDecode bool
	// OmitToolReasoning reports that tool schemas should leave out the
	// reasoning parameter driftlessaf injects into every tool. On the Claude
	// models that set it, asking for reasoning in a tool input draws
	// reasoning_extraction refusals, a category with no fallback model. Gemini
	// 4 models think before every call, so the parameter repeats that thinking
	// as output tokens the model must generate and later turns replay.
	// See: https://platform.claude.com/docs/en/build-with-claude/refusals-and-fallback#keep-reasoning-in-thinking-blocks
	OmitToolReasoning bool
	// OmitThinkingSummaries reports that requests should not ask for thinking
	// summaries unless the caller opts in. The summaries only reach traces, and
	// on Gemini 4 generating them adds model time to every turn.
	OmitThinkingSummaries bool
	// PromptProfile is the group of models that take the same prompt text as
	// this one. PromptProfileNone means the id is in no profile.
	PromptProfile PromptProfile
}

// SupportsEffort reports whether the provider accepts the effort level
// natively for this model.
func (i Info) SupportsEffort(l effort.Level) bool {
	return slices.Contains(i.Efforts, l)
}

// fullEfforts is the complete provider-neutral scale. Claude models with the
// Opus 4.7 effort surface accept every level natively; the Gemini and OpenAI
// Chat Completions executors map the whole scale onto their own controls. The
// OpenAI Responses executor sends the level unchanged.
var fullEfforts = []effort.Level{effort.Low, effort.Medium, effort.High, effort.XHigh, effort.Max}

// preXHighEfforts is the scale accepted by effort-capable Claude models that
// predate the "xhigh" level.
var preXHighEfforts = []effort.Level{effort.Low, effort.Medium, effort.High, effort.Max}

// noMaxEfforts is the scale for models whose provider rejects "max".
var noMaxEfforts = []effort.Level{effort.Low, effort.Medium, effort.High, effort.XHigh}

// openAIEffortOverrides maps lower-cased OpenAI model ids to the levels the
// provider accepts when that differs from fullEfforts. Keys are exact ids.
var openAIEffortOverrides = map[string][]effort.Level{
	// OpenAI's Responses API rejects "max" for gpt-5.5-cyber-preview. It
	// also accepts "none", which has no provider-neutral level.
	"gpt-5.5-cyber-preview": noMaxEfforts,
}

// samplingParamsRemovedPrefixes lists Claude id prefixes for which the
// Anthropic API removed the sampling parameters (temperature, top_p, top_k)
// AND the extended-thinking budget parameter (thinking.type="enabled",
// budget_tokens=N) in favor of adaptive thinking. Opus 4.7 introduced this
// surface; Opus 4.8, Opus 5, Sonnet 5, Fable 5, and Haiku 5.5 share it.
// See: https://platform.claude.com/docs/en/about-claude/models/whats-new-claude-4-7#sampling-parameters-removed
// automaticToolChoiceOnlyModels are the Claude base ids (the part before any
// "@" suffix) that reject a forced tool_choice.
var automaticToolChoiceOnlyModels = []string{
	"claude-fable-5-1",
	// The same model as Fable 5.1 under the Project Glasswing id.
	"claude-mythos-5-1",
	"claude-fable-5-2",
	// The same model as Fable 5.2 under the Project Glasswing id.
	"claude-mythos-5-2",
	"claude-opus-5-5",
	"claude-sonnet-5-5",
	"claude-opus-5-6",
	"claude-sonnet-5-6",
}

// contextWindows maps base ids to verified serving context windows. Keys are
// exact base ids, not prefixes, so a new model reports an unknown window
// until its limit is verified rather than inheriting a neighbour's.
var contextWindows = map[string]int64{
	"claude-opus-4-8":  1_000_000,
	"claude-opus-5-5":  1_000_000,
	"claude-haiku-5-5": 1_000_000,
	// The default window on every platform, with no beta header. Verified
	// 2026-12-21 against Vertex AI (global), which rejects a longer prompt with
	// "prompt is too long: N tokens > 1000000 maximum". For Bedrock, AWS's
	// model cards document the same window.
	// See: https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-anthropic-claude-opus-5-6.html
	// See: https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-anthropic-claude-sonnet-5-6.html
	"claude-opus-5-6":   1_000_000,
	"claude-sonnet-5-6": 1_000_000,
	// The vendor-documented window, which is also the default on every
	// platform that serves the model. A deployment served a smaller window
	// passes it through WithInputBudget.
	// See: https://platform.claude.com/docs/en/build-with-claude/context-windows#context-window-sizes-by-model
	"claude-mythos-5-1":               1_000_000,
	"claude-mythos-5-2":               1_000_000,
	"gemini-4-argon":                  1_048_576,
	"gemini-4-argon-cyber-permissive": 1_048_576,
	"gemini-4-hydrogen":               1_048_576,
	"gemini-4-neon":                   1_048_576,
	"gemini-4-neon-cyber-permissive":  1_048_576,
	// The window Google documents for Gemini Helium on Vertex AI.
	// See: https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/guides/gemini-helium
	"gemini-helium": 1_048_576,
	// Probed 2026-12-18 against Vertex AI (global): a prompt of 1,040,039
	// tokens is accepted and one of 1,060,040 is refused with "exceeds the
	// maximum number of tokens allowed (1048576)".
	"gemini-titanium": 1_048_576,
	// The window that AWS's model card documents for Amazon Ergo 1.0 on
	// Bedrock.
	// See: https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-amazon-ergo-1-0.html
	"ergo-1.0": 1_000_000,
}

// maxOutputTokens maps exact ids to verified output-token limits. Like
// contextWindows, its keys are exact ids, not prefixes, and an unlisted id
// reports 0, which means unknown. Gemini 4 ids take their limit from the
// family instead.
var maxOutputTokens = map[string]int64{
	// The limit that AWS's model card documents for Amazon Ergo 1.0 on
	// Bedrock.
	// See: https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-amazon-ergo-1-0.html
	"ergo-1.0": 131_072,
}

var samplingParamsRemovedPrefixes = []string{
	"claude-opus-4-7",
	"claude-opus-4-8",
	"claude-opus-5",
	"claude-fable-5",
	"claude-sonnet-5",
	"claude-haiku-5",
	// Verified 2026-09-07 against Vertex (us): claude-mythos-5-1 returns
	// "`temperature` is deprecated for this model"; output_config.effort works.
	"claude-mythos-5",
}

// adaptiveThinkingBudgetPrefixes lists Claude id prefixes that accept both
// adaptive thinking and the extended-thinking budget. Models outside
// samplingParamsRemovedPrefixes and this list take the budget only.
// See: https://platform.claude.com/docs/en/build-with-claude/thinking
var adaptiveThinkingBudgetPrefixes = []string{
	"claude-opus-4-6",
	"claude-sonnet-4-6",
}

// omitToolReasoningModels are the Claude base ids (the part before any "@"
// suffix) that set Info.OmitToolReasoning.
var omitToolReasoningModels = []string{
	"claude-opus-5-5",
	"claude-sonnet-5-5",
	"claude-haiku-5-5",
	"claude-opus-5-6",
	"claude-sonnet-5-6",
	"claude-fable-5-2",
	"claude-mythos-5-2",
}

// claudePromptProfiles maps Claude base ids to their prompt profile. Keys are
// exact base ids, not prefixes: models of one family can need different
// prompt text, so a new model joins a profile only when someone adds it.
var claudePromptProfiles = map[string]PromptProfile{
	"claude-fable-5-2": PromptProfileClaude52,
	// The same model as Fable 5.2 under the Project Glasswing id.
	"claude-mythos-5-2": PromptProfileClaude52,
	"claude-opus-5-5":   PromptProfileClaude55,
	"claude-sonnet-5-5": PromptProfileClaude55,
	"claude-haiku-5-5":  PromptProfileClaude55,
}

// noEffortModelPrefixes lists Claude id prefixes that predate the effort
// parameter (output_config.effort): the API returns a 400 when it is set.
// Unlisted ids — including future ones — are assumed effort-capable, so a
// freshly released model keeps the newest surface by default and this list
// only grows when a model is verified to reject the parameter. An entry
// leaves the list only after the Claude API, Vertex AI and Bedrock have all
// retired its models: the partner platforms keep models past the Claude API
// date, so "claude-3" still covers claude-3-5-haiku on Vertex AI. The dated
// Sonnet 4 and Opus 4 prefixes match the Bedrock ids after Resolve strips
// "anthropic.".
var noEffortModelPrefixes = []string{
	"claude-3",
	"claude-haiku-4",
	"claude-sonnet-4@",
	"claude-sonnet-4-20250514",
	"claude-sonnet-4-5",
	"claude-opus-4@",
	"claude-opus-4-20250514",
	"claude-opus-4-1",
}

// preXHighEffortModelPrefixes lists effort-capable Claude id prefixes that
// predate the "xhigh" level and accept low|medium|high|max only. xhigh
// arrived with the Opus 4.7 surface; the API rejects it on these models with
// a 400 naming the accepted values.
var preXHighEffortModelPrefixes = []string{
	"claude-sonnet-4-6",
	"claude-opus-4-5",
	"claude-opus-4-6",
}

// explicitRouteOnlyPrefixes lists the lower-cased "publisher/" prefixes whose
// models set Info.ExplicitRouteOnly. They match case-insensitively, like the
// backend routing shapes, because they gate routing rather than a request
// parameter.
var explicitRouteOnlyPrefixes = []string{
	"xai/",
}

// Resolve returns the capability Info for the given model id. The backend is
// determined from the id's routing shape, matching prefixes
// case-insensitively; ids that match no known shape resolve to the zero Info
// (BackendUnknown, no capabilities).
func Resolve(id string) Info {
	lower := strings.ToLower(id)
	switch {
	case strings.HasPrefix(lower, "gemini-"):
		return geminiInfo(id)
	case strings.HasPrefix(lower, "anthropic.claude-"):
		return claudeInfo(strings.TrimPrefix(id, "anthropic."))
	case strings.HasPrefix(lower, "claude-"):
		return claudeInfo(id)
	case strings.HasPrefix(lower, "jev-"), lower == "hopper", strings.HasPrefix(lower, "decision-models/baseten-"):
		// System One has no effort, sampling, or thinking surface: the request
		// is state plus typed questions, so Info carries only the backend.
		return Info{Backend: BackendSystemOne}
	case strings.HasPrefix(lower, "gpt-"), strings.HasPrefix(lower, "ergo-"), strings.Contains(id, "/"):
		// Amazon's Ergo models take the OpenAI-compatible request surface on
		// Bedrock, through the Responses and Chat Completions APIs.
		//
		// Chat Completions maps xhigh/max to "high". Responses sends the
		// level unchanged, and a model can reject some levels, so a
		// Responses route must declare only the levels its model accepts.
		efforts := fullEfforts
		if override, ok := openAIEffortOverrides[lower]; ok {
			efforts = override
		}
		return Info{
			Backend:           BackendOpenAICompat,
			Efforts:           slices.Clone(efforts),
			SamplingParams:    true,
			ContextWindow:     contextWindows[lower],
			MaxOutputTokens:   maxOutputTokens[lower],
			ExplicitRouteOnly: hasAnyPrefix(lower, explicitRouteOnlyPrefixes),
		}
	default:
		return Info{}
	}
}

// CanonicalID returns the model id without its provider spelling: the Bedrock
// "anthropic." prefix of a Claude id is stripped, as Resolve strips it, and
// any "@" suffix, such as Vertex AI's "@default", is cut. Every spelling of
// one model returns the same id, so a caller can key its own exact-id table on
// it.
func CanonicalID(id string) string {
	if strings.HasPrefix(strings.ToLower(id), "anthropic.claude-") {
		id = strings.TrimPrefix(id, "anthropic.")
	}
	base, _, _ := strings.Cut(id, "@")
	return base
}

// claudeInfo derives the capability surface for a Claude model id. The
// exception-prefix tables match case-sensitively against the id as given,
// mirroring how the Anthropic API matches model names.
func claudeInfo(id string) Info {
	info := Info{Backend: BackendClaude}
	base, _, _ := strings.Cut(id, "@")
	// Forced tool_choice (any or a named tool) is rejected with a 400.
	info.AutomaticToolChoiceOnly = slices.Contains(automaticToolChoiceOnlyModels, base)
	info.ContextWindow = contextWindows[base]
	info.OmitToolReasoning = slices.Contains(omitToolReasoningModels, base)
	info.PromptProfile = claudePromptProfiles[base]
	if !hasAnyPrefix(id, samplingParamsRemovedPrefixes) {
		info.SamplingParams = true
		info.ExtendedThinkingBudget = true
	}
	info.AdaptiveThinking = !info.ExtendedThinkingBudget || hasAnyPrefix(id, adaptiveThinkingBudgetPrefixes)
	switch {
	case hasAnyPrefix(id, noEffortModelPrefixes):
		// The API rejects the effort parameter; Efforts stays empty.
	case hasAnyPrefix(id, preXHighEffortModelPrefixes):
		info.Efforts = slices.Clone(preXHighEfforts)
	default:
		info.Efforts = slices.Clone(fullEfforts)
	}
	return info
}

// gemini4Prefixes lists the Gemini id prefixes with the Gemini 4 request
// surface: thinkingBudget and explicit context caches return a 400, a
// generation can run to 1,048,576 output tokens through long decodes, and the
// model thinks before every tool call, so tools leave out the injected
// reasoning parameter. Every id with one of these prefixes is in the gemini-4
// prompt profile. Gemini Helium's id carries no version, but Google lists it
// under Gemini 4 and documents the same surface for it. Gemini Titanium's
// carries none either: probed 2026-12-18, it takes thinkingLevel up to XHIGH
// and 128,000 output tokens, and refuses explicit context caches. Its output
// limit above that is assumed from Gemini 4, not probed.
// See: https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/guides/gemini-4-argon
// See: https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/guides/gemini-helium
var gemini4Prefixes = []string{"gemini-4", "gemini-helium", "gemini-titanium"}

// gemini4MaxOutputTokens is the Gemini 4 context window, which input,
// thinking and output tokens share; long decodes can fill it with output.
const gemini4MaxOutputTokens = 1_048_576

// xhighThinkingLevelModels are the Gemini ids that set
// Info.XHighThinkingLevel. Entries are exact ids, not prefixes: Gemini 4
// Argon and Carbon accept HIGH at most, so a new Gemini 4 id reports no XHIGH
// until it is verified to accept it.
// See: https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/thinking
var xhighThinkingLevelModels = []string{
	"gemini-4-hydrogen",
	"gemini-4-neon",
	"gemini-4-neon-cyber-permissive",
	"gemini-titanium",
}

// geminiInfo derives the capability surface for a Gemini model id.
func geminiInfo(id string) Info {
	info := Info{
		Backend:         BackendGemini,
		Efforts:         slices.Clone(fullEfforts),
		SamplingParams:  true,
		ThinkingControl: geminiThinkingControl(id),
		ContextWindow:   contextWindows[id],
	}
	info.XHighThinkingLevel = slices.Contains(xhighThinkingLevelModels, id)
	if hasAnyPrefix(id, gemini4Prefixes) {
		info.NoThinkingBudget = true
		// Gemini 4 ignores temperature, top_p and top_k, and returns a 400
		// for out-of-range values.
		info.SamplingParams = false
		info.NoExplicitContextCache = true
		info.MaxOutputTokens = gemini4MaxOutputTokens
		info.LongDecode = true
		info.OmitToolReasoning = true
		info.OmitThinkingSummaries = true
		info.PromptProfile = PromptProfileGemini4
	}
	return info
}

// geminiThinkingLevelModels are Gemini ids with no version in their name
// that take the thinkingLevel control.
var geminiThinkingLevelModels = []string{
	// A Gemini 3 Pro-family model served on Vertex AI from location global.
	"gemini-pro-early-exp3",
}

// geminiThinkingControl reports which generation of thinking knob the model
// takes: the discrete thinkingLevel enum replaced the thinkingBudget token
// count with Gemini 3. Ids with the Gemini 4 surface take thinkingLevel even
// without a version in the id, because that surface rejects thinkingBudget.
// Other ids whose major version cannot be determined fall back to the budget
// control unless geminiThinkingLevelModels lists them.
func geminiThinkingControl(id string) ThinkingControl {
	if hasAnyPrefix(id, gemini4Prefixes) || slices.Contains(geminiThinkingLevelModels, id) {
		return ThinkingControlLevel
	}
	rest, ok := strings.CutPrefix(id, "gemini-")
	if !ok {
		return ThinkingControlBudget
	}
	version, _, _ := strings.Cut(rest, "-")
	major, _, _ := strings.Cut(version, ".")
	if n, err := strconv.Atoi(major); err == nil && n >= 3 {
		return ThinkingControlLevel
	}
	return ThinkingControlBudget
}

// hasAnyPrefix reports whether id starts with any of the prefixes.
func hasAnyPrefix(id string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(id, p) {
			return true
		}
	}
	return false
}
