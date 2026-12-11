/*
Copyright 2025 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package claudeexecutor

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/checkpoint"
	"chainguard.dev/driftlessaf/agents/effort"
	agentexecutor "chainguard.dev/driftlessaf/agents/executor"
	"chainguard.dev/driftlessaf/agents/executor/internal/execshared"
	"chainguard.dev/driftlessaf/agents/executor/internal/telemetry"
	"chainguard.dev/driftlessaf/agents/executor/retry"
	"chainguard.dev/driftlessaf/agents/internal/calltiming"
	"chainguard.dev/driftlessaf/agents/metrics"
	"chainguard.dev/driftlessaf/agents/model"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/result"
	"chainguard.dev/driftlessaf/agents/schema"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"chainguard.dev/driftlessaf/agents/toolcall/claudetool"
	"chainguard.dev/driftlessaf/workqueue"
	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/chainguard-dev/clog"
)

// Interface is the public interface for Claude agent execution
type Interface[Request promptbuilder.Bindable, Response any] interface {
	// Execute runs the agent conversation with the given request and tools
	// Optional seed tool calls can be provided - these will be executed and their results prepended to the conversation
	Execute(ctx context.Context, request Request, tools map[string]claudetool.Metadata[Response], seedToolCalls ...anthropic.ToolUseBlock) (Response, error)
}

// DefaultMaxTurns is the default maximum number of conversation turns (LLM
// round-trips) before the executor aborts. Each turn corresponds to one
// Claude API call. This prevents runaway loops when the model keeps calling
// tools without converging on a result.
const DefaultMaxTurns = 200

// DefaultToolCallConcurrency is the default bound on how many of a single
// turn's tool calls run concurrently. Models routinely emit several
// independent tool calls in one turn (parallel tool use); dispatching their
// handlers concurrently cuts wall-clock latency. Override with
// WithToolCallConcurrency — a value of 1 restores strictly sequential
// dispatch.
const DefaultToolCallConcurrency = 10

// executor provides the private implementation
type executor[Request promptbuilder.Bindable, Response any] struct {
	messages             anthropic.MessageService
	modelName            string
	capabilityModelName  string
	systemInstructions   *promptbuilder.Prompt
	prompt               *promptbuilder.Prompt
	maxTokens            int64
	requestTimeout       time.Duration
	maxTurns             int // maximum conversation turns before aborting
	temperature          float64
	temperatureSet       bool                                // true when WithTemperature was applied; lets us warn if it gets dropped for a model that doesn't accept sampling params
	omitTemperature      bool                                // true when an explicit route narrows sampling parameters out
	thinkingBudgetTokens *int64                              // nil = disabled, non-nil = enabled with budget
	effort               anthropic.OutputConfigEffort        // "" = model default (high); set via WithEffort to tune reasoning depth / token spend
	submitTool           claudetool.SubmitMetadata[Response] // opt-in: set via WithSubmitResultProvider
	suspendTool          *anthropic.ToolParam                // opt-in: set via WithSuspendTool — the held-out ask-a-friend tool; nil disables suspension entirely
	suspendOnSubmit      bool                                // opt-in: set via WithSuspendOnSubmit — an accepted submission suspends the run instead of ending it
	telemetry            *telemetry.Recorder                 // shared GenAI metrics recorder, built after options in New
	retryConfig          retry.RetryConfig                   // retry configuration for transient Claude API errors
	resourceLabels       map[string]string                   // resource labels for GCP billing attribution
	requestOptions       []option.RequestOption              // per-request options, such as the Vertex AI billing labels header
	provider             Provider                            // serving backend: Vertex AI or the Anthropic first-party API
	attribution          agenttrace.Attribution              // canonical and compatibility route attribution

	// cacheControl enables Anthropic prompt caching. When true, the executor places
	// cache breakpoints on tool definitions and the system prompt so the API can skip
	// re-processing them on subsequent turns and executions, and advances a moving
	// breakpoint along the conversation tail each turn so the accumulated message
	// history (the rendered prompt and every prior tool result) is cached
	// incrementally rather than re-billed at full input price on every turn — see
	// tailBreakpoints. Cached tokens are read at 10% of the base input token price
	// (for the cacheTTL lifetime, shared across all requests with the same prefix
	// within the same org).
	// Enabled by default — disable with WithoutCacheControl() if needed.
	// See: https://platform.claude.com/docs/en/build-with-claude/prompt-caching
	cacheControl bool

	// disableTailCacheControl, when true, stops the executor advancing the
	// moving breakpoint along the conversation tail while leaving the static
	// markers on tool definitions and the system prompt in place. Set via
	// WithoutTailCacheControl. It has no effect under WithoutCacheControl, and
	// the first-user-block marker of WithCacheFirstUserBlock is independent of it.
	disableTailCacheControl bool

	// cacheTTL is the lifetime carried by every cache breakpoint the executor
	// places. Empty leaves the field off the wire, which the API reads as its
	// 5-minute default. Set via WithCacheTTL.
	cacheTTL anthropic.CacheControlEphemeralTTL

	// cacheFirstUserBlock, when true, places an additional cache breakpoint on the
	// first user content block (the rendered prompt). This caches the initial user
	// message alongside the tool definitions and system prompt, so a large per-request
	// payload embedded in the prompt is read from cache on the second and subsequent
	// turns of a single conversation instead of re-billing at full price each turn.
	// Requires cacheControl. Off by default — opt in with WithCacheFirstUserBlock()
	// for agents whose first user message is large and whose loop spans several turns.
	// The breakpoint is only placed when doing so keeps the request within the API's
	// limit of four cache breakpoints.
	//
	// The moving tail breakpoint (see tailBreakpoints) marks the same block on the
	// first turn and subsumes this option's effect; the option is retained for
	// callers that disable it independently and as the seed position for the tail
	// rotation. When set, the marker it places is treated as the initial tail
	// marker and is cleared by the rotation once the conversation outgrows it.
	cacheFirstUserBlock bool

	// userPromptSuffix, when non-nil, is an operator-authored prompt
	// rendered as a second text block of the initial user message, after the
	// rendered request prompt. Splitting the initial message this way keeps a
	// varying trailing instruction out of the shared cacheable prefix: cache
	// entries are matched at cache_control block boundaries, so executions that
	// differ only in the suffix (for example multi-pass reviewers examining one
	// changeset through different lenses) share the cache entry covering the
	// tool definitions, the system prompt, and the leading payload block.
	// Setting the option implies cacheFirstUserBlock — the breakpoint on the
	// leading block is what ends the shareable prefix. Only a
	// promptbuilder.SuffixBindable request is bound into it; it is built once
	// per Execute. Set via WithUserPromptSuffix.
	userPromptSuffix *promptbuilder.Prompt

	// maxToolCallsBeforeFinalize, when greater than zero, asks the model once to
	// call its submit tool after this many investigative tool calls, unless an
	// earlier finalize nudge was sent. A soft cap that steers toward a result
	// where maxTurns would abort; zero disables it.
	maxToolCallsBeforeFinalize int

	// toolReasoning, when non-nil, overrides whether tools carry the reasoning
	// parameter claudetool injects. Nil takes the model's default: the
	// parameter is left out when model.Resolve reports OmitToolReasoning.
	// Set via WithToolReasoning.
	toolReasoning *bool

	// omitToolReasoning is toolReasoning resolved against the model in New.
	omitToolReasoning bool

	// thinkingSummaries, when non-nil, overrides whether requests ask for
	// summarized adaptive thinking. Nil takes the model's default: on when
	// model.Resolve reports OmitToolReasoning. Set via WithThinkingSummaries.
	thinkingSummaries *bool

	// summarizeThinking is thinkingSummaries resolved against the model and
	// WithThinking in New.
	summarizeThinking bool

	// promptTokensBeforeFinalize, when greater than zero, asks the model to
	// submit on every tool turn whose next request, before its tool results,
	// reaches this many tokens. Zero disables it.
	promptTokensBeforeFinalize int64

	// finalizeBeforeDeadline, when greater than zero, asks the model once to
	// call its submit tool on the first tool turn that ends with less than
	// this long before the context deadline. Zero disables it.
	finalizeBeforeDeadline time.Duration

	// minRequestBudget, when greater than zero, stops the run with
	// agentexecutor.ErrDeadlineBudget instead of starting a turn with less
	// than this long before the context deadline. Zero disables it.
	minRequestBudget time.Duration

	// now reads the clock the two deadline checks compare against the context
	// deadline. Tests replace it.
	now func() time.Time

	// forceSubmitToolChoice, when true, forces the model to call its terminal
	// submit tool via tool_choice rather than leaving the choice to the model.
	// This removes the wasted turn the executor would otherwise spend
	// reactively redirecting a model that answered with text instead of
	// calling the submit tool. Off by default; opt in with
	// WithForceSubmitToolChoice. Only meaningful when a submit tool is
	// configured. Incompatible with thinking (validated in New).
	forceSubmitToolChoice bool

	// forceSubmitDeferUntilTool, when non-empty, names a tool whose presence in
	// the run's tool set defers the forced tool_choice past the first turn. When
	// that tool is registered, the first turn stays at auto so the model can
	// call it (for example to fetch deferred evidence) before being forced to
	// finalize. Empty means force on the first turn unconditionally. Only
	// consulted when forceSubmitToolChoice is true.
	forceSubmitDeferUntilTool string

	// toolCallConcurrency bounds how many of a single turn's tool calls run
	// concurrently when the model emits more than one (parallel tool use).
	// Defaults to DefaultToolCallConcurrency. A value of 1 runs the turn's tool
	// calls strictly in order, one at a time. Concurrent dispatch is only safe
	// when the registered tool handlers are themselves safe for concurrent use
	// (they share the trace, which is safe). Set via WithToolCallConcurrency.
	toolCallConcurrency int
	// toolArgsWithheld polices every run's "Executing tool call" line even when
	// no tool declares an argument log policy. See WithToolArgsWithheld.
	toolArgsWithheld bool

	// resultValidators gate the terminal submit tool. When the model calls the
	// submit tool with a payload that parses, every validator runs concurrently
	// against the parsed response; any findings reject the submission back to
	// the model as the tool's result (the loop continues), and a validator
	// error aborts the run. Only when all validators accept does the response
	// commit and end the run. The chain always begins with the base
	// schema-conformance validator (schema.ResultValidator), which holds the
	// response to the constraints its jsonschema struct tags declare; callers
	// append semantic validators via WithResultValidator (repeatable).
	resultValidators []callbacks.ResultValidator[Response]

	// refusalNudgeMaxRetries bounds how many consecutive turns refused by
	// Anthropic's safety classifier (StopReason "refusal") are retried with a
	// nudge before the run fails; a turn that completes without a refusal
	// resets the count. Zero (the default) disables retrying: a refusal fails
	// the run right away, as a RefusalError. Set via WithRefusalNudge. See
	// refusal.go.
	refusalNudgeMaxRetries int

	// refusalFallback is the model a refused turn is retried on, as
	// WithRefusalFallback set it; nil disables the fallback. fallback is
	// where its turns are sent, built from it in New. See refusal.go.
	refusalFallback *RefusalFallback
	fallback        *servingModel

	// systemResolver is the system instructions WithSystemInstructions set,
	// and appendedSystemInstructions the prompts WithAppendedSystemInstructions
	// adds after them. New resolves and joins them into systemInstructions,
	// and records the variant they resolved to in systemVariant.
	systemResolver             promptbuilder.Resolver
	appendedSystemInstructions []*promptbuilder.Prompt
	systemVariant              promptbuilder.Variant

	// fallbackVariant is the variant systemResolver resolves to for the
	// refusal fallback's logical model, and fallbackVariantDiffers whether it
	// differs from systemVariant. A fallback turn still sends the system
	// prompt resolved for the configured model; Execute warns when the two
	// differ.
	fallbackVariant        promptbuilder.Variant
	fallbackVariantDiffers bool

	// truncatedToolCallRetries bounds how many turns per run cut off at
	// max_tokens mid tool call are answered with an error tool_result and
	// retried before the run fails with a *TruncatedToolCallError. Set via
	// WithTruncatedToolCallRetries. See maxtokens.go.
	truncatedToolCallRetries int

	// inputBudgetEnabled turns on the per-turn input budget, and
	// contextWindow is the window it is derived from: after New it holds
	// the resolved window, never 0, whenever the budget is enabled. Set via
	// WithInputBudget. See inputbudget.go.
	inputBudgetEnabled bool
	contextWindow      int64
	// inputBudgetNoReduction makes an over-budget turn fail without
	// reducing older tool results first. Set via WithInputBudgetNoReduction.
	inputBudgetNoReduction bool

	// contextBudget, when non-nil, shortens tool results once a request is
	// estimated over its token budget. Set via WithContextBudget.
	// See contextbudget.go.
	contextBudget *ContextBudget
}

// maxCacheBreakpoints is the Anthropic API's hard limit on the number of
// cache_control breakpoints permitted in a single request. The executor
// places at most one breakpoint each on the last tool definition and the
// system block, plus up to tailBreakpointLimit moving markers on the
// conversation tail (the first-user-block marker, when opted in, is seeded as
// the initial tail marker), for a worst case of exactly four. The limit is
// enforced at runtime: buildStaticParams counts caller-supplied markers on
// tool definitions before placing its own, and the tail tracker's budget is
// derived from whatever the static prefix left over (see newTailBreakpoints)
// — over-budget placements are skipped rather than letting the API reject the
// request with a non-retryable 400.
// See: https://platform.claude.com/docs/en/build-with-claude/prompt-caching
const maxCacheBreakpoints = 4

// New creates a new Executor from an Anthropic client.
//
// Callers that already have a Messages service, including clients backed by a
// provider-specific transport, should use NewWithMessages.
func New[Request promptbuilder.Bindable, Response any](
	client anthropic.Client,
	prompt *promptbuilder.Prompt,
	opts ...Option[Request, Response],
) (Interface[Request, Response], error) {
	return NewWithMessages(client.Messages, prompt, opts...)
}

// NewWithMessages creates a new Executor from an Anthropic Messages service.
func NewWithMessages[Request promptbuilder.Bindable, Response any](
	messages anthropic.MessageService,
	prompt *promptbuilder.Prompt,
	opts ...Option[Request, Response],
) (Interface[Request, Response], error) {
	// Validate inputs
	if prompt == nil {
		return nil, errors.New("prompt cannot be nil")
	}

	// Create GenAI metrics for observability
	// Uses a unified meter across all executors, with model name as a dimension
	genaiMetrics := metrics.NewGenAI("chainguard.ai.agents")

	e := &executor[Request, Response]{
		messages:            messages,
		modelName:           "claude-sonnet-4-6", // Default to Sonnet 4.6
		capabilityModelName: "claude-sonnet-4-6", // Same identity on the legacy path
		provider:            ProviderVertex,      // matches NewClient's Vertex fallback; anthropicauth callers override
		attribution: agenttrace.Attribution{
			ProviderName: ProviderVertex.metricName(),
			System:       ProviderVertex.traceSystem(),
		},
		prompt:              prompt,
		maxTokens:           8192,                       // Default max tokens
		maxTurns:            DefaultMaxTurns,            // Default max conversation turns
		temperature:         0.1,                        // Default temperature for consistency
		retryConfig:         retry.DefaultRetryConfig(), // Default retry config for rate limit handling
		cacheControl:        true,                       // Prompt caching on by default — see cacheControl field comment
		toolCallConcurrency: DefaultToolCallConcurrency, // Concurrent tool dispatch by default — see WithToolCallConcurrency

		truncatedToolCallRetries: 1, // see WithTruncatedToolCallRetries

		now: time.Now,

		// The base schema-conformance validator is always first: submissions
		// must honor the constraints declared in the Response type's
		// jsonschema tags before any caller-registered validator runs.
		resultValidators: []callbacks.ResultValidator[Response]{schema.ResultValidator[Response]()},
	}

	// Apply options
	for _, opt := range opts {
		if err := opt(e); err != nil {
			return nil, fmt.Errorf("failed to apply option: %w", err)
		}
	}

	// Forcing a submit tool_choice is incompatible with extended thinking: the
	// API rejects a forced tool_choice while thinking is active. Checked after
	// all options are applied so the conflict is caught regardless of the order
	// the two options were supplied in.
	if e.forceSubmitToolChoice && model.Resolve(e.capabilityModelName).AutomaticToolChoiceOnly {
		return nil, errors.New("WithForceSubmitToolChoice is unsupported by models that require automatic tool selection")
	}
	if e.forceSubmitToolChoice && e.thinkingBudgetTokens != nil {
		return nil, errors.New("WithForceSubmitToolChoice is incompatible with WithThinking: the API rejects a forced tool_choice while extended thinking is active")
	}
	if e.cacheTTL != "" && !e.cacheControl {
		return nil, errors.New("WithCacheTTL is incompatible with WithoutCacheControl: there are no cache breakpoints to carry the TTL")
	}
	// Checked after all options so WithModel, WithRoutedModel and
	// WithMaxTokens may come in any order relative to WithInputBudget.
	if e.inputBudgetEnabled {
		e.contextWindow = cmp.Or(e.contextWindow, model.Resolve(e.capabilityModelName).ContextWindow)
		if e.contextWindow == 0 {
			return nil, fmt.Errorf("WithInputBudget: no context window is known for model %q; pass it explicitly", e.capabilityModelName)
		}
		if budget := inputBudget(e.contextWindow, e.maxTokens); budget <= 0 {
			return nil, fmt.Errorf("WithInputBudget: max_tokens %d leaves no input budget in the %d-token context window of model %q", e.maxTokens, e.contextWindow, e.capabilityModelName)
		}
	} else if e.inputBudgetNoReduction {
		return nil, errors.New("WithInputBudgetNoReduction requires WithInputBudget: there is no budget to enforce")
	}

	// A suspend tool must not share the terminal submit tool's name: the two
	// route to different post-quiesce outcomes (submit commits a result and
	// ends the run; suspend parks the conversation), so a collision would make
	// dispatch ambiguous. Checked after all options are applied so the order
	// WithSuspendTool and WithSubmitResultProvider were supplied in is
	// irrelevant. The complementary caller-tool collision is checked in Execute,
	// where the run's tool map is known. See suspend.go.
	if e.suspendTool != nil {
		if err := execshared.ValidateSuspendToolName(e.suspendTool.Name, e.submitToolName()); err != nil {
			return nil, err
		}
	}
	// Resolved after options so WithModel, WithRoutedModel,
	// WithToolReasoning, WithThinkingSummaries and WithThinking may come in
	// any order.
	e.omitToolReasoning = model.Resolve(e.capabilityModelName).OmitToolReasoning
	if e.toolReasoning != nil {
		e.omitToolReasoning = !*e.toolReasoning
	}
	if e.omitToolReasoning && e.submitTool.NoReasoning != nil {
		e.submitTool = *e.submitTool.NoReasoning
	}
	if err := e.resolveSystemInstructions(); err != nil {
		return nil, err
	}
	e.summarizeThinking = model.Resolve(e.capabilityModelName).OmitToolReasoning
	if e.thinkingSummaries != nil {
		e.summarizeThinking = *e.thinkingSummaries
	}
	e.summarizeThinking = e.summarizeThinking && e.thinkingBudgetTokens == nil
	if info := model.Resolve(e.capabilityModelName); e.summarizeThinking && info.Backend == model.BackendClaude && !info.AdaptiveThinking {
		return nil, fmt.Errorf("WithThinkingSummaries: model %q does not accept adaptive thinking", e.capabilityModelName)
	}

	if e.suspendOnSubmit && e.submitTool.Handler == nil {
		return nil, errors.New("WithSuspendOnSubmit requires a submit tool (WithSubmitResultProvider)")
	}

	labelOptions, err := vertexLabelOptions(e.attribution, e.resourceLabels)
	if err != nil {
		return nil, err
	}
	e.requestOptions = append(e.requestOptions, labelOptions...)

	// The recorder is built after options so it captures the final model,
	// provider, and resource labels.
	e.telemetry = telemetry.NewRecorder(genaiMetrics, e.modelName, e.attribution.LogicalModel, e.attribution.ProviderName, e.resourceLabels, responseCodeFromError)

	// Built last: the check reads the resolved thinking and input budget.
	if e.refusalFallback != nil {
		if e.fallback, err = e.buildFallback(genaiMetrics); err != nil {
			return nil, err
		}
	}

	return e, nil
}

// vertexLabelOptions returns the request option that carries labels to Cloud
// Billing when attribution names Vertex AI, which forwards request labels only
// from the X-Vertex-AI-Labels header, as base64-encoded JSON. The attribution
// names the serving provider for both WithProvider and routed models.
func vertexLabelOptions(attribution agenttrace.Attribution, labels map[string]string) ([]option.RequestOption, error) {
	if attribution.ProviderName != ProviderVertex.metricName() {
		return nil, nil
	}
	labels = vertexBillingLabels(labels)
	if len(labels) == 0 {
		return nil, nil
	}
	encoded, err := json.Marshal(labels)
	if err != nil {
		return nil, fmt.Errorf("encoding Vertex AI billing labels: %w", err)
	}
	return []option.RequestOption{option.WithHeader("X-Vertex-AI-Labels", base64.StdEncoding.EncodeToString(encoded))}, nil
}

// resolveSystemInstructions resolves e's system instructions once, against
// its logical model, and joins the appended prompts onto the result. With a
// refusal fallback set, it also resolves them against the fallback's logical
// model, only to record whether that variant differs: a fallback turn resends
// the configured model's request unchanged.
func (e *executor[Request, Response]) resolveSystemInstructions() error {
	if e.systemResolver != nil {
		prompt, variant, err := e.systemResolver.Resolve(e.capabilityModelName)
		if err != nil {
			return fmt.Errorf("resolving system instructions for model %q: %w", e.capabilityModelName, err)
		}
		if prompt == nil {
			return fmt.Errorf("resolving system instructions for model %q: the resolver returned no prompt", e.capabilityModelName)
		}
		e.systemInstructions, e.systemVariant = prompt, variant
		if e.refusalFallback != nil {
			fallback := e.refusalFallback.LogicalModelID
			if _, e.fallbackVariant, err = e.systemResolver.Resolve(fallback); err != nil {
				return fmt.Errorf("resolving system instructions for refusal fallback %q: %w", fallback, err)
			}
			e.fallbackVariantDiffers = e.fallbackVariant != variant
		}
	}
	for _, appended := range e.appendedSystemInstructions {
		if e.systemInstructions == nil {
			e.systemInstructions = appended
			continue
		}
		composed, err := promptbuilder.MustNewPrompt("{{base}}\n\n{{appended}}").BindPrompt("base", e.systemInstructions)
		if err != nil {
			return fmt.Errorf("composing system instructions: %w", err)
		}
		if composed, err = composed.BindPrompt("appended", appended); err != nil {
			return fmt.Errorf("composing system instructions: %w", err)
		}
		e.systemInstructions = composed
	}
	return nil
}

// buildFallback checks e's refusal fallback against the request e builds for
// its configured model and returns where the fallback's turns are sent.
func (e *executor[Request, Response]) buildFallback(genaiMetrics *metrics.GenAI) (*servingModel, error) {
	f := e.refusalFallback
	if f.ProviderModelID == e.modelName || f.LogicalModelID == e.capabilityModelName {
		return nil, fmt.Errorf("refusal fallback %q is the configured model", f.LogicalModelID)
	}
	if why := e.fallbackMismatch(f.LogicalModelID); why != "" {
		return nil, fmt.Errorf("refusal fallback %q cannot take the request built for %q: %s", f.LogicalModelID, e.capabilityModelName, why)
	}
	attribution := f.Attribution
	if attribution == (agenttrace.Attribution{}) {
		attribution = e.attribution
		if attribution.LogicalModel != "" {
			attribution.LogicalModel = f.LogicalModelID
		}
	}
	labels := e.resourceLabels
	if f.ResourceLabels != nil {
		labels = execshared.DefaultResourceLabels(f.ResourceLabels)
	}
	labelOptions, err := vertexLabelOptions(attribution, labels)
	if err != nil {
		return nil, fmt.Errorf("refusal fallback: %w", err)
	}
	return &servingModel{
		messages:       f.Messages,
		modelName:      f.ProviderModelID,
		attribution:    attribution,
		requestOptions: labelOptions,
		telemetry:      telemetry.NewRecorder(genaiMetrics, f.ProviderModelID, attribution.LogicalModel, attribution.ProviderName, labels, responseCodeFromError),
	}, nil
}

// serving returns where a turn is sent: the refusal fallback once the call
// has fallen back, the configured model otherwise.
func (e *executor[Request, Response]) serving(fallenBack bool) servingModel {
	if fallenBack {
		return *e.fallback
	}
	return servingModel{
		messages:       e.messages,
		modelName:      e.modelName,
		attribution:    e.attribution,
		requestOptions: e.requestOptions,
		telemetry:      e.telemetry,
	}
}

// Execute runs the agent conversation with the given request and tools
// Optional seed tool calls can be provided - these will be executed and their results prepended to the conversation
func (e *executor[Request, Response]) Execute(
	ctx context.Context,
	request Request,
	tools map[string]claudetool.Metadata[Response],
	seedToolCalls ...anthropic.ToolUseBlock,
) (response Response, err error) {
	// Bind the request to the prompt
	boundPrompt, err := request.Bind(e.prompt)
	if err != nil {
		return response, fmt.Errorf("failed to bind request to prompt: %w", err)
	}

	// Build the prompt string
	prompt, err := boundPrompt.Build()
	if err != nil {
		return response, fmt.Errorf("failed to build prompt: %w", err)
	}

	// Build the user prompt suffix once, before the trace starts, so the
	// recorded trace prompt reflects everything the model was given. Only a
	// promptbuilder.SuffixBindable request is bound into it (see
	// WithUserPromptSuffix); empty means absent.
	promptSuffix := ""
	if e.userPromptSuffix != nil {
		suffix, err := promptbuilder.BindSuffix(e.userPromptSuffix, request)
		if err != nil {
			return response, err
		}
		promptSuffix, err = suffix.Build()
		if err != nil {
			return response, fmt.Errorf("failed to build user prompt suffix: %w", err)
		}
	}

	// Start trace — done completes and records via the context tracer. The
	// trace records the full effective prompt (payload plus suffix), matching
	// the Gemini and OpenAI paths where the suffix is folded into the prompt
	// string itself; the API request keeps the two-block layout so the payload
	// block stays cache-shareable.
	trace, done := agenttrace.StartTrace[Response](ctx, tracePrompt(prompt, promptSuffix))
	defer func() {
		done(response, err)
	}()

	clog.InfoContext(ctx, "Starting Claude agent execution", append([]any{
		"prompt_length", len(prompt),
		"prompt_suffix_length", len(promptSuffix),
	}, e.variantLogArgs()...)...)
	if e.fallbackVariantDiffers {
		clog.WarnContext(ctx, "refusal fallback would resolve a different system instructions variant; a fallback turn sends the configured model's variant",
			"variant", e.systemVariant,
			"fallback_variant", e.fallbackVariant,
			"fallback_model", e.refusalFallback.LogicalModelID,
		)
	}

	// Assemble the base request parameters: sorted tool definitions, the
	// system prompt, the initial user message, and the cache breakpoints. The
	// temperature warning is deferred to the caller because it needs ctx.
	params, dropTemperatureWarn, err := e.assembleParams(prompt, promptSuffix, tools)
	if err != nil {
		return response, err
	}
	if dropTemperatureWarn {
		clog.WarnContext(ctx, "dropping temperature: not supported by this model",
			"model", e.modelName, "temperature", e.temperature)
	}

	// Surface a non-exact effort resolution (see effortForModel): the request
	// already carries the resolved level; the log preserves the operator's
	// signal that their configured level was adjusted for this model.
	if e.effort != "" {
		switch resolved := effortForModel(e.capabilityModelName, e.effort); resolved {
		case e.effort:
		case "":
			clog.WarnContext(ctx, "dropping effort: not supported by this model",
				"model", e.modelName, "effort", e.effort)
		default:
			clog.WarnContext(ctx, "clamping effort to the model's nearest supported level",
				"model", e.modelName, "effort", e.effort, "resolved", resolved)
		}
	}

	// Add thinking configuration if enabled. Opus 4.7 removed extended-thinking
	// budgets; adaptive is the only thinking-on mode. Map WithThinking to adaptive
	// for those models and warn that the requested budget was ignored. Display is
	// set to summarized so trace.Reasoning stays populated (Opus 4.7 omits thinking
	// content by default).
	// See: https://platform.claude.com/docs/en/about-claude/models/whats-new-claude-4-7#extended-thinking-budgets-removed
	if e.thinkingBudgetTokens != nil {
		if supportsExtendedThinkingBudget(e.capabilityModelName) {
			params.Thinking = anthropic.ThinkingConfigParamUnion{
				OfEnabled: &anthropic.ThinkingConfigEnabledParam{
					BudgetTokens: *e.thinkingBudgetTokens,
				},
			}
		} else {
			params.Thinking = anthropic.ThinkingConfigParamUnion{
				OfAdaptive: &anthropic.ThinkingConfigAdaptiveParam{
					Display: anthropic.ThinkingConfigAdaptiveDisplaySummarized,
				},
			}
			clog.WarnContext(ctx, "mapping WithThinking to adaptive thinking: extended-thinking budgets not supported by this model",
				"model", e.modelName, "budget_tokens", *e.thinkingBudgetTokens)
		}
	}

	// tail tracks the moving cache breakpoints on the conversation tail so the
	// message history accumulated across turns is cached incrementally instead
	// of re-billed at full input price every turn. Its marker budget is derived
	// from the assembled request so the total across tools, system, and
	// messages never exceeds maxCacheBreakpoints — even when a caller placed
	// its own markers on tool definitions. When WithCacheFirstUserBlock placed
	// a marker on the first user block during assembly, that marker is seeded
	// as the initial tail so the rotation accounts for it and eventually
	// reclaims its slot. See tailBreakpoints for the mechanics.
	tail := newTailBreakpoints(params, e.cacheTTL)
	tail.positions = seedFirstUserTail(e.cacheControl, e.cacheFirstUserBlock, params)
	// A request that advertises no tools ends on the model's first reply
	// unless the refusal nudge retries it, so a tail marker would write the
	// whole prompt to the cache at the cache-write price (1.25x input, or 2x
	// with a one-hour TTL) with no later turn to read it. The static-prefix markers stay: other executions share them.
	if len(params.Tools) == 0 && e.refusalNudgeMaxRetries == 0 {
		tail.limit = 0
	}

	// A fresh Execute runs the full turn budget starting at turn 0. Resume
	// (resume.go) shares the same loop with a restored params, a startTurn past
	// the suspension point, and the envelope's remaining budget.
	return e.runConversation(ctx, trace, params, tools, tail, 0, e.maxTurns, seedToolCalls, loopState{})
}

// runConversation drives the bounded turn loop shared by Execute (a fresh run,
// startTurn 0) and Resume (a restored run, startTurn env.Turn+1). It owns the
// per-run mutable state, the tool-dispatch closures, the optional seed tool
// calls, and the suspend/submit held-out partition. params is the fully
// assembled request: Execute builds it from the bound prompt; Resume unmarshals
// it from the checkpoint envelope, strips stale cache markers, and appends the
// human answer as the pending tool_result. turnBudget bounds how many turns may
// run before aborting — for a resume it is the envelope's RemainingTurns, so
// the overall turn budget is enforced across pauses. trace is already started
// by the caller (its done callback reads the caller's named err on return).
func (e *executor[Request, Response]) runConversation(
	ctx context.Context,
	trace *agenttrace.Trace[Response],
	params anthropic.MessageNewParams,
	tools map[string]claudetool.Metadata[Response],
	tail *tailBreakpoints,
	startTurn int,
	turnBudget int,
	seedToolCalls []anthropic.ToolUseBlock,
	state loopState,
) (response Response, err error) {
	e.recordSystemInstructions(ctx, trace, params.System)

	// finalResult stores the result if a tool sets it
	var finalResult Response
	finalResultPtr := &finalResult

	// submitToolName is the configured terminal tool the model calls to
	// return its result. Empty when no submit tool is registered.
	submitToolName := e.submitToolName()

	// liveToolCalls counts the model's investigative (non-terminal) tool
	// calls across turns. It drives the optional early-finalize nudge
	// (maxToolCallsBeforeFinalize). The terminal submit tool is excluded so
	// the nudge measures investigation effort, not the act of finishing.
	liveToolCalls := 0
	// finalizeNudged records whether any early-finalize instruction has been
	// injected: only the first forces the submit tool, and once it is set the
	// tool-call cap sends nothing.
	finalizeNudged := false
	// deadlineNudged records that the deadline nudge was appended to the
	// conversation; it is appended once. deadlineNudgeSent records that a
	// request carrying it went to the model: a run that ends first (the turn
	// budget, WithMinRequestBudget) never showed the model the nudge.
	deadlineNudged := false
	deadlineNudgeSent := false
	// refusalRetries counts consecutive turns retried after a
	// safety-classifier refusal, bounded by refusalNudgeMaxRetries (see
	// WithRefusalNudge); a turn that completes without a refusal resets it,
	// so only a refusal the nudge cannot clear ends a long conversation.
	// Zero when the option is unset, since the bound itself is zero and no
	// retry is ever attempted.
	refusalRetries := 0
	// fallenBack records that a refused turn was retried on the refusal
	// fallback (see WithRefusalFallback), which serves every later turn of
	// this call. A suspension does not carry it: the next call starts on the
	// configured model, and the envelope names that model's request.
	fallenBack := false
	// fallbackRetry is the refusal the next turn retries on the fallback; the
	// turn takes it and clears it. A retry that fails outright hands the
	// refusal back to the nudge (see executeTurn).
	var fallbackRetry *RefusalError
	// truncatedToolCalls counts the run's turns the output cap cut off mid
	// tool call, bounded by truncatedToolCallRetries (see
	// WithTruncatedToolCallRetries). It never resets: a suspension carries it
	// in the envelope's loop state, so a resumed run continues the count.
	truncatedToolCalls := state.TruncatedToolCalls
	// budgetAnchor is the provider's count for the last answered request,
	// which WithContextBudget estimates the next request from. A resumed run
	// starts without one.
	var budgetAnchor contextAnchor
	// deferredGateResolved records whether the deferral gate tool (when one is
	// configured via WithForceSubmitToolChoice) has been called at least once.
	// While a gate tool is registered but unresolved, the first turn was left
	// at auto by assembleParams; once it resolves, the submit tool is forced on
	// the next turn. False when no gate tool applies.
	deferredGateResolved := false

	// suspendToolName is the configured ask-a-friend suspend tool the model calls
	// to park the conversation for an out-of-band answer. Empty when
	// WithSuspendTool was not applied — in which case isSuspend is always false
	// and every suspend-specific branch below is dead, so behavior is
	// byte-for-byte unchanged from a build without this feature.
	suspendToolName := e.suspendToolName()

	// Partition the tool set into the routing predicates the dispatch loop
	// consults: isSubmit routes the terminal submit tool (executeToolCall's
	// dispatch switch), isSuspend routes the held-out ask-a-friend suspend tool,
	// and heldOut is their union — dispatched only after the concurrent pool
	// drains so a held-out call observes every sibling's real tool_result (see
	// execshared.HeldOutPartition). It also rejects a suspend tool shadowed by
	// a caller-registered tool of the same name, which can only be caught here,
	// where the run's tool map is known.
	isSubmit, isSuspend, heldOut, perr := execshared.HeldOutPartition(tools, submitToolName, e.submitTool.Handler != nil, suspendToolName, e.suspendTool != nil)
	if perr != nil {
		return response, perr
	}

	// availableTools names every tool the model can call, for the unknown-tool
	// result. The tool set is fixed for the run, so it is built once here
	// rather than per bad call. isSubmit and isSuspend gate the two held-out
	// names, so a name that no option configured, or that a caller-registered
	// tool shadows, is not listed as its own entry.
	heldOutNames := make([]string, 0, 2)
	if isSubmit(submitToolName) {
		heldOutNames = append(heldOutNames, submitToolName)
	}
	if isSuspend(suspendToolName) {
		heldOutNames = append(heldOutNames, suspendToolName)
	}
	availableTools := availableToolNames(tools, heldOutNames...)

	// protectedResult names the tools whose results input-budget reduction
	// never shortens: a submit result carries the validator findings the
	// model must address, and a suspend result carries the human answer.
	protectedResult := func(name string) bool {
		return name != "" && (name == submitToolName || name == suspendToolName)
	}

	// Held-out submit and suspend tools are absent from the map, so in a
	// policed run they carry no policy and their arguments are withheld.
	policies := make(map[string]*toolcall.ArgLogPolicy, len(tools))
	for name, t := range tools {
		policies[name] = t.LogPolicy
	}
	argLog := execshared.NewArgLogRedactor(policies, e.toolArgsWithheld, heldOutNames...)

	// executeToolCall handles executing a single tool call and returning the
	// result. The handler writes any terminal result into resultPtr; the
	// sequential path passes the shared finalResultPtr, while the concurrent
	// path passes a per-call slot so handlers never race on the same pointer.
	// The committed return reports that the terminal submit tool accepted the
	// call and the registered result validators passed, so resultPtr holds the
	// run's final result — even when that result is the zero value.
	executeToolCall := func(toolUse anthropic.ToolUseBlock, resultPtr *Response) (anthropic.ContentBlockParamUnion, bool, error) {
		kvs := []any{"tool", argLog.ToolName(toolUse.Name), "id", toolUse.ID}
		var args map[string]any
		if err := json.Unmarshal(normalizeToolUseInput(toolUse.Input), &args); err == nil {
			kvs = argLog.AppendArgs(kvs, toolUse.Name, args)
		}
		clog.InfoContext(ctx, "Executing tool call", kvs...)

		var result map[string]any
		committed := false

		switch meta, ok := tools[toolUse.Name]; {
		case ok:
			// Execute registered handler with result pointer
			result = meta.Handler(ctx, toolUse, trace, resultPtr)
			// The model supplies a universal `reasoning` argument on every
			// call (auto-injected into each tool schema), but handlers record
			// curated param maps that drop it. Merge it back onto the
			// recorded call so the per-action rationale survives into the
			// trace and BigQuery.
			if r, ok := args["reasoning"].(string); ok {
				trace.AttachToolCallReasoning(toolUse.ID, r)
			}
		case isSubmit(toolUse.Name):
			// Terminal submit tool: parse the call, gate the parsed response
			// on the registered result validators, and only then commit it as
			// the run's final result. A rejected submission returns the
			// validators' findings as the tool result so the model can address
			// them and submit again — the loop continues.
			var err error
			result, committed, err = e.evaluateSubmission(ctx, toolUse, args, trace, resultPtr)
			if err != nil {
				return anthropic.ContentBlockParamUnion{}, false, err
			}
		case isSuspend(toolUse.Name):
			// Held-out ask-a-friend tool. Its real result is the human's answer,
			// supplied on resume — not here. We emit only a synthetic paired
			// placeholder so the transcript stays valid in the submit-wins case
			// (a terminal submit in the same turn ends the run and the pending
			// question is moot). On the actual suspension path this placeholder
			// is dropped: the consumption loop excludes the suspend call's
			// result from the transcript so the human answer can take its slot.
			result = map[string]any{"status": checkpoint.StatusAwaitingAnswer}
		default:
			// Unknown tool
			// The name is unregistered by definition on this branch, so it is
			// model text: ToolName withholds it and the trace below keeps it.
			clog.ErrorContext(ctx, "Unknown tool requested", "tool", argLog.ToolName(toolUse.Name))
			trace.BadToolCall(toolUse.ID, toolUse.Name,
				map[string]any{"input": toolUse.Input},
				fmt.Errorf("%w: %q", agenttrace.ErrUnknownTool, toolUse.Name))

			result = map[string]any{
				"error":           fmt.Sprintf("unknown tool: %q", toolUse.Name),
				"available_tools": availableTools,
			}
		}

		// Marshal result
		resultBytes, err := json.Marshal(result)
		if err != nil {
			return anthropic.ContentBlockParamUnion{}, false, fmt.Errorf("failed to marshal tool result: %w", err)
		}

		return anthropic.ContentBlockParamUnion{
			OfToolResult: &anthropic.ToolResultBlockParam{
				ToolUseID: toolUse.ID,
				Content: []anthropic.ToolResultBlockParamContentUnion{{
					OfText: &anthropic.TextBlockParam{
						Text: string(resultBytes),
					},
				}},
			},
		}, committed, nil
	}

	// Pre-execute seed tool calls and add them to messages
	for _, toolCall := range seedToolCalls {
		// Add assistant message with this tool call
		params.Messages = append(params.Messages, anthropic.MessageParam{
			Role: anthropic.MessageParamRoleAssistant,
			Content: []anthropic.ContentBlockParamUnion{{
				OfToolUse: &anthropic.ToolUseBlockParam{
					ID:    toolCall.ID,
					Name:  toolCall.Name,
					Input: toolCall.Input,
				},
			}},
		})

		// Execute the tool call. Guard turns a handler panic into the run's
		// error, as DispatchToolCalls does for a turn's calls.
		var (
			result    anthropic.ContentBlockParamUnion
			committed bool
		)
		err := execshared.Guard(toolCall.Name, func() (err error) {
			result, committed, err = executeToolCall(toolCall, finalResultPtr)
			return err
		})
		if err != nil {
			return response, err
		}

		// Check if a tool set the final result during seed execution. The
		// committed flag is the submit tool's explicit signal; the zero-value
		// check preserves the legacy contract for regular tools that write a
		// non-zero result through their result pointer.
		if e.suspendOnSubmit && committed {
			// The submission suspends the run, with its call pending in an
			// empty user message the result pairs into. No turn has run, so
			// the resumed conversation starts at turn 0.
			params.Messages = append(params.Messages, anthropic.MessageParam{Role: anthropic.MessageParamRoleUser})
			susp, berr := e.buildSubmitSuspension(params, tools, -1, toolCall, trace.ID, loopState{})
			if berr != nil {
				return response, berr
			}
			clog.InfoContext(ctx, "Suspending Claude agent execution on its seeded submission", "tool_use_id", toolCall.ID)
			trace.Suspend(susp.Reason)
			e.telemetry.RecordTurns(ctx, 0, false)
			return finalResult, susp
		}
		if !e.suspendOnSubmit && (committed || !reflect.ValueOf(finalResult).IsZero()) {
			clog.InfoContext(ctx, "Seed tool set final result, exiting immediately")
			e.telemetry.RecordTurns(ctx, 0, false)
			return finalResult, nil
		}

		// Add tool result to conversation
		params.Messages = append(params.Messages, anthropic.MessageParam{
			Role:    anthropic.MessageParamRoleUser,
			Content: []anthropic.ContentBlockParamUnion{result},
		})
	}

	// nudge schedules a nudge after a refused turn of category, while
	// WithRefusalNudge allows another and the loop has a turn left (turnLeft)
	// to send it on, and reports whether it did. A nudge appended on the
	// final turn would never be sent: the loop would exit and report the
	// generic max-turns error instead of the typed refusal.
	nudge := func(category string, turnLeft bool) bool {
		if refusalRetries >= e.refusalNudgeMaxRetries || !turnLeft {
			return false
		}
		refusalRetries++
		e.telemetry.RecordToolCall(ctx, "refusal_nudge")
		// The refused message's content is empty, so message.ToParam() cannot
		// stand in for the assistant's turn here — an assistant message with
		// zero content blocks is itself an invalid request, which is exactly
		// why the "no content" fallback in executeTurn never appends it
		// either. A placeholder assistant turn takes its place so the nudge
		// that follows lands as a proper user turn, preserving the API's
		// required user/assistant alternation, rather than landing right
		// after the previous user turn with nothing in between.
		params.Messages = append(params.Messages,
			anthropic.MessageParam{
				Role: anthropic.MessageParamRoleAssistant,
				Content: []anthropic.ContentBlockParamUnion{
					anthropic.NewTextBlock(refusedTurnPlaceholder),
				},
			},
			anthropic.MessageParam{
				Role: anthropic.MessageParamRoleUser,
				Content: []anthropic.ContentBlockParamUnion{
					anthropic.NewTextBlock(refusalNudgeText(category)),
				},
			},
		)
		return true
	}

	// The named err return is load-bearing: the deferred Fail call below reads
	// it at function exit. Every error path must use `return ..., err` (or set
	// the named err before bare-returning) — a bare return inside a nested
	// block where err is shadowed via `:=` would silently bypass Fail.
	//
	// prevInputTokens and prevCachedTokens are the previous turn's total
	// input and cached prefix (cache read plus cache creation). They are
	// run-local, so a resumed run starts fresh.
	//
	// prevToolChoice is the tool_choice the previous turn was sent with.
	var prevInputTokens, prevCachedTokens int64
	var prevToolChoice anthropic.ToolChoiceUnionParam
	executeTurn := func(turn int) (_ Response, _ bool, err error) {
		retrying := fallbackRetry
		fallbackRetry = nil
		srv := e.serving(fallenBack)
		llmTurn := trace.BeginTurnWithAttribution(turn, srv.modelName, e.servingAttribution(srv.attribution))
		defer func() {
			// A suspension is an intentional halt, not a failure: the shared
			// carve-out keeps the turn from being marked Failed (the trace-level
			// disposition is set by trace.Suspend on the suspend path). Every
			// other error still fails the turn.
			execshared.FailTurnUnlessSuspended(llmTurn, err)
			llmTurn.End()
		}()

		// Move the tail cache breakpoint onto the newest message so everything
		// appended since the last turn (tool results, redirects) is written to
		// the prompt cache once and read cheaply on subsequent turns, instead
		// of re-billing the whole conversation at full input price every turn.
		if e.cacheControl && !e.disableTailCacheControl {
			tail.advance(params.Messages)
		}

		// Per-turn retry config wires transient API errors that the retry
		// recovers from into the turn's Errors list. Without this, retries
		// that eventually succeed leave no trace of the transients in BQ.
		// Also count every retried attempt in genai.api.requests; the final
		// attempt is counted after RetryWithBackoff returns below.
		turnCfg := e.retryConfig
		turnCfg.OnAttemptError = llmTurn.RecordError
		turnCfg = srv.telemetry.WithAPIRequestCounter(ctx, turnCfg)

		// The budget runs after the tail advance and before RecordRequest so
		// the request counted, the request traced and the request sent are
		// the same. Count calls stay out of genai.api.requests.
		// budgetReduced records that this turn's budget pass rewrote earlier
		// tool results, which changes the prefix the cache was written for.
		budgetReduced := false
		if e.contextBudget != nil {
			before := budgetAnchor
			budgetAnchor = e.compactToBudget(ctx, turn, &params, budgetAnchor, protectedResult, tail)
			budgetReduced = budgetAnchor != before
		}
		if e.inputBudgetEnabled {
			countCfg := e.retryConfig
			countCfg.OnAttemptError = llmTurn.RecordError
			reduced, err := e.enforceInputBudget(ctx, countCfg, &params, protectedResult)
			if err != nil {
				return response, true, err
			}
			budgetReduced = budgetReduced || reduced > 0
		}
		// A changed tool_choice invalidates the cached message blocks, so a
		// turn sent with a different one is expected to miss the cache.
		toolChoice := params.ToolChoice
		toolChoiceChanged := !reflect.DeepEqual(toolChoice, prevToolChoice)

		// Capture the cumulative prompt as sent to Anthropic. params.Messages
		// grows across turns (tool results are appended in-place after each
		// turn), so this row carries the full context the model saw. Gated
		// inside RecordRequest on agenttrace.WithPayloadsEnabled — a no-op
		// when payloads are disabled. See span_test.go for shape coverage.
		if err := llmTurn.RecordRequest(params.Messages); err != nil {
			clog.WarnContext(ctx, "failed to record llm prompt payload", "error", err)
		}

		// The conversation's params always name the configured model, so a
		// suspension captures its request; the turn names the model it is
		// sent to.
		request := params
		request.Model = srv.modelName

		if deadlineNudged && !deadlineNudgeSent {
			if trace.Metadata == nil {
				trace.Metadata = make(map[string]any, 1)
			}
			trace.Metadata[agentexecutor.MetadataDeadlineFinalizeNudge] = true
			deadlineNudgeSent = true
		}

		// Stream response with retry for transient errors. Each attempt gets a
		// fresh timer, so the latency recorded below is the answering attempt's.
		var timer *calltiming.Timer
		message, err := retry.RetryWithBackoff(ctx, turnCfg, "stream_message", isRetryableClaudeError, func() (anthropic.Message, error) {
			attemptCtx, cancel := e.attemptContext(ctx)
			defer cancel()
			timer = new(calltiming.Timer)
			stream := srv.messages.NewStreaming(timer.Context(attemptCtx), request, srv.requestOptions...)
			defer stream.Close()
			var msg anthropic.Message
			for stream.Next() {
				event := stream.Current()
				// The first delta of any kind (text, thinking, tool input) is
				// the first output token.
				if event.Type == "content_block_delta" {
					timer.MarkFirstToken()
				}
				if err := msg.Accumulate(event); err != nil {
					// The SDK re-marshals accumulated content on content_block_stop
					// and message_stop to refresh its JSON cache. A tool_use block
					// whose Input is a non-nil zero-length json.RawMessage (model
					// emitted a tool call with no input_json_delta events) causes
					// json.Marshal to fail with "unexpected end of JSON input".
					// The structural accumulation is intact -- only the JSON cache
					// refresh failed -- so normalize the empty tool inputs to "{}"
					// and continue.
					if isEmptyRawMessageMarshalErr(err) && normalizeEmptyToolInputs(&msg) {
						continue
					}
					return msg, fmt.Errorf("failed to accumulate event: %w", err)
				}
			}
			if err := stream.Err(); err != nil {
				// A drop after message_start has billed this attempt's input;
				// the retry discards msg, so its usage is counted here. The
				// trace row keeps the answering attempt's usage (RecordTokens
				// sets, it does not add). An error before message_start has
				// no usage, and records nothing.
				if msg.Usage.InputTokens > 0 || msg.Usage.OutputTokens > 0 {
					srv.telemetry.RecordTokens(ctx, msg.Usage.InputTokens, msg.Usage.OutputTokens)
				}
				if e.cacheControl && (msg.Usage.CacheReadInputTokens > 0 || msg.Usage.CacheCreationInputTokens > 0) {
					srv.telemetry.RecordCacheTokens(ctx, msg.Usage.CacheReadInputTokens, msg.Usage.CacheCreationInputTokens)
				}
				return msg, err
			}
			return msg, nil
		})
		srv.telemetry.RecordAPIRequest(ctx, err)
		if err != nil {
			// The fallback's retry of a refused turn failed outright (an API
			// error, retries exhausted, a dropped stream): the refused turn is
			// handled as it would be without a fallback, on the configured
			// model, so a fallback that cannot serve costs no recovery the
			// nudge would have made. Its refusal stays on the refused turn.
			if retrying != nil && ctx.Err() == nil {
				fallenBack = false
				clog.WarnContext(ctx, "The refusal fallback failed; handling the refused turn without it",
					"fallback", srv.modelName, "turn", turn, "error", err)
				if nudge(retrying.Category, turn+1 < startTurn+turnBudget) {
					llmTurn.RecordError(fmt.Errorf("refusal fallback %s failed: %w; retried with a nudge on %s", srv.modelName, err, e.modelName))
					return response, false, nil
				}
				llmTurn.RecordError(fmt.Errorf("refusal fallback %s failed: %w", srv.modelName, err))
				return response, true, retrying
			}
			// A stream dropped or signature expired on every attempt fails the item
			// as infrastructure WITHOUT a requeue marker. A Delay requeue
			// resets the dispatcher's attempt count, and a drop can repeat for
			// one request (a turn that always outlives a proxy's stream
			// limit), so it stays on the counted path that dead-letters at
			// maxRetry. The marker keeps every consumer's transient gating.
			if isTransportDrop(err) || isExpiredBedrockSignature(err) {
				clog.WarnContext(ctx, "Claude request failed on every attempt", "error", err)
				return response, true, workqueue.InfrastructureError(fmt.Errorf("failed to stream Claude response: %w", err))
			}
			// If the error is a retryable Claude API error (isRetryableClaudeError:
			// 429, 503, 504, 529, or an in-stream api_error) that exhausted the
			// inner retries, signal the workqueue to back off instead of
			// immediately retrying — avoids contributing to API overload. The
			// cause joins the message: the requeue error's own text is only the
			// delay, and the exhausted-retry log is what an operator reads.
			if requeueErr := retry.RequeueIfRetryable(ctx, err, isRetryableClaudeError, "Claude API"); requeueErr != nil {
				return response, true, fmt.Errorf("%w: %w", requeueErr, err)
			}
			return response, true, fmt.Errorf("failed to stream Claude response: %w", err)
		}
		execshared.RecordCallLatency(ctx, trace, llmTurn, timer.Latency())
		// A response with no prompt usage counted nothing, so the earlier
		// anchor stays: messages are only appended, and its index holds.
		if u := message.Usage; u.InputTokens+u.CacheReadInputTokens+u.CacheCreationInputTokens > 0 {
			budgetAnchor = contextAnchor{tokens: nextPromptTokens(u), messages: len(params.Messages)}
		}

		// Record token usage in metrics and on the per-turn span. Trace-level
		// token totals are derived from turns[] in downstream consumers — see
		// agent_trace_costs.sql.
		if message.Usage.InputTokens > 0 || message.Usage.OutputTokens > 0 {
			srv.telemetry.RecordTokens(ctx, message.Usage.InputTokens, message.Usage.OutputTokens)
			llmTurn.RecordTokens(message.Usage.InputTokens, message.Usage.OutputTokens)
		}

		// Capture the assistant content blocks (text + tool_use + thinking)
		// as the completion for this turn. Pairs with RecordRequest above to
		// produce a per-span row keyed on prompt_hash. Gated inside the call.
		if err := llmTurn.RecordResponse(message.Content); err != nil {
			clog.WarnContext(ctx, "failed to record llm response payload", "error", err)
		}

		// Record prompt cache metrics. The API response includes two cache-specific
		// token counts alongside the regular input/output tokens:
		//   - cache_read_input_tokens:     tokens served from cache (cheap, 0.1x price)
		//   - cache_creation_input_tokens: tokens written to cache (1.25x price on
		//     the 5-minute TTL, 2x on the 1-hour TTL, amortized over reads)
		// These are recorded as OTel counters and on the per-turn span, alongside
		// the turn's cache TTL (servingAttribution), so the cost view can apply
		// per-call cache pricing accurately.
		if e.cacheControl {
			cacheRead := message.Usage.CacheReadInputTokens
			cacheCreation := message.Usage.CacheCreationInputTokens
			if cacheRead > 0 || cacheCreation > 0 {
				srv.telemetry.RecordCacheTokens(ctx, cacheRead, cacheCreation)
				llmTurn.RecordCacheTokens(cacheRead, cacheCreation)
				clog.DebugContext(ctx, "Prompt cache metrics",
					"cache_read_tokens", cacheRead,
					"cache_creation_tokens", cacheCreation,
					"cache_creation_5m_tokens", message.Usage.CacheCreation.Ephemeral5mInputTokens,
					"cache_creation_1h_tokens", message.Usage.CacheCreation.Ephemeral1hInputTokens)
			}

			// Report a turn that did not read the cached prefix the previous
			// turn left behind. Loss is measured against that cached prefix,
			// capped at this turn's total input so tokens the input budget
			// dropped on purpose are not counted. A turn the budget rewrote
			// is skipped, as is one after a turn that cached nothing and one
			// sent with a different tool_choice than the previous turn.
			currentInput := message.Usage.InputTokens + cacheRead + cacheCreation
			if turn > startTurn && prevCachedTokens > 0 && !budgetReduced && !toolChoiceChanged && cacheCreation > 0 {
				baseline := min(prevCachedTokens, currentInput)
				if lost := baseline - cacheRead; lost > max(1024, baseline/10) {
					clog.InfoContext(ctx, "Prompt cache did not carry over from the previous turn",
						"turn", turn,
						"previous_input_tokens", prevInputTokens,
						"baseline_input_tokens", baseline,
						"cache_read_tokens", cacheRead,
						"cache_creation_tokens", cacheCreation,
						"lost_tokens", lost)
				}
			}
		}
		prevInputTokens = message.Usage.InputTokens + message.Usage.CacheReadInputTokens + message.Usage.CacheCreationInputTokens
		prevCachedTokens = message.Usage.CacheReadInputTokens + message.Usage.CacheCreationInputTokens
		prevToolChoice = toolChoice

		// A refusal means Anthropic's safety classifier intervened, not that
		// the model chose to produce no content — message.Content is always
		// empty on this path, so it must be handled before the "no content"
		// fallback below, which cannot distinguish the two. With
		// WithRefusalFallback, the first refused turn of the call is sent
		// again, unchanged, to the fallback model, which serves the rest of
		// the call. With WithRefusalNudge, up to refusalNudgeMaxRetries
		// consecutive refused turns are then retried with a nudge; a turn
		// that completes resets the count. Without either, the run fails at
		// once with a *RefusalError carrying the category. A refusal that is
		// retried stays on its turn's errors, so the trace counts it.
		if message.StopReason == anthropic.StopReasonRefusal {
			refErr := refusalError(message.StopDetails)
			clog.WarnContext(ctx, "Claude's safety classifier refused to respond",
				"category", refErr.Category, "explanation", refErr.Explanation, "model", srv.modelName,
				"turn", turn, "retry", refusalRetries, "max_retries", e.refusalNudgeMaxRetries)

			// A retry is scheduled only while the loop has a turn left to
			// send it on; on the final turn the refusal fails the run.
			turnLeft := turn+1 < startTurn+turnBudget
			if e.fallback != nil && !fallenBack && turnLeft {
				// Nothing is appended: the next turn sends this turn's
				// request to the fallback, and a partial response the
				// classifier cut off mid-stream is discarded. The
				// conversation's earlier thinking blocks go with it
				// unchanged; the API drops, unbilled, any block the
				// fallback model cannot read.
				fallenBack = true
				fallbackRetry = refErr
				e.telemetry.RecordToolCall(ctx, "refusal_fallback")
				llmTurn.RecordError(fmt.Errorf("%w; retried on %s", refErr, e.fallback.modelName))
				clog.WarnContext(ctx, "Retrying the refused turn on the refusal fallback model",
					"model", srv.modelName, "fallback", e.fallback.modelName, "turn", turn)
				return response, false, nil
			}
			if nudge(refErr.Category, turnLeft) {
				llmTurn.RecordError(fmt.Errorf("%w; retried with a nudge", refErr))
				return response, false, nil
			}
			return response, true, refErr
		}
		refusalRetries = 0

		// Strip degenerate empty text blocks (streamed with zero text_delta
		// events during provider anomaly windows) before the response is
		// consumed. Left in place, message.ToParam() would replay the empty
		// block on the next request — at either the tool-call append or the
		// text-redirect append below — and the API rejects it with a
		// non-retryable 400 ("messages: text content blocks must be
		// non-empty") that kills the conversation on its final turn. Applied
		// after RecordResponse so the trace payload preserves the raw anomaly.
		// A response stripped to zero content falls through to the "no
		// content" error below and is never appended to params.Messages.
		if normalizeEmptyTextBlocks(&message) {
			clog.WarnContext(ctx, "Stripped empty text block(s) from Claude response before replay")
		}

		// A cut-off tool call is held out of dispatch and answered with an
		// error tool_result naming the limit: dispatched, its empty input
		// reads to the model as its own parameter mistake, and it rewrites
		// the call at the same length. The turn's other calls still run and
		// the assistant turn stays in the transcript. The run fails once the
		// retries are spent or no turn is left to carry one.
		cutID, cutName, cut := truncatedToolCall(message)
		// cutTerminal marks the cut-off call that ends the run: the retries
		// are spent or no turn is left to carry one. The turn's complete
		// calls still dispatch first, so a sibling submit or suspend keeps
		// its precedence; the error returns once neither has won the turn.
		cutTerminal := false
		var cutErr *TruncatedToolCallError
		if cut {
			cutErr = &TruncatedToolCallError{Tool: cutName, Budget: &MaxTokensError{MaxTokens: e.maxTokens, OutputTokens: message.Usage.OutputTokens}}
			clog.WarnContext(ctx, "Claude stopped at max_tokens mid tool call; the cut-off call is not dispatched",
				"tool", argLog.ToolName(cutName), "tool_use_id", cutID,
				"max_tokens", e.maxTokens, "output_tokens", message.Usage.OutputTokens,
				"turn", turn, "retry", truncatedToolCalls, "max_retries", e.truncatedToolCallRetries)
			cutParams := map[string]any{"stop_reason": string(message.StopReason), "output_tokens": message.Usage.OutputTokens}
			cutTerminal = truncatedToolCalls >= e.truncatedToolCallRetries || turn+1 >= startTurn+turnBudget
			switch {
			case cutTerminal:
				trace.BadToolCall(cutID, cutName, cutParams, cutErr)
			case isSubmit(cutName):
				// Recoverable is reserved for the terminal submit tool, where
				// a run that never recovers cannot complete cleanly; a work
				// tool's cut-off call is a plain bad call (see
				// ToolCall.Recoverable).
				trace.RejectedToolCall(cutID, cutName, cutParams, cutErr)
			default:
				trace.BadToolCall(cutID, cutName, cutParams, cutErr)
			}
			if !cutTerminal {
				truncatedToolCalls++
				e.telemetry.RecordToolCall(ctx, "truncated_tool_call_nudge")
			}
		}

		// Process response
		var toolUseBlocks []anthropic.ToolUseBlock
		var textContent string

		for _, content := range message.Content {
			switch content.Type {
			case "text":
				textContent = content.Text
			case "tool_use":
				if cut && content.ID == cutID {
					// Answered by the error tool_result below, never
					// dispatched. Its replayed input is the "{}" the SDK
					// wrote into the block's wire JSON when it closed.
					continue
				}
				toolUseBlocks = append(toolUseBlocks, anthropic.ToolUseBlock{
					ID:    content.ID,
					Name:  content.Name,
					Input: normalizeToolUseInput(content.Input),
				})
			case "thinking", "redacted_thinking":
				// Gated on the WithPayloadsEnabled opt-in inside AppendReasoning:
				// raw thinking is confidential completion content, not structural
				// metadata, so it is only captured when payloads are enabled.
				trace.AppendReasoning(agenttrace.ReasoningContent{
					Thinking: content.Thinking,
				})
			}
		}

		// Handle tool calls. A turn whose only call was cut off still takes
		// this path: its assistant message and the error tool_result that
		// answers the cut-off call are what the retry needs to see.
		if len(toolUseBlocks) > 0 || cut {
			// Clear any forced ToolChoice from a prior text-fallback redirect; otherwise a failing forced call would lock every subsequent turn into the same tool.
			params.ToolChoice = anthropic.ToolChoiceUnionParam{}

			// Add Claude's response to conversation
			params.Messages = append(params.Messages, message.ToParam())

			// account records the per-tool bookkeeping that depends only on the
			// tool name: the tool-call metric, the investigative-call counter
			// that drives the early-finalize nudge (the terminal submit tool is
			// the model converging, not investigating, so it is excluded), and
			// resolution of the deferral gate tool. It runs sequentially before
			// dispatch so these shared counters are never raced by concurrent
			// handlers.
			for _, toolUse := range toolUseBlocks {
				e.telemetry.RecordToolCall(ctx, toolUse.Name)
				if submitToolName == "" || toolUse.Name != submitToolName {
					liveToolCalls++
				}
				if e.forceSubmitToolChoice && e.forceSubmitDeferUntilTool != "" &&
					toolUse.Name == e.forceSubmitDeferUntilTool {
					deferredGateResolved = true
				}
			}

			// Dispatch the turn's tool calls under a bounded pool; calls of
			// tools that declare AfterSiblings run once it drains, and submit
			// calls after those — see
			// execshared.DispatchToolCalls for the concurrency and
			// submit-quiesce semantics. Each handler writes into its own result
			// slot so the shared finalResultPtr is never raced; results are then
			// consumed in the model's original order to preserve the
			// tool_use/tool_result pairing, and the first terminal result (in
			// order) ends the run. Tool handlers must be safe for concurrent use
			// when concurrency exceeds 1.
			type toolOutcome struct {
				result    anthropic.ContentBlockParamUnion
				committed bool
				err       error
			}
			outcomes := make([]toolOutcome, len(toolUseBlocks))
			perCallResults := make([]Response, len(toolUseBlocks))

			if err := execshared.DispatchToolCalls(toolUseBlocks, e.toolCallConcurrency,
				func(toolUse anthropic.ToolUseBlock) string { return toolUse.Name },
				func(toolUse anthropic.ToolUseBlock) bool { return tools[toolUse.Name].AfterSiblings },
				func(toolUse anthropic.ToolUseBlock) bool { return heldOut(toolUse.Name) },
				func(i int, toolUse anthropic.ToolUseBlock) {
					res, committed, cerr := executeToolCall(toolUse, &perCallResults[i])
					outcomes[i] = toolOutcome{result: res, committed: committed, err: cerr}
				}); err != nil {
				return response, true, err
			}

			// suspendIdx records the slot of the held-out suspend call, if the
			// model issued one this turn. The suspension is deferred until the
			// whole turn is consumed: a sibling submit (or any tool that writes a
			// terminal result) still wins, because a committed result makes the
			// pending question moot. Its result is deliberately excluded from
			// toolResults below so the human answer takes the pending slot on
			// resume.
			suspendIdx := -1
			// submitIdx records the slot of the turn's first committed
			// submission when WithSuspendOnSubmit is set: it suspends the run
			// rather than ending it, and its result is left out of
			// toolResults so the answer takes its slot on resume.
			submitIdx := -1
			var toolResults []anthropic.ContentBlockParamUnion
			for i := range toolUseBlocks {
				if outcomes[i].err != nil {
					return response, true, outcomes[i].err
				}
				if e.suspendOnSubmit && outcomes[i].committed {
					if submitIdx < 0 {
						submitIdx = i
						continue
					}
					// Only the turn's first submission is reviewed; a later
					// one must not read as accepted.
					outcomes[i].result = extraSubmissionResult(toolUseBlocks[i].ID)
				}
				if isSuspend(toolUseBlocks[i].Name) {
					suspendIdx = i
					continue
				}
				toolResults = append(toolResults, outcomes[i].result)
				// The committed flag is the submit tool's explicit terminal
				// signal — it fires even for a zero-value result, so the model
				// is never told "submitted successfully" on a run that keeps
				// going. The zero-value check preserves the legacy contract
				// for regular tools that write a non-zero result through
				// their result pointer. Under WithSuspendOnSubmit a result
				// never ends the run, so neither check applies.
				if !e.suspendOnSubmit && (outcomes[i].committed || !reflect.ValueOf(perCallResults[i]).IsZero()) {
					clog.InfoContext(ctx, "Tool set final result, exiting conversation loop", "turns_completed", turn+1)
					e.telemetry.RecordTurns(ctx, turn+1, false)
					return perCallResults[i], true, nil
				}
			}

			// A submission that suspends the turn makes a sibling ask moot,
			// as a terminal one does, but the conversation goes on, so the
			// ask's call needs a result of its own.
			if submitIdx >= 0 && suspendIdx >= 0 {
				toolResults = append(toolResults, notAskedResult(toolUseBlocks[suspendIdx].ID))
			}

			// The cut-off call closes the turn's content, so its result
			// follows the siblings' results.
			if cut {
				toolResults = append(toolResults, truncatedToolCallResult(cutID, cutName, e.maxTokens, message.Usage.OutputTokens))
			}

			// Add tool results to conversation. When a suspension is pending,
			// this carries the siblings' real results only; the suspend call's
			// tool_use stays unanswered so resume can pair the human answer to
			// it (see checkpoint.PendingToolCall).
			params.Messages = append(params.Messages, anthropic.MessageParam{
				Role:    anthropic.MessageParamRoleUser,
				Content: toolResults,
			})

			if submitIdx >= 0 {
				susp, berr := e.buildSubmitSuspension(params, tools, turn, toolUseBlocks[submitIdx], trace.ID, loopState{TruncatedToolCalls: truncatedToolCalls})
				if berr != nil {
					return response, true, berr
				}
				clog.InfoContext(ctx, "Suspending Claude agent execution on its submission",
					"turn", turn, "tool", toolUseBlocks[submitIdx].Name, "tool_use_id", toolUseBlocks[submitIdx].ID)
				trace.Suspend(susp.Reason)
				e.telemetry.RecordTurns(ctx, turn+1, false)
				return perCallResults[submitIdx], true, susp
			}

			// No terminal result won the turn: if the model asked to pause, park
			// the conversation now. Every sibling handler has finished and its
			// real tool_result is in the transcript above, so the envelope's
			// PendingToolCalls shrinks to just the suspend call.
			if suspendIdx >= 0 {
				susp, berr := e.buildSuspension(params, tools, turn, toolUseBlocks[suspendIdx], trace.ID, loopState{TruncatedToolCalls: truncatedToolCalls})
				if berr != nil {
					return response, true, berr
				}
				clog.InfoContext(ctx, "Suspending Claude agent execution to await human answer",
					"turn", turn, "tool", toolUseBlocks[suspendIdx].Name, "tool_use_id", toolUseBlocks[suspendIdx].ID)
				// Finalize the trace as suspended (status OK, not Error) before
				// returning the Suspension error; the deferred done(...) then
				// no-ops via the finalized guard.
				trace.Suspend(susp.Reason)
				e.telemetry.RecordTurns(ctx, turn+1, false)
				return response, true, susp
			}

			if cutTerminal {
				return response, true, cutErr
			}

			// Optional early-finalize nudges toward a result from the evidence so
			// far, before maxTurns or the context window ends the run. A prompt
			// over budget wins a tie, since it is the hard limit.
			promptTokens := nextPromptTokens(message.Usage)
			switch {
			case overPromptBudget(e.promptTokensBeforeFinalize, promptTokens, submitToolName):
				// Repeats on every tool turn over budget, so a rejected submission
				// is corrected with few tool calls. Only the run's first nudge
				// forces the submit tool.
				clog.InfoContext(ctx, "prompt-token threshold reached, nudging model to emit result",
					"prompt_tokens", promptTokens,
					"threshold", e.promptTokensBeforeFinalize)
				e.nudgeFinalize(ctx, &params, "prompt_budget_finalize_nudge", submitToolName, !finalizeNudged,
					fmt.Sprintf("This conversation is close to the model's context limit and cannot grow much further. Call the %s tool now to return your result based on what you have found so far; if it is rejected, fix it with as few tool calls as possible.", submitToolName))
				finalizeNudged = true
			case !deadlineNudged && submitToolName != "" && nearDeadline(ctx, e.now(), e.finalizeBeforeDeadline):
				// Ahead of the tool-call cap: the deadline ends the run, and
				// an earlier cap nudge said nothing about time.
				clog.InfoContext(ctx, "context deadline is near, nudging model to emit result",
					"threshold", e.finalizeBeforeDeadline)
				e.nudgeFinalize(ctx, &params, "deadline_finalize_nudge", submitToolName, true,
					fmt.Sprintf("The time allowed for this run is almost over. Call the %s tool now to return your result based on what you have found so far; if it is rejected, fix it with as few tool calls as possible.", submitToolName))
				deadlineNudged = true
				finalizeNudged = true
			case shouldNudgeFinalize(e.maxToolCallsBeforeFinalize, liveToolCalls, finalizeNudged, submitToolName):
				clog.InfoContext(ctx, "early-finalize threshold reached, nudging model to emit result",
					"live_tool_calls", liveToolCalls,
					"threshold", e.maxToolCallsBeforeFinalize)
				e.nudgeFinalize(ctx, &params, "early_finalize_nudge", submitToolName, true,
					fmt.Sprintf("You have gathered enough evidence. Call the %s tool now to return your result based on what you have found so far.", submitToolName))
				finalizeNudged = true
			}

			// Force the submit tool on the next turn once the deferral gate tool
			// has resolved. assembleParams left the first turn at auto because
			// the gate tool was registered; now that it has been called, the
			// deferred evidence is available and the model should finalize.
			// Skipped when the early-finalize nudge above already forced the
			// submit tool, when no submit tool is configured, or when a forced
			// choice from a prior turn is already in place.
			if submitToolName != "" && deferredGateResolved &&
				params.ToolChoice.OfTool == nil {
				params.ToolChoice = submitToolChoice(e.capabilityModelName, submitToolName)
			}

			return response, false, nil
		}

		// When submit_result is configured, it is the only valid exit path.
		// If Claude responds with text instead of calling submit_result,
		// redirect it on the next turn, forcing tool_choice where supported.
		if e.submitTool.Handler != nil && textContent != "" {
			clog.WarnContextf(ctx, "Claude responded with text instead of calling submit_result, redirecting to terminal submission")
			e.telemetry.RecordToolCall(ctx, "submit_result_redirect")

			params.Messages = append(params.Messages, message.ToParam())
			// Work can be asked for only while a turn remains after the
			// next one to submit in; on the run's last two turns the
			// redirect asks for the submit call alone.
			roomToWork := len(tools) > 0 && turn+2 < startTurn+turnBudget
			params.Messages = append(params.Messages, anthropic.MessageParam{
				Role: anthropic.MessageParamRoleUser,
				Content: []anthropic.ContentBlockParamUnion{
					anthropic.NewTextBlock(textRedirectText(e.capabilityModelName, submitToolName, roomToWork)),
				},
			})
			// Auto-only models receive the prompt without a forced tool choice.
			params.ToolChoice = submitToolChoice(e.capabilityModelName, submitToolName)
			return response, false, nil
		}

		// Fallback: parse text response as JSON when submit_result is not configured
		if textContent != "" {
			resp, err := result.Extract[Response](textContent)
			if err != nil {
				clog.ErrorContext(ctx, "Failed to parse Claude response",
					"response", textContent,
					"error", err)
				return response, true, fmt.Errorf("failed to parse response: %w", err)
			}

			clog.InfoContext(ctx, "Successfully completed Claude agent execution", "turns_completed", turn+1)
			e.telemetry.RecordTurns(ctx, turn+1, false)
			return resp, true, nil
		}

		// A max_tokens stop with nothing to show for it means the output cap
		// was spent before any content block landed (in practice, on
		// thinking). It is reported as a typed error so callers can tell an
		// exhausted budget from any other empty completion; the untyped
		// fallback below stays for the remaining stop reasons.
		if message.StopReason == anthropic.StopReasonMaxTokens {
			clog.WarnContext(ctx, "Claude stopped at max_tokens with no content",
				"stop_reason", message.StopReason,
				"max_tokens", e.maxTokens,
				"output_tokens", message.Usage.OutputTokens)
			return response, true, &MaxTokensError{MaxTokens: e.maxTokens, OutputTokens: message.Usage.OutputTokens}
		}

		return response, true, errors.New("no content in Claude's response")
	}

	// Conversation loop with bounded turns to prevent runaway executions. turn
	// is offset by startTurn so a resumed run's trace turns continue past the
	// suspension point; the loop runs at most turnBudget iterations so the
	// overall turn budget is honored across pauses.
	for i := range turnBudget {
		turn := startTurn + i
		if nearDeadline(ctx, e.now(), e.minRequestBudget) {
			deadline, _ := ctx.Deadline()
			clog.WarnContext(ctx, "Too little time before the deadline for another model request",
				"turn", turn, "remaining", deadline.Sub(e.now()), "minimum", e.minRequestBudget)
			return response, fmt.Errorf("%w: turn %d needs %s", agentexecutor.ErrDeadlineBudget, turn, e.minRequestBudget)
		}
		resp, done, err := executeTurn(turn)
		// done=true on all terminal paths (including errors); || err != nil is a
		// safety net in case a future path sets err without setting done.
		if done || err != nil {
			if _, suspended := checkpoint.AsSuspension(err); err != nil && !suspended && ctx.Err() != nil {
				err = e.interruptedError(ctx, err, params, tools, turn-1, trace.ID, loopState{TruncatedToolCalls: truncatedToolCalls})
			}
			return resp, err
		}
	}

	lastTurn := startTurn + turnBudget
	clog.ErrorContext(ctx, "Agent exceeded maximum conversation turns", "max_turns", turnBudget)
	e.telemetry.RecordTurns(ctx, lastTurn, true)
	return response, e.maxTurnsError(ctx, params, tools, lastTurn-1, turnBudget, trace.ID, loopState{TruncatedToolCalls: truncatedToolCalls})
}

func (e *executor[Request, Response]) attemptContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if e.requestTimeout > 0 {
		return context.WithTimeout(ctx, e.requestTimeout)
	}
	return context.WithCancel(ctx)
}

// servingAttribution returns attribution, the route attribution of the model
// one turn is sent to, stamped with the lifetime of the cache breakpoints the
// request carries so the cost view can price the turn's cache writes. Without
// caching there is no TTL to record.
func (e *executor[Request, Response]) servingAttribution(attribution agenttrace.Attribution) agenttrace.Attribution {
	if e.cacheControl {
		attribution.Serving.CacheTTLSeconds = new(cacheTTLSeconds(e.cacheTTL))
	}
	return attribution
}

// cacheTTLSeconds converts a marker TTL to seconds. Empty is the API's
// 5-minute default.
func cacheTTLSeconds(ttl anthropic.CacheControlEphemeralTTL) int64 {
	if ttl == anthropic.CacheControlEphemeralTTLTTL1h {
		return int64(time.Hour / time.Second)
	}
	return int64(5 * time.Minute / time.Second)
}

// buildStaticParams builds the turn-invariant request prefix: the sorted tool
// definitions (including the advertised terminal submit tool), the sampling
// parameters, the system prompt, and the cache breakpoints on those blocks. It
// deliberately leaves params.Messages unset — the initial user message is a
// per-execution input added by assembleParams — so the static prefix can be
// reassembled independently of the conversation it fronts. It returns the
// assembled params, the running count of cache breakpoints already placed (so
// the caller can respect maxCacheBreakpoints when placing any further markers),
// and a flag indicating that an explicitly-set temperature was dropped for a
// model that does not accept sampling params, so the caller can log the warning
// with its context. The cache breakpoints carry ttl: requests pass the
// executor's configured TTL, and the resume config digest passes none so the
// digest does not depend on it (see configDigest).
func (e *executor[Request, Response]) buildStaticParams(tools map[string]claudetool.Metadata[Response], ttl anthropic.CacheControlEphemeralTTL) (anthropic.MessageNewParams, int, bool, error) {
	// Build tool definitions for Claude, sorted by name for deterministic ordering.
	//
	// Why sort? The Anthropic API uses prompt caching to avoid re-processing the
	// same content on every turn. It works by hashing the request prefix (tools →
	// system prompt → messages, in that order). If the hash matches a previous
	// request, cached tokens are served at 10% of the normal input token price.
	//
	// Go maps iterate in non-deterministic order, so without sorting, the tool
	// definitions would serialize differently on every turn — producing a different
	// hash and invalidating the cache every time, even though the tools haven't
	// changed. Sorting by name ensures a stable hash across turns and executions.
	toolDefs := make([]anthropic.ToolUnionParam, 0, len(tools)+1)
	for _, meta := range tools {
		if e.omitToolReasoning {
			meta = meta.WithoutReasoning()
		}
		toolDefs = append(toolDefs, anthropic.ToolUnionParam{
			OfTool: &meta.Definition,
		})
	}
	// Advertise the terminal submit tool alongside the regular tools. It lives
	// outside the tools map — dispatch routes it through evaluateSubmission —
	// but the model discovers it the same way. A caller-registered tool with
	// the same name takes precedence, matching dispatch. The definition is
	// copied so cache breakpoints placed below never mutate executor state.
	if name := e.submitToolName(); name != "" {
		if _, exists := tools[name]; !exists {
			def := e.submitTool.Definition
			toolDefs = append(toolDefs, anthropic.ToolUnionParam{OfTool: &def})
		}
	}
	// Advertise the held-out ask-a-friend suspend tool the same way. It lives
	// outside the tools map — dispatch routes it to the suspension path rather
	// than a handler — but the model discovers it like any other tool. A
	// caller-registered tool of the same name is rejected in Execute, so the
	// no-collision case is all that reaches here. The definition is copied so
	// cache-breakpoint placement below never mutates executor state.
	if name := e.suspendToolName(); name != "" {
		if _, exists := tools[name]; !exists {
			def := *e.suspendTool
			toolDefs = append(toolDefs, anthropic.ToolUnionParam{OfTool: &def})
		}
	}
	slices.SortFunc(toolDefs, func(a, b anthropic.ToolUnionParam) int {
		return cmp.Compare(a.OfTool.Name, b.OfTool.Name)
	})

	// breakpoints counts the cache_control markers placed so far so the
	// running total stays within maxCacheBreakpoints. It starts from any
	// markers the caller placed on its own tool definitions — those consume
	// API budget just the same — so the executor's own placements degrade
	// (skip) rather than push the request past the limit and draw a
	// non-retryable 400. The first-user-block breakpoint is only placed when
	// room remains.
	//
	// Under the 1-hour TTL a caller's own markers are raised to 1 hour too: the
	// API rejects a request whose 1-hour entries follow a 5-minute one, and
	// tool definitions come first in the prefix. toolDefs holds copies, so the
	// caller's definitions are untouched.
	breakpoints := 0
	for i := range toolDefs {
		if cc := &toolDefs[i].OfTool.CacheControl; hasBreakpoint(*cc) {
			breakpoints++
			if ttl == anthropic.CacheControlEphemeralTTLTTL1h {
				cc.TTL = ttl
			}
		}
	}

	// Place a cache breakpoint on the last tool definition.
	//
	// A "breakpoint" (cache_control) tells the API: "everything from the start of
	// the request up to and including this block can be cached." The API hashes
	// that prefix — if the next request has the same hash, the cached computation
	// is reused instead of re-processing all those tokens.
	//
	// Tools come first in the API prefix order (tools → system → messages), so
	// a breakpoint here caches all tool definitions. This benefits both multi-turn
	// conversations (same tools every turn) and separate executions that share the
	// same tool set (cache is keyed by content hash, not by session).
	if e.cacheControl && len(toolDefs) > 0 && breakpoints < maxCacheBreakpoints &&
		!hasBreakpoint(toolDefs[len(toolDefs)-1].OfTool.CacheControl) {
		toolDefs[len(toolDefs)-1].OfTool.CacheControl = cacheMarker(ttl)
		breakpoints++
	}

	// Create request parameters. Messages are left unset here — assembleParams
	// supplies the initial user message.
	params := anthropic.MessageNewParams{
		Model:     e.modelName,
		MaxTokens: e.maxTokens,
		Tools:     toolDefs,
	}

	// Opus 4.7 removed the sampling-param fields (temperature, top_p, top_k);
	// the API returns a 400 when any are set to a non-default value. Gate here
	// so callers don't need model-aware logic.
	// See: https://platform.claude.com/docs/en/about-claude/models/whats-new-claude-4-7#sampling-parameters-removed
	dropTemperatureWarn := false
	switch {
	case supportsSamplingParams(e.capabilityModelName) && (e.thinkingBudgetTokens != nil || e.summarizeThinking):
		// Thinking requires temperature=1.0. This protocol constraint
		// still applies when an explicit route narrows caller-configurable
		// sampling parameters out.
		// See: https://docs.claude.com/en/docs/build-with-claude/extended-thinking#important-considerations-when-using-extended-thinking
		params.Temperature = anthropic.Float(1.0)
	case supportsSamplingParams(e.capabilityModelName) && !e.omitTemperature:
		params.Temperature = anthropic.Float(e.temperature)
	case e.temperatureSet:
		dropTemperatureWarn = true
	}

	// Summarized adaptive thinking sets only the display. A forced tool_choice
	// stays valid with it: the API accepts the pair and skips thinking on the
	// forced turn, unlike the extended-thinking budget WithThinking sends.
	if e.summarizeThinking {
		params.Thinking = anthropic.ThinkingConfigParamUnion{
			OfAdaptive: &anthropic.ThinkingConfigAdaptiveParam{
				Display: anthropic.ThinkingConfigAdaptiveDisplaySummarized,
			},
		}
	}

	// Reasoning effort (output_config.effort) controls thinking depth and overall
	// token spend. Empty leaves the model default (high); omitzero drops the field
	// when unset. GA on every serving backend (Vertex AI and the first-party API),
	// no beta header. It is the recommended depth control on models that removed
	// the extended-thinking budget (Opus 4.7+, Sonnet 5). The configured level is
	// resolved against the model's supported set (see effortForModel) so callers
	// don't need model-aware logic; Execute logs when the resolution is not exact.
	if resolved := effortForModel(e.capabilityModelName, e.effort); resolved != "" {
		params.OutputConfig.Effort = resolved
	}

	// Add system instructions if provided
	if e.systemInstructions != nil {
		systemPrompt, err := e.systemInstructions.Build()
		if err != nil {
			return anthropic.MessageNewParams{}, 0, false, fmt.Errorf("building system prompt: %w", err)
		}
		systemBlock := anthropic.TextBlockParam{Text: systemPrompt}
		// Place a second cache breakpoint on the system prompt. Since the API prefix
		// order is tools → system → messages, this breakpoint caches both the tool
		// definitions AND the system prompt together. On subsequent turns, the API
		// reads both from cache instead of re-processing them as fresh input tokens.
		if e.cacheControl && breakpoints < maxCacheBreakpoints {
			systemBlock.CacheControl = cacheMarker(ttl)
			breakpoints++
		}
		params.System = []anthropic.TextBlockParam{systemBlock}
	}

	return params, breakpoints, dropTemperatureWarn, nil
}

// variantLogArgs returns the log fields that name the conversation's system
// instructions variant, and the refusal fallback's when it differs.
func (e *executor[Request, Response]) variantLogArgs() []any {
	if e.fallbackVariantDiffers {
		return []any{"variant", e.systemVariant, "fallback_variant", e.fallbackVariant}
	}
	return []any{"variant", e.systemVariant}
}

// recordSystemInstructions records on trace the variant and the digest of
// system, the system block buildStaticParams put on the request, and the
// refusal fallback's variant when it differs. A request without system
// instructions records nothing.
func (e *executor[Request, Response]) recordSystemInstructions(ctx context.Context, trace *agenttrace.Trace[Response], system []anthropic.TextBlockParam) {
	if len(system) == 0 {
		return
	}
	var fallback promptbuilder.Variant
	if e.fallbackVariantDiffers {
		fallback = e.fallbackVariant
	}
	execshared.RecordSystemInstructions(ctx, trace, system[0].Text, e.systemVariant, fallback)
}

// assembleParams builds the base request parameters shared by every turn: it
// calls buildStaticParams for the turn-invariant prefix (sorted tool
// definitions, the system prompt, the sampling parameters, and their cache
// breakpoints), then adds the initial user message and the optional
// first-user-block breakpoint. promptSuffix is the built user-prompt suffix
// (see WithUserPromptSuffix); when non-empty the initial user message is
// rendered as two text blocks — prompt, then suffix — and an empty string
// preserves the single-block shape. It returns the assembled params and a flag
// indicating that an explicitly-set temperature was dropped for a model that
// does not accept sampling params, so the caller can log the warning with its
// context. Pulling this out of Execute keeps the breakpoint placement and the
// breakpoint-count guard in one place that tests can drive directly without a
// live client.
func (e *executor[Request, Response]) assembleParams(prompt, promptSuffix string, tools map[string]claudetool.Metadata[Response]) (anthropic.MessageNewParams, bool, error) {
	params, breakpoints, dropTemperatureWarn, err := e.buildStaticParams(tools, e.cacheTTL)
	if err != nil {
		return anthropic.MessageNewParams{}, false, err
	}

	// Create initial messages, starting with the user prompt. When a suffix is
	// configured, the initial user message carries two text blocks — the
	// rendered prompt, then the suffix — so the first-user-block breakpoint
	// below ends a cacheable prefix that executions differing only in the
	// suffix can share. Without a suffix the single-block shape is preserved.
	firstUserContent := []anthropic.ContentBlockParamUnion{
		anthropic.NewTextBlock(prompt),
	}
	if promptSuffix != "" {
		firstUserContent = append(firstUserContent, anthropic.NewTextBlock(promptSuffix))
	}
	params.Messages = []anthropic.MessageParam{{
		Role:    anthropic.MessageParamRoleUser,
		Content: firstUserContent,
	}}

	// Optionally place a cache breakpoint on the first user content block (the
	// rendered prompt). Messages come last in the API prefix order, so this
	// caches everything before it — the tool definitions, the system prompt,
	// and the rendered prompt block — together. For agents whose first user
	// message carries a large payload and whose loop spans several turns, this
	// lets the API read that payload from cache on turns after the first
	// instead of re-billing it at full price. When a user prompt suffix is
	// configured it lives in the NEXT block, deliberately outside this
	// prefix, so executions that differ only in the suffix still share the
	// cache entry the breakpoint ends. Off by default; only applied when
	// a breakpoint slot remains, so it can never push a request past the API
	// limit. The breakpoint lives on the per-block ContentBlockParamUnion, so
	// it travels with the message as params.Messages grows across turns.
	//
	// This is the last breakpoint the executor places, so the running count is
	// only read here; it is not incremented afterward.
	if e.cacheControl && e.cacheFirstUserBlock && breakpoints < maxCacheBreakpoints &&
		len(params.Messages) > 0 && len(params.Messages[0].Content) > 0 {
		if tb := params.Messages[0].Content[0].OfText; tb != nil {
			tb.CacheControl = cacheMarker(e.cacheTTL)
		}
	}

	// Optionally force the terminal submit tool on the first turn. This is the
	// last field set so it overrides the default (unset = auto). When a deferral
	// gate tool is registered the first turn stays at auto so the model can call
	// that tool first; the force is then applied on a later turn by the turn
	// loop. See shouldForceSubmitOnFirstTurn for the exact condition.
	if name := e.submitToolName(); name != "" && e.shouldForceSubmitOnFirstTurn(tools) {
		params.ToolChoice = submitToolChoice(e.capabilityModelName, name)
	}

	return params, dropTemperatureWarn, nil
}

// submitToolName returns the configured terminal submit tool's name, or "" when
// no submit tool is registered. The default name "submit_result" is used when a
// submit tool is registered without an explicit name.
func (e *executor[Request, Response]) submitToolName() string {
	if e.submitTool.Handler == nil {
		return ""
	}
	if e.submitTool.Definition.Name == "" {
		return "submit_result"
	}
	return e.submitTool.Definition.Name
}

// evaluateSubmission runs the terminal submit tool handler for a single call
// and gates its accepted response on the registered result validators via
// execshared.GateSubmission (see there for the gate semantics). It returns
// the tool result to send back to the model and whether the response
// committed as the run's final result (written through resultPtr).
func (e *executor[Request, Response]) evaluateSubmission(
	ctx context.Context,
	toolUse anthropic.ToolUseBlock,
	args map[string]any,
	trace *agenttrace.Trace[Response],
	resultPtr *Response,
) (map[string]any, bool, error) {
	return execshared.GateSubmission(ctx, e.submitTool.Handler(ctx, toolUse, trace),
		trace, toolUse.ID, toolUse.Name, args,
		e.resultValidators, e.telemetry, e.submitToolName(), resultPtr)
}

// textRedirectText is the user turn appended after a text-only turn. Where
// the submit tool can be forced, the next turn can only be that call, and
// the text says so. On an automatic-only model nothing is forced, and a
// text-only turn deep in a run is usually a statement of intent ("I'll now
// run X") rather than a finished task: while roomToWork (the caller's tools
// are registered and the turn budget leaves room to use them before
// submitting) the text asks for that work as tool calls, with the terminal
// tool only at the end.
func textRedirectText(modelName, submitToolName string, roomToWork bool) string {
	if roomToWork && model.Resolve(modelName).AutomaticToolChoiceOnly {
		return fmt.Sprintf("Your last message was text, which nothing reads. If it described work still to do, do that work now with tool calls. Call the %s tool only when the task is complete, or when you cannot complete it, with what you established and what blocked you.", submitToolName)
	}
	return fmt.Sprintf("You must call the %s tool to return your response. Do not respond with plain text. If you encountered an error or cannot complete the task, call %s with an appropriate error or summary.", submitToolName, submitToolName)
}

// submitToolChoice steers terminal submission where the model permits it.
// Auto-only models retain the existing redirect/nudge prompt and turn limit;
// accepting a final result still requires the submit handler and validators.
func submitToolChoice(modelName, toolName string) anthropic.ToolChoiceUnionParam {
	if model.Resolve(modelName).AutomaticToolChoiceOnly {
		return anthropic.ToolChoiceUnionParam{}
	}
	return anthropic.ToolChoiceParamOfTool(toolName)
}

// shouldForceSubmitOnFirstTurn reports whether the forced submit tool_choice
// should be applied on the first turn. It is true only when the option is
// enabled and either no deferral gate tool is named or the named gate tool is
// not registered for this run. When the gate tool IS registered, the first turn
// stays at auto so the model can call it before being forced to finalize.
func (e *executor[Request, Response]) shouldForceSubmitOnFirstTurn(tools map[string]claudetool.Metadata[Response]) bool {
	if !e.forceSubmitToolChoice {
		return false
	}
	if e.forceSubmitDeferUntilTool == "" {
		return true
	}
	_, gateRegistered := tools[e.forceSubmitDeferUntilTool]
	return !gateRegistered
}

// shouldNudgeFinalize reports whether the early-finalize instruction should be
// injected on this turn. It fires once the investigative tool-call count
// reaches the threshold, and only when:
//   - a positive threshold is configured (zero disables the nudge),
//   - the nudge has not already been sent this execution, and
//   - a terminal submit tool is configured to steer the model toward.
//
// A non-positive threshold or an empty submit tool name always returns false,
// preserving identical behavior for callers that do not opt in.
func shouldNudgeFinalize(threshold, liveToolCalls int, alreadyNudged bool, submitToolName string) bool {
	if threshold <= 0 || alreadyNudged || submitToolName == "" {
		return false
	}
	return liveToolCalls >= threshold
}

// nearDeadline reports whether ctx has a deadline less than within after now.
// A context with no deadline, or a non-positive within, is never near.
func nearDeadline(ctx context.Context, now time.Time, within time.Duration) bool {
	if within <= 0 {
		return false
	}
	deadline, ok := ctx.Deadline()
	return ok && deadline.Sub(now) < within
}

// nextPromptTokens is at most the size of the next request before this turn's
// tool results: the prompt this turn was sent, whose cached parts input_tokens
// leaves out, plus this turn's output.
func nextPromptTokens(u anthropic.Usage) int64 {
	return u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens + u.OutputTokens
}

// overPromptBudget reports whether a turn's prompt reached a positive
// threshold with a submit tool to steer toward.
func overPromptBudget(threshold, promptTokens int64, submitToolName string) bool {
	return threshold > 0 && submitToolName != "" && promptTokens >= threshold
}

// nudgeFinalize asks the model to call its submit tool now, and forces that
// tool on the next turn when force is set and the model allows it.
func (e *executor[Request, Response]) nudgeFinalize(ctx context.Context, params *anthropic.MessageNewParams, metric, submitToolName string, force bool, text string) {
	e.telemetry.RecordToolCall(ctx, metric)
	params.Messages = append(params.Messages, anthropic.MessageParam{
		Role:    anthropic.MessageParamRoleUser,
		Content: []anthropic.ContentBlockParamUnion{anthropic.NewTextBlock(text)},
	})
	// The API refuses a forced choice while thinking is on; the text still goes.
	if force && e.thinkingBudgetTokens == nil {
		params.ToolChoice = submitToolChoice(e.capabilityModelName, submitToolName)
	}
}

// tracePrompt returns the full effective prompt for trace recording: the
// bound payload plus the operator-authored suffix when one is configured,
// joined the same way the single-prompt backends fold them. Traces must show
// everything the model was given — for multi-pass agents the suffix is the
// only thing distinguishing the passes.
func tracePrompt(prompt, promptSuffix string) string {
	if promptSuffix == "" {
		return prompt
	}
	return prompt + "\n\n" + promptSuffix
}

// supportsSamplingParams reports whether the Anthropic API accepts the
// temperature, top_p, and top_k parameters for the given model. Claude models
// with the Opus 4.7 adaptive-thinking surface removed these parameters and
// return a 400 ("`temperature` is deprecated for this model.") when any of
// them is set to a non-default value; the per-model table lives in the model
// package. Ids outside the Claude routing shape never hit the removed
// surface, so they keep the parameters.
// See: https://platform.claude.com/docs/en/about-claude/models/whats-new-claude-4-7#sampling-parameters-removed
func supportsSamplingParams(modelName string) bool {
	info := model.Resolve(modelName)
	return info.Backend != model.BackendClaude || info.SamplingParams
}

// supportsExtendedThinkingBudget reports whether the Anthropic API accepts the
// extended-thinking budget parameter (thinking.type="enabled", budget_tokens=N)
// for the given model. The models that removed sampling params removed the
// budget parameter with them; the per-model table lives in the model package.
// See: https://platform.claude.com/docs/en/about-claude/models/whats-new-claude-4-7#extended-thinking-budgets-removed
func supportsExtendedThinkingBudget(modelName string) bool {
	info := model.Resolve(modelName)
	return info.Backend != model.BackendClaude || info.ExtendedThinkingBudget
}

// effortForModel resolves a configured effort level against the model's
// supported set (model.Resolve): exact where the model takes the full scale,
// the nearest supported level otherwise ("xhigh" clamps down to "high" on
// models that predate it), and dropped entirely (empty) on models that reject
// the effort parameter. This mirrors the nearest-supported mappings the
// googleexecutor and chatcompletionexecutor apply to the same provider-neutral scale,
// so swapping models never turns a tuned effort into a request error. Execute
// logs when the resolution is not exact.
func effortForModel(modelName string, level anthropic.OutputConfigEffort) anthropic.OutputConfigEffort {
	if level == "" {
		return ""
	}
	info := model.Resolve(modelName)
	switch {
	case info.SupportsEffort(effort.Level(level)):
		return level
	case len(info.Efforts) == 0:
		// The model rejects the effort parameter entirely: drop it.
		return ""
	case level == anthropic.OutputConfigEffortXhigh:
		// Effort-capable model that predates xhigh: clamp to the nearest
		// supported level.
		return anthropic.OutputConfigEffortHigh
	default:
		return level
	}
}

// availableToolNames returns the sorted names of every tool the model can
// call: the registered tools, plus the heldOut names that dispatch outside
// the tool map (the terminal submit tool, the suspend tool). Callers pass a
// held-out name only while it routes, so a shadowed or unconfigured name
// never reaches the list. The unknown-tool result carries the list, so a
// model that misspells or invents a tool name can correct the call.
func availableToolNames[Meta any](tools map[string]Meta, heldOut ...string) []string {
	names := make([]string, 0, len(tools)+len(heldOut))
	for name := range tools {
		names = append(names, name)
	}
	names = append(names, heldOut...)
	slices.Sort(names)
	return slices.Compact(names)
}
