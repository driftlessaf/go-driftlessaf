/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metaagent

import (
	"time"

	"chainguard.dev/driftlessaf/agents/effort"
	"chainguard.dev/driftlessaf/agents/executor/claudeexecutor"
	"chainguard.dev/driftlessaf/agents/executor/retry"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/submitresult"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
)

// Config defines the configuration for a meta-agent instance.
//   - Resp is the structured response type returned by the agent.
//   - CB is the type providing all tool callbacks.
type Config[Resp, CB any] struct {
	// SystemInstructions is the system prompt that defines the agent's role
	// and behavior. Pass a *promptbuilder.Prompt for the same text on every
	// model, or a *promptbuilder.ByModel for per-model overlays: the
	// executor resolves it once, at construction, against the agent's
	// logical model (the route's, or the model name passed to New). Nil, or
	// a nil *promptbuilder.Prompt, means no system instructions. The legacy
	// OpenAI-compatible constructors (New with a publisher/model id, and
	// NewOpenAICompatible) know no logical model, so they accept only a
	// *promptbuilder.Prompt.
	SystemInstructions promptbuilder.Resolver

	// UserPrompt is the template for formatting the user's request.
	// The Req type is bound to this template via its Bind method.
	UserPrompt *promptbuilder.Prompt

	// UserPromptSuffix is an optional prompt appended as a separate trailing
	// block of the initial user message, after the bound UserPrompt. When
	// set, the leading block (UserPrompt with the request bound) gets a
	// cache breakpoint so executions that differ only in the suffix share its
	// cache entry. Intended for multi-pass agents reviewing one payload
	// through different lenses: the payload rides in UserPrompt, the per-pass
	// lens in the suffix. A request that implements
	// promptbuilder.SuffixBindable binds its per-execution lens into the
	// suffix; any other request leaves it as it is, so it must be fully bound
	// already. On the Gemini and OpenAI-compatible
	// backends (no per-block cache semantics) the built suffix is
	// concatenated onto the user prompt with a blank-line separator.
	UserPromptSuffix *promptbuilder.Prompt

	// Tools provides all tool definitions for this agent.
	// Compose providers using toolcall.NewFindingToolsProvider,
	// toolcall.NewWorktreeToolsProvider, and toolcall.NewEmptyToolsProvider.
	Tools toolcall.ToolProvider[Resp, CB]

	// MaxTurns sets the maximum number of conversation turns (LLM round-trips)
	// before the executor aborts. Zero means use the executor's default.
	MaxTurns int

	// ClaudeRequestTimeout bounds each Anthropic Messages or CountTokens
	// attempt, including streaming reads. Zero inherits the caller's deadline.
	// Tool execution and retry waits remain bounded by the caller's context.
	// Nonzero values require the Claude backend or Anthropic Messages protocol.
	ClaudeRequestTimeout time.Duration

	// ResponsesRequestTimeout bounds each HTTP attempt on a NewRouted
	// openai-responses agent. Zero inherits the execution deadline.
	ResponsesRequestTimeout time.Duration

	// ResponsesLogProviderErrors sets the Responses executor's
	// LogProviderErrors on a NewRouted openai-responses agent: the provider's
	// message and param for a failed stream are logged. Other protocols
	// ignore it.
	ResponsesLogProviderErrors bool

	// ResponsesExecutionTimeout bounds the entire NewRouted openai-responses
	// conversation. Zero selects 30 minutes; a shorter caller deadline wins.
	// These timeout fields do not configure the compatibility New path.
	// NewRouted rejects nonzero Responses timeouts on other protocols.
	ResponsesExecutionTimeout time.Duration

	// ToolCallConcurrency bounds how many of a single turn's tool calls run
	// concurrently when the model emits more than one (parallel tool use).
	// Zero means use the executor's default (DefaultToolCallConcurrency). Set
	// to 1 to force strictly sequential tool dispatch — required for agents
	// whose tool handlers mutate shared state without their own synchronization.
	ToolCallConcurrency int

	// WithholdToolArgs withholds from the "Executing tool call" log line
	// every tool-call argument no toolcall.ArgLogPolicy allows, the submit
	// tool's included. Set it on a single-shot call, whose submitted result
	// can restate its input: with no tool declaring a policy, every argument
	// is logged otherwise. See claudeexecutor.WithToolArgsWithheld. The
	// Responses executor logs no tool arguments, so it needs none.
	WithholdToolArgs bool

	// MaxTokens caps the model's output tokens per turn. NewRouted maps it to
	// the selected protocol's supported output-limit field after route
	// capability validation. The compatibility New path retains its historical
	// Claude-only behavior: zero uses 32000, and the Claude executor rejects
	// values above 128000. Because the executor streams every response, large
	// values do not risk the SDK's non-streaming HTTP timeout. Raise it for stages
	// whose turns need room for BOTH extended thinking and a tool call: at high
	// effort on a large context, adaptive thinking can otherwise consume the
	// whole budget and stop at max_tokens before the model emits its tool call,
	// which the executor surfaces as "no content in Claude's response".
	MaxTokens int64

	// ThinkingBudget enables an explicit thinking-token budget. NewRouted maps
	// it to protocol-supported controls after route capability validation; the
	// compatibility New path retains its historical Claude-only behavior. Zero
	// leaves thinking disabled. On Claude, it must be at least 1024 and less
	// than MaxTokens (or the 32000 default); see claudeexecutor.WithThinking.
	// On models where the Anthropic API has removed the explicit budget
	// parameter (Opus 4.7 and later), the executor automatically maps this to
	// adaptive thinking and the budget value is advisory only. Under New,
	// Gemini and OpenAI ignore this field. Under NewRouted, Google Gen AI maps
	// it to its thinking budget and unsupported routes reject it before adapter
	// construction.
	//
	// Deprecated: ThinkingBudget is provider-specific and already advisory-only
	// on Opus 4.7+. Use Effort, which works across routed protocols; do not set
	// both. The field will be removed once remaining consumers migrate.
	ThinkingBudget int64

	// Effort sets the provider-neutral reasoning-effort level, controlling how
	// deeply the model thinks and its overall token spend. Empty (the default)
	// leaves each backend's model default in place. Every backend maps the
	// level onto the nearest control the configured model supports:
	//   - Claude: output_config.effort — exact on Opus 4.7+/Sonnet 5/Fable 5;
	//     "xhigh" clamps to "high" on models that predate it (Sonnet 4.6,
	//     Opus 4.5/4.6); dropped with a warning on models without effort
	//     support; see claudeexecutor.WithEffort.
	//   - Gemini: thinkingLevel on Gemini 3.x models, thinkingBudget tiers on
	//     earlier models; see googleexecutor.WithEffort.
	//   - OpenAI Chat Completions: reasoning_effort, where xhigh and max clamp
	//     to "high"; reasoning models only, see chatcompletionexecutor.WithEffort.
	//   - OpenAI Responses (routed construction only): reasoning.effort, sent
	//     unchanged; the route declares the levels its model accepts.
	// effort.XHigh is recommended for hard coding/agentic work on
	// Sonnet 5 / Opus 4.7+.
	Effort effort.Level

	// ResultValidators gate the terminal submit_result tool. When the model
	// submits a result that parses into Resp, every validator runs
	// concurrently against it; any findings reject the submission back to the
	// model as the tool's result — the agent loop continues until a submission
	// passes — and a validator error aborts the run. Empty (the default)
	// accepts every parsed submission. Findings are concatenated in
	// registration order. Validators must be safe for concurrent use; see
	// callbacks.ResultValidator.
	ResultValidators []callbacks.ResultValidator[Resp]

	// RefusalNudgeMaxRetries bounds how many consecutive turns refused by
	// Anthropic's safety classifier are retried with a nudge before the run
	// fails; an unrefused turn resets the count. Zero (the default) leaves a refusal fatal,
	// same as before this field existed, surfaced as a
	// *claudeexecutor.RefusalError. The compatibility New path applies it only
	// to Claude. NewRouted rejects it before adapter construction unless the
	// route supports refusal recovery. See claudeexecutor.WithRefusalNudge.
	RefusalNudgeMaxRetries int

	// Retry, when set, replaces the executor's retry policy for transient
	// provider errors (429, 5xx). NewRouted rejects it on the Responses
	// protocol, whose executor takes no retry policy. Nil keeps
	// retry.DefaultRetryConfig, which gives up after about 30 seconds of
	// backoff. A caller whose runs are
	// costly to repeat sets a longer one, since exhausting the retries
	// fails the whole run. See retry.RetryConfig.
	Retry *retry.RetryConfig

	// RefusalFallbackModel, when set, names the logical model a turn refused
	// by Anthropic's safety classifier is retried on before any nudge; the
	// fallback then serves the rest of the call. It is resolved and bound
	// through the same Router, on the selected route's provider, and must
	// support every capability this Config requires and take the sampling
	// parameters the selected route sends. Routed construction on
	// the Anthropic Messages protocol only: the compatibility New path and
	// other protocols reject it. See claudeexecutor.WithRefusalFallback.
	RefusalFallbackModel string

	// DisableTailPromptCaching, when true, builds the Claude executor with
	// claudeexecutor.WithoutTailCacheControl, so the moving cache marker on the
	// conversation tail is never placed and the per-request tokens are billed as
	// plain input instead of paying the cache-write premium. Static-prefix
	// caching (tool definitions and system prompt) stays on. Use it for agents
	// whose rendered request is never reused within the cache TTL. Zero (the
	// default) keeps tail caching on. Claude backend only: other backends
	// ignore it.
	DisableTailPromptCaching bool

	// MaxToolCallsBeforeFinalize, when positive, asks the model once to call its
	// submit tool after this many investigative tool calls, forcing it where the
	// model allows, unless an earlier finalize nudge was sent; a run that would
	// exhaust MaxTurns returns a result instead. Claude only, not with
	// ThinkingBudget; see claudeexecutor.WithMaxToolCallsBeforeFinalize.
	MaxToolCallsBeforeFinalize int

	// PromptTokensBeforeFinalize, when positive, asks the model to submit on every
	// tool turn whose next request, before its tool results, reaches this many
	// tokens. On models that accept only automatic tool choice the instruction is
	// the whole guard; nothing is forced. Same limits as MaxToolCallsBeforeFinalize;
	// see claudeexecutor.WithPromptTokensBeforeFinalize.
	PromptTokensBeforeFinalize int64

	// FinalizeBeforeDeadline, when positive, asks the model once to call its
	// submit tool on the first tool turn that ends with less than this long
	// before the context deadline, forcing it where the model allows. The
	// deadline is not moved and the result validators still gate the
	// submission. Same limits as MaxToolCallsBeforeFinalize; see
	// claudeexecutor.WithFinalizeBeforeDeadline.
	FinalizeBeforeDeadline time.Duration

	// MinRequestBudget, when positive, ends the run with an error matching
	// executor.ErrDeadlineBudget instead of starting a turn with less than
	// this long before the context deadline. Claude only; see
	// claudeexecutor.WithMinRequestBudget.
	MinRequestBudget time.Duration

	// EnforceInputBudget, when true, checks each request's input tokens
	// before the model call and, when the input does not fit the serving
	// model's context window less the output headroom, reduces older tool
	// results and, if it still does not fit, fails with an error matching
	// agentexecutor.ErrInputTooLarge instead of sending a request the
	// provider would reject. Claude backend only: the Gemini and
	// OpenAI-compatible backends, and routed protocols other than Anthropic
	// Messages, reject it at construction. See claudeexecutor.WithInputBudget.
	EnforceInputBudget bool

	// InputContextWindow overrides the context window, in tokens, that
	// EnforceInputBudget measures against. Zero resolves the window from the
	// provider-facts registry for the serving model, and construction fails
	// when the registry does not know it. Ignored unless EnforceInputBudget
	// is set; must not be negative.
	InputContextWindow int64

	// InputBudgetNoReduction, when true, makes a request over the input
	// budget fail with the ErrInputTooLarge error at once, with no tool
	// result reduced. Construction fails when EnforceInputBudget is not
	// set, and on every backend that rejects EnforceInputBudget. See
	// claudeexecutor.WithInputBudgetNoReduction for why an agent that
	// answers the error with a fresh conversation pays less this way.
	InputBudgetNoReduction bool

	// ContextBudget, when its Tokens is positive, shortens tool
	// results once a request's estimated prompt passes that many tokens. It
	// never fails a request. Claude backend only: the Gemini and
	// OpenAI-compatible backends, and routed protocols other than Anthropic
	// Messages, reject it at construction. See
	// claudeexecutor.WithContextBudget.
	ContextBudget claudeexecutor.ContextBudget

	// CacheTTL sets the lifetime of the prompt-cache breakpoints: 5 minutes
	// or 1 hour, and zero leaves the API's 5-minute default. A 1-hour entry
	// costs more to write but survives a tool call that blocks for longer
	// than 5 minutes, which would otherwise expire the cache and rewrite the
	// whole conversation on the next turn. Claude backend only: the Gemini
	// and OpenAI-compatible backends, and routed protocols other than
	// Anthropic Messages, reject a non-zero value at construction. See
	// claudeexecutor.WithCacheTTL.
	CacheTTL time.Duration

	// SuspendToolName, when non-empty, enables the ask-a-friend suspend/resume
	// capability: the backend advertises a held-out tool by this name, and when
	// the model calls it, Execute returns a *checkpoint.Suspension (extract it
	// with checkpoint.AsSuspension) carrying the envelope needed to resume the
	// paused conversation later, instead of a Resp. A resume-capable caller
	// obtains the resume path by type-asserting the constructed agent with
	// AsResumer.
	//
	// The Claude, Gemini and Responses backends support it. The
	// OpenAI-compatible Chat Completions backend rejects a non-empty
	// SuspendToolName at construction with a clear error until its executor
	// grows suspend support (DEV-2247): silently ignoring it would advertise a
	// lifecycle that can never fire.
	// The name must differ from the terminal submit tool's name and from every
	// caller-registered tool (both validated by the executor). Empty (the
	// default) leaves suspension disabled and the run's behavior byte-for-byte
	// unchanged.
	SuspendToolName string

	// SuspendToolDescription is the friend-facing description advertised to the
	// model for the suspend tool. The tool's schema declares two string
	// properties: question (required) and context (optional), and this
	// description is what prompts the model to fill context, so name it here.
	// Ignored when SuspendToolName is empty.
	SuspendToolDescription string

	// SuspendOnSubmit makes an accepted submission suspend the run instead of
	// ending it (claudeexecutor.WithSuspendOnSubmit,
	// googleexecutor.WithSuspendOnSubmit, responsesexecutor.Config): Execute returns the
	// accepted Resp with a *checkpoint.Suspension whose pending call is the
	// submit call, and ResumeWithResults (AsResultResumer) continues the same
	// conversation with the caller's review as that call's result.
	//
	// The Claude, Gemini and Responses backends support it; the
	// OpenAI-compatible Chat Completions backend rejects it at construction. When false (the default), an accepted submission
	// ends the run.
	SuspendOnSubmit bool

	// OmitResultSchemaFields lists JSON property names the terminal submit
	// tool withholds from the payload schema it advertises
	// (submitresult.Options.OmitPayloadFields). Resp is unchanged, which is
	// the point: an agent whose affordances vary at runtime can hide the
	// fields of a disabled one instead of swapping Resp for a trimmed mirror
	// type. Swapping Resp also swaps the type the run's trace is recorded
	// under — agenttrace keys the context tracer by result type — so every
	// consumer that installed a Tracer[Resp] (eval scorers, CloudEvent
	// emission) would silently stop receiving traces.
	//
	// A withheld field still decodes if a model invents it, so a caller for
	// which that matters must also ignore it on the returned result. Every
	// name must match a property of Resp's reflected schema; an unmatched
	// name fails construction.
	OmitResultSchemaFields []string

	// OmitSubmitReasoning removes the terminal tool's separate reasoning
	// argument. The response type must carry any reasoning the caller needs.
	OmitSubmitReasoning bool
}

// systemInstructions returns instructions, or nil when they are unset: a nil
// Resolver or a nil *promptbuilder.Prompt stored in one. Every protocol path
// passes the result on unchanged and skips the executor option when it is nil.
func systemInstructions(instructions promptbuilder.Resolver) promptbuilder.Resolver {
	if p, ok := instructions.(*promptbuilder.Prompt); ok && p == nil {
		return nil
	}
	return instructions
}

// submitOptions builds the terminal submit tool's options: the metadata
// reflected from Resp's annotations, plus the config's schema-level field
// omissions. Shared by every backend so the tool a run advertises does not
// depend on which provider serves it.
func submitOptions[Resp, CB any](config Config[Resp, CB]) submitresult.Options[Resp] {
	opts := submitresult.OptionsForResponse[Resp]()
	opts.OmitPayloadFields = config.OmitResultSchemaFields
	opts.OmitReasoning = config.OmitSubmitReasoning
	return opts
}

// suspendQuestionProperty is the required input property the suspend tool
// schema declares: the friend-facing question text.
// checkpoint.QuestionFromPending reads the same key ("question") when
// deriving a Question from a pending suspend call, so the schema and the
// extraction can never drift. Backends that gain suspend support later must
// build their schemas from these same constants.
const suspendQuestionProperty = "question"

// suspendContextProperty is the suspend tool's optional second input
// property: what the agent tried and the failing output, so the friend can
// answer without replaying the run. checkpoint.ContextFromPending reads the
// same key ("context") from a pending suspend call's InputJSON, so the schema
// and the extraction can never drift; the checkpoint package attaches no
// meaning to the value.
const suspendContextProperty = "context"

// suspendQuestionDescription and suspendContextDescription describe the
// suspend tool's two properties to the model, in every backend's schema.
const (
	suspendQuestionDescription = "The question itself, first, in one short sentence. If the human must choose, list each option on its own line as 1., 2., 3. Evidence goes in context."
	suspendContextDescription  = "What you tried and the failing output, so the human can answer without replaying the run. Short sentences. Digests, paths and log excerpts go here."
)
