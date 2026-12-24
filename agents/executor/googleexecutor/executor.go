/*
Copyright 2025 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package googleexecutor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/checkpoint"
	"chainguard.dev/driftlessaf/agents/effort"
	agentexecutor "chainguard.dev/driftlessaf/agents/executor"
	"chainguard.dev/driftlessaf/agents/executor/internal/execshared"
	"chainguard.dev/driftlessaf/agents/executor/internal/telemetry"
	"chainguard.dev/driftlessaf/agents/executor/retry"
	"chainguard.dev/driftlessaf/agents/internal/calltiming"
	"chainguard.dev/driftlessaf/agents/internal/frameworktext"
	"chainguard.dev/driftlessaf/agents/metrics"
	"chainguard.dev/driftlessaf/agents/model"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/result"
	"chainguard.dev/driftlessaf/agents/schema"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"chainguard.dev/driftlessaf/agents/toolcall/googletool"
	"chainguard.dev/driftlessaf/workqueue"
	"github.com/chainguard-dev/clog"
	"google.golang.org/genai"
)

// Interface defines the contract for Google AI executors
type Interface[Request promptbuilder.Bindable, Response any] interface {
	// Execute runs the Google AI conversation with the given request and tools
	// Optional seed tool calls can be provided - these will be executed and their results prepended to the conversation
	Execute(ctx context.Context, request Request, tools map[string]googletool.Metadata[Response], seedToolCalls ...*genai.FunctionCall) (Response, error)
}

// DefaultMaxTurns is the default maximum number of conversation turns (LLM
// round-trips) before the executor aborts. Each turn corresponds to one
// Gemini API call. This prevents runaway loops when the model keeps calling
// tools without converging on a result.
const DefaultMaxTurns = 200

// maxConsecutiveNudges bounds how many turns in a row the executor answers
// with a corrective nudge before giving up. A nudge follows a turn with
// neither text nor a tool call, a turn cut off at the output token limit, and
// a malformed function call. Each nudge resends the whole conversation, so an
// unbounded run of them spends the turn budget on a model that is stuck.
//
// Three is enough to absorb the observed transient rate while still failing
// fast when a model is genuinely stuck: the enricher golden suite measured a
// ~5% per-call empty rate, which three attempts drives to ~0.01%.
const maxConsecutiveNudges = 3

// recitationNudge goes with the one retry of a turn Gemini blocked for
// recitation.
const recitationNudge = "Your last response was blocked because it recited existing text verbatim. Give it again in " +
	"your own words: paraphrase and summarise, and do not quote source code or documents verbatim beyond short " +
	"identifiers, file paths and line numbers."

// DefaultToolCallConcurrency is the default bound on how many of a single
// turn's tool calls run concurrently. Models routinely emit several
// independent function calls in one turn (parallel function calling);
// dispatching their handlers concurrently cuts wall-clock latency. Override
// with WithToolCallConcurrency — a value of 1 restores strictly sequential
// dispatch.
const DefaultToolCallConcurrency = 10

// executor is the private implementation of Interface
type executor[Request promptbuilder.Bindable, Response any] struct {
	client             *genai.Client
	prompt             *promptbuilder.Prompt
	model              string
	capabilityModel    string
	temperature        float32
	temperatureSet     bool // WithTemperature was applied
	omitTemperature    bool
	maxOutputTokens    int32
	maxTurns           int // maximum conversation turns before aborting
	systemInstructions *promptbuilder.Prompt

	// systemResolver is the system instructions WithSystemInstructions set,
	// and appendedSystemInstructions the prompts WithAppendedSystemInstructions
	// adds after them. New resolves and joins them into systemInstructions,
	// and records the variant they resolved to in systemVariant.
	systemResolver             promptbuilder.Resolver
	appendedSystemInstructions []*promptbuilder.Prompt
	systemVariant              promptbuilder.Variant

	// userPromptSuffix, when non-nil, is an operator-authored prompt appended
	// to the built user prompt with a blank-line separator. See
	// WithUserPromptSuffix for which requests are bound into it.
	userPromptSuffix *promptbuilder.Prompt

	responseMIMEType string
	responseSchema   *genai.Schema
	thinkingBudget   *int32                              // nil = disabled, non-nil = enabled with budget
	effortLevel      effort.Level                        // "" = unset; resolved per model via thinkingConfigForEffort
	submitTool       googletool.SubmitMetadata[Response] // opt-in: set via WithSubmitResultProvider
	suspendTool      *genai.FunctionDeclaration          // opt-in: set via WithSuspendTool; nil disables suspension
	suspendOnSubmit  bool                                // opt-in: set via WithSuspendOnSubmit
	telemetry        *telemetry.Recorder                 // shared GenAI metrics recorder, built after options in New
	retryConfig      retry.RetryConfig                   // retry configuration for transient Vertex AI errors
	// retryRequestTimeouts opts into retrying context.DeadlineExceeded from a
	// client-level request timeout while the caller's overall context is active.
	retryRequestTimeouts bool
	resourceLabels       map[string]string      // resource labels for GCP billing attribution
	attribution          agenttrace.Attribution // canonical and compatibility route attribution

	// capacityFallback, when non-nil, receives one more attempt at a request
	// the provider rejected for capacity once the retry policy is exhausted.
	// Set via WithCapacityFallback.
	capacityFallback *genai.Client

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

	// cacheControl enables Vertex AI context caching. When true, the executor
	// creates a CachedContent resource containing system instructions and tool
	// definitions, then references it in GenerateContentConfig instead of setting
	// SystemInstruction and Tools directly. Cached tokens are served at reduced
	// cost with a configurable TTL.
	// Enabled by default — disable with WithoutCacheControl() if needed.
	// See: https://cloud.google.com/vertex-ai/generative-ai/docs/context-cache/context-cache-overview
	cacheControl bool

	// cacheTTL is the time-to-live for cached content resources.
	// Default: 30 minutes. Can be overridden via WithCacheTTL().
	cacheTTL time.Duration

	// cacheMu protects all cache-related mutable state below.
	cacheMu             sync.Mutex
	cachedContentName   string    // resource name of active CachedContent ("" = none)
	cachedContentExpiry time.Time // when the current cache expires
	// unextendableCache names a cache whose TTL extension failed, so sends do
	// not retry the extension on every request until it expires.
	unextendableCache string
	// extendingCache names the cache whose TTL one execution is extending
	// outside cacheMu, so others neither wait for nor repeat that extension.
	extendingCache string
	// cacheRetryAfter holds off CachedContent creation after the provider
	// rejected a create with a 4xx that an immediate retry would repeat.
	// Until then requests send system instructions and tools inline. The
	// hold lasts one cache TTL, so a rejection that persists costs one create
	// per TTL and a temporary one (an IAM grant still propagating) recovers.
	// Guarded by cacheMu.
	cacheRetryAfter time.Time
	// cacheUnsupported skips CachedContent for models that reject explicit
	// caches. Set in New and read-only afterwards.
	cacheUnsupported bool

	// toolCallConcurrency bounds how many of a single turn's function calls run
	// concurrently when the model emits more than one (parallel function
	// calling). Defaults to DefaultToolCallConcurrency. A value of 1 runs the
	// turn's function calls strictly in order, one at a time. Concurrent
	// dispatch is only safe when the registered tool handlers are themselves
	// safe for concurrent use (they share the trace, which is safe). Set via
	// WithToolCallConcurrency.
	toolCallConcurrency int
	// toolArgsWithheld polices every run's "Executing tool call" line even when
	// no tool declares an argument log policy. See WithToolArgsWithheld.
	toolArgsWithheld bool

	// toolReasoning, when non-nil, overrides whether tools carry the reasoning
	// parameter that googletool.FromTool injects. When nil, the parameter is
	// left out when model.Resolve reports OmitToolReasoning. Set via
	// WithToolReasoning.
	toolReasoning *bool

	// omitToolReasoning is toolReasoning resolved against the model in New.
	omitToolReasoning bool

	// thinkingSummaries, when non-nil, overrides whether requests ask for
	// thinking summaries. When nil, they are asked for unless model.Resolve
	// reports OmitThinkingSummaries. Set via WithThinkingSummaries.
	thinkingSummaries *bool

	// includeThoughts is thinkingSummaries resolved against the model in New.
	includeThoughts bool
}

// New creates a new Google AI executor with the given configuration
func New[Request promptbuilder.Bindable, Response any](
	client *genai.Client,
	prompt *promptbuilder.Prompt,
	options ...Option[Request, Response],
) (Interface[Request, Response], error) {
	if prompt == nil {
		return nil, errors.New("prompt is required")
	}

	// Create GenAI metrics for observability
	// Uses a unified meter across all executors, with model name as a dimension
	genaiMetrics := metrics.NewGenAI("chainguard.ai.agents")

	// Create executor with defaults
	exec := &executor[Request, Response]{
		client:              client,
		prompt:              prompt,
		model:               "gemini-4-hydrogen",        // Default to Gemini 4 Hydrogen
		capabilityModel:     "gemini-4-hydrogen",        // Same identity on the legacy path
		temperature:         0.1,                        // Default for Gemini 2.x only; see generationConfig
		maxOutputTokens:     8192,                       // Default max tokens
		maxTurns:            DefaultMaxTurns,            // Default max conversation turns
		retryConfig:         retry.DefaultRetryConfig(), // Default retry config for rate limit handling
		cacheControl:        true,                       // Context caching on by default — see cacheControl field comment
		cacheTTL:            30 * time.Minute,           // Default cache TTL
		toolCallConcurrency: DefaultToolCallConcurrency, // Concurrent tool dispatch by default — see WithToolCallConcurrency
		attribution: agenttrace.Attribution{
			ProviderName: "gcp.vertex_ai",
			System:       agenttrace.SystemGoogleVertex,
		},

		// The base schema-conformance validator is always first: submissions
		// must honor the constraints declared in the Response type's
		// jsonschema tags before any caller-registered validator runs.
		resultValidators: []callbacks.ResultValidator[Response]{schema.ResultValidator[Response]()},
	}

	// Apply options
	for _, opt := range options {
		if err := opt(exec); err != nil {
			return nil, fmt.Errorf("failed to apply option: %w", err)
		}
	}
	// Checked after all options so the order WithSuspendTool and
	// WithSubmitResultProvider were applied in does not matter.
	if st := exec.suspendTool; st != nil {
		if err := execshared.ValidateSuspendToolName(st.Name, exec.submitToolName()); err != nil {
			return nil, err
		}
	}
	if exec.suspendOnSubmit && exec.submitTool.Handler == nil {
		return nil, errors.New("WithSuspendOnSubmit requires a submit tool (WithSubmitResultProvider)")
	}
	// The output-token limit and the thinking-budget check depend on the
	// final model, so they are validated after all options have been applied.
	info := model.Resolve(exec.capabilityModel)
	if limit := cmp.Or(info.MaxOutputTokens, defaultMaxOutputTokensLimit); int64(exec.maxOutputTokens) > limit {
		return nil, fmt.Errorf("max output tokens %d exceeds the maximum of %d for model %q", exec.maxOutputTokens, limit, exec.capabilityModel)
	}
	if exec.thinkingBudget != nil && info.NoThinkingBudget {
		return nil, fmt.Errorf("model %q rejects a thinking budget: set its thinking level with WithEffort instead of WithThinking", exec.capabilityModel)
	}
	exec.cacheUnsupported = info.NoExplicitContextCache
	// Resolved after options so WithModel, WithRoutedModel,
	// WithToolReasoning and WithThinkingSummaries may come in any order.
	exec.omitToolReasoning = info.OmitToolReasoning
	if exec.toolReasoning != nil {
		exec.omitToolReasoning = !*exec.toolReasoning
	}
	exec.includeThoughts = !info.OmitThinkingSummaries
	if exec.thinkingSummaries != nil {
		exec.includeThoughts = *exec.thinkingSummaries
	}
	if exec.omitToolReasoning && exec.submitTool.NoReasoning != nil {
		exec.submitTool = *exec.submitTool.NoReasoning
	}
	if err := exec.resolveSystemInstructions(); err != nil {
		return nil, err
	}
	// Effort resolution needs the final model and max_output_tokens, so it is
	// validated after all options have been applied.
	if exec.effortLevel != "" {
		if exec.thinkingBudget != nil {
			return nil, errors.New("WithEffort is incompatible with WithThinking: configure exactly one depth control")
		}
		if !usesThinkingLevel(exec.capabilityModel) {
			// Mirrors the WithThinking constraint: the API counts thinking and
			// output tokens together against max_output_tokens.
			if budget := thinkingBudgetForEffort(exec.effortLevel); budget > 0 && budget >= exec.maxOutputTokens {
				return nil, fmt.Errorf("effort %q maps to thinking budget %d, which must be less than max_output_tokens (%d); raise WithMaxOutputTokens or lower the effort", exec.effortLevel, budget, exec.maxOutputTokens)
			}
		}
	}

	// The recorder is built after options so it captures the final model and
	// resource labels.
	codeFromError := responseCodeFromError
	if exec.retryRequestTimeouts {
		codeFromError = responseCodeFromErrorWithRequestTimeout
	}
	exec.telemetry = telemetry.NewRecorder(genaiMetrics, exec.model, exec.attribution.LogicalModel, exec.attribution.ProviderName, exec.resourceLabels, codeFromError)

	return exec, nil
}

// resolveSystemInstructions resolves e's system instructions once, against
// its logical model, and joins the appended prompts onto the result.
func (e *executor[Request, Response]) resolveSystemInstructions() error {
	if e.systemResolver != nil {
		prompt, variant, err := e.systemResolver.Resolve(e.capabilityModel)
		if err != nil {
			return fmt.Errorf("resolving system instructions for model %q: %w", e.capabilityModel, err)
		}
		if prompt == nil {
			return fmt.Errorf("resolving system instructions for model %q: the resolver returned no prompt", e.capabilityModel)
		}
		e.systemInstructions, e.systemVariant = prompt, variant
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

// Execute implements the Interface
// Optional seed tool calls can be provided - these will be executed and their results prepended to the conversation
func (e *executor[Request, Response]) Execute(
	ctx context.Context,
	request Request,
	tools map[string]googletool.Metadata[Response],
	seedToolCalls ...*genai.FunctionCall,
) (resp Response, err error) {
	// Guard against incompatible combination: thinking mode + seed tool calls.
	// When ThinkingConfig is set, Gemini requires that model turns with FunctionCall
	// parts also include Thought parts. Synthetic seed turns have no Thought parts,
	// causing a Vertex AI API validation error.
	if (e.thinkingBudget != nil || e.effortLevel != "") && len(seedToolCalls) > 0 {
		return resp, errors.New("seed tool calls cannot be used with thinking mode: " +
			"synthetic function call history is missing required thought blocks")
	}

	// Bind the request to the prompt
	boundPrompt, err := request.Bind(e.prompt)
	if err != nil {
		return resp, fmt.Errorf("failed to bind request to prompt: %w", err)
	}

	// Build the prompt string
	prompt, err := boundPrompt.Build()
	if err != nil {
		return resp, fmt.Errorf("failed to build prompt: %w", err)
	}

	// Gemini takes no cache breakpoints, so a configured user prompt suffix
	// is concatenated onto the prompt; WithUserPromptSuffix describes how
	// that keeps the payload a cacheable prefix.
	suffix, err := promptbuilder.BindSuffix(e.userPromptSuffix, request)
	if err != nil {
		return resp, err
	}
	prompt, err = execshared.AppendUserPromptSuffix(prompt, suffix)
	if err != nil {
		return resp, err
	}

	// Start a trace for this execution — done completes and records
	trace, done := agenttrace.StartTrace[Response](ctx, prompt)
	defer func() {
		done(resp, err)
	}()

	setup, err := e.prepareRun(ctx, tools)
	if err != nil {
		return resp, err
	}
	history := []*genai.Content{{
		Role:  genai.RoleUser,
		Parts: []*genai.Part{{Text: prompt}},
	}}
	return e.runConversation(ctx, trace, setup, tools, history, seedToolCalls, 0, e.maxTurns)
}

// runSetup is the request configuration a run sends on every turn.
type runSetup struct {
	config           *genai.GenerateContentConfig
	toolDeclarations []*genai.FunctionDeclaration
	// usedCache reports that config references a CachedContent instead of
	// carrying the system instruction and tools inline.
	usedCache bool
	// cacheCreationTokens is the size of a cache this run created, recorded
	// on its first turn.
	cacheCreationTokens int64
	// systemInstruction and tools are the content the cache holds, kept so a
	// run can replace an expired cache or send them inline.
	systemInstruction *genai.Content
	tools             []*genai.Tool
}

// staticRequest builds the turn-invariant request: generation settings,
// system instruction and tool declarations, all inline. The resume config
// digest is taken over it.
func (e *executor[Request, Response]) staticRequest(tools map[string]googletool.Metadata[Response]) (*genai.GenerateContentConfig, []*genai.FunctionDeclaration, error) {
	submitToolName := e.submitToolName()

	// Build tool definitions, sorted by name for deterministic ordering.
	//
	// Why sort? Vertex AI context caching hashes the cached content (system
	// instructions + tools). Go maps iterate in non-deterministic order, so
	// without sorting, the tool definitions could serialize differently on each
	// call — producing different cache content even though the tools haven't
	// changed. Sorting by name ensures stable content across calls.
	toolDeclarations := make([]*genai.FunctionDeclaration, 0, len(tools)+2)
	for _, meta := range tools {
		if e.omitToolReasoning {
			meta = meta.WithoutReasoning()
		}
		toolDeclarations = append(toolDeclarations, meta.Definition)
	}
	// Advertise the terminal submit tool alongside the regular tools. It lives
	// outside the tools map — dispatch routes it through evaluateSubmission —
	// but the model discovers it the same way. A caller-registered tool with
	// the same name takes precedence, matching dispatch.
	if submitToolName != "" {
		if _, exists := tools[submitToolName]; !exists {
			toolDeclarations = append(toolDeclarations, e.submitTool.Definition)
		}
	}
	// The suspend tool is advertised the same way. A caller tool of the same
	// name fails the run in runConversation rather than shadowing it.
	if name := e.suspendToolName(); name != "" {
		if _, exists := tools[name]; !exists {
			toolDeclarations = append(toolDeclarations, e.suspendTool)
		}
	}
	slices.SortFunc(toolDeclarations, func(a, b *genai.FunctionDeclaration) int {
		return cmp.Compare(a.Name, b.Name)
	})

	config := e.generationConfig()

	if e.systemInstructions != nil {
		systemPrompt, err := e.systemInstructions.Build()
		if err != nil {
			return nil, nil, fmt.Errorf("building system prompt: %w", err)
		}
		config.SystemInstruction = &genai.Content{
			Parts: []*genai.Part{{Text: systemPrompt}},
		}
	}

	if len(toolDeclarations) > 0 {
		config.Tools = []*genai.Tool{{FunctionDeclarations: toolDeclarations}}
	}

	// Add response MIME type if provided
	if e.responseMIMEType != "" {
		config.ResponseMIMEType = e.responseMIMEType
	}

	// Add response schema if provided
	if e.responseSchema != nil {
		config.ResponseSchema = e.responseSchema
	}

	// Add thinking configuration if enabled. WithEffort and WithThinking are
	// mutually exclusive (enforced in New), so at most one branch applies.
	switch {
	case e.thinkingBudget != nil:
		config.ThinkingConfig = &genai.ThinkingConfig{
			IncludeThoughts: e.includeThoughts,
			ThinkingBudget:  e.thinkingBudget,
		}
	case e.effortLevel != "":
		config.ThinkingConfig = thinkingConfigForEffort(e.capabilityModel, e.effortLevel, e.includeThoughts)
	}
	return config, toolDeclarations, nil
}

// prepareRun builds the run's request configuration, moving the system
// instruction and tools into a context cache when one is available.
func (e *executor[Request, Response]) prepareRun(ctx context.Context, tools map[string]googletool.Metadata[Response]) (runSetup, error) {
	config, toolDeclarations, err := e.staticRequest(tools)
	if err != nil {
		return runSetup{}, err
	}
	setup := runSetup{config: config, toolDeclarations: toolDeclarations}

	// When using CachedContent, SystemInstruction and Tools MUST NOT be set
	// on GenerateContentConfig — they are already in the cache.
	if e.cacheControl && !e.cacheUnsupported && (config.SystemInstruction != nil || len(config.Tools) > 0) {
		cacheName, createdTokens, err := e.getOrCreateCache(ctx, config.SystemInstruction, config.Tools)
		switch {
		case errors.Is(err, errCacheCreationHeld):
			// A recent create was rejected and already logged; send inline.
		case err != nil:
			clog.WarnContext(ctx, "Failed to create cached content, falling back to non-cached mode", "error", err)
		default:
			config.CachedContent = cacheName
			setup.systemInstruction, setup.tools = config.SystemInstruction, config.Tools
			config.SystemInstruction, config.Tools = nil, nil
			setup.cacheCreationTokens = createdTokens
			setup.usedCache = true
		}
	}
	return setup, nil
}

// recordSystemInstructions records on trace the variant and the digest of the
// system instruction setup sends, inline or in its context cache. A run
// without system instructions records nothing.
func (e *executor[Request, Response]) recordSystemInstructions(ctx context.Context, trace *agenttrace.Trace[Response], setup runSetup) {
	system := setup.config.SystemInstruction
	if setup.usedCache {
		system = setup.systemInstruction
	}
	if system == nil || len(system.Parts) == 0 {
		return
	}
	execshared.RecordSystemInstructions(ctx, trace, system.Parts[0].Text, e.systemVariant, "")
}

// runConversation drives the bounded turn loop shared by Execute and Resume.
// history is the conversation so far: its last content is the user input the
// first turn sends. Turns are numbered from startTurn, and the run gets
// budget of them.
func (e *executor[Request, Response]) runConversation(
	ctx context.Context,
	trace *agenttrace.Trace[Response],
	setup runSetup,
	tools map[string]googletool.Metadata[Response],
	history []*genai.Content,
	seedToolCalls []*genai.FunctionCall,
	startTurn, budget int,
) (resp Response, err error) {
	e.recordSystemInstructions(ctx, trace, setup)
	config, toolDeclarations, usedCache := setup.config, setup.toolDeclarations, setup.usedCache
	// pendingCacheCreationTokens holds cache-write tokens not yet attributed
	// to a trace turn: the initial creation, and any mid-run re-creation.
	pendingCacheCreationTokens := setup.cacheCreationTokens
	// recordUnsentCacheCreation records a cache write that no request has
	// sent on a turn of its own. A run can end before it sends a request, on
	// a seeded submission or an error before the first turn, and Vertex has
	// billed the cache the run created by then. A suspension must call it
	// before trace.Suspend, which ends the trace.
	recordUnsentCacheCreation := func(err error) {
		if pendingCacheCreationTokens == 0 {
			return
		}

		llmTurn := trace.BeginTurnWithAttribution(startTurn, e.model, e.servingAttribution(usedCache))
		llmTurn.RecordCacheTokens(0, pendingCacheCreationTokens)
		pendingCacheCreationTokens = 0
		execshared.FailTurnUnlessSuspended(llmTurn, err)
		llmTurn.End()
	}
	defer func() {
		recordUnsentCacheCreation(err)
	}()
	// pendingCacheRecoveries holds the errors of expired-cache recoveries
	// that succeeded, until the turn that sent the recovered request records
	// them.
	var pendingCacheRecoveries []error

	// submitToolName is the configured terminal tool the model calls to
	// return its result. Empty when no submit tool is registered.
	submitToolName := e.submitToolName()

	// Create a new chat session with optional seed messages
	clog.InfoContext(ctx, "Creating Google AI chat session",
		"model", e.model,
		"variant", e.systemVariant,
	)

	// Seed tool calls extend history below. The chat is then created from the
	// first n-1 entries and the first turn sends the last.

	// finalResult stores the result if a tool sets it
	var finalResult Response
	finalResultPtr := &finalResult

	// isSubmit and isSuspend route the terminal submit tool and the suspend
	// tool in executeToolCall's dispatch switch. heldOut is their union:
	// execshared.DispatchToolCalls runs those calls only after every sibling
	// handler has finished. A submission's validators may read state the
	// siblings produce, and a suspension must capture the siblings' real
	// results.
	suspendToolName := e.suspendToolName()
	isSubmit, isSuspend, heldOut, err := execshared.HeldOutPartition(tools, submitToolName, e.submitTool.Handler != nil, suspendToolName, e.suspendTool != nil)
	if err != nil {
		return resp, err
	}
	heldOutNames := make([]string, 0, 2)
	if isSubmit(submitToolName) {
		heldOutNames = append(heldOutNames, submitToolName)
	}
	if isSuspend(suspendToolName) {
		heldOutNames = append(heldOutNames, suspendToolName)
	}

	// Held-out submit and suspend tools are absent from the map, so in a
	// policed run they carry no policy and their arguments are withheld.
	policies := make(map[string]*toolcall.ArgLogPolicy, len(tools))
	for name, t := range tools {
		policies[name] = t.LogPolicy
	}
	argLog := execshared.NewArgLogRedactor(policies, e.toolArgsWithheld, heldOutNames...)

	// executeToolCall runs a single function call and returns its response
	// part. The handler writes any terminal result into resultPtr; each call
	// gets its own slot on the concurrent path so handlers never race on the
	// same pointer. The committed return reports that the terminal submit tool
	// accepted the call and the registered result validators passed, so
	// resultPtr holds the run's final result — even when that result is the
	// zero value.
	executeToolCall := func(call *genai.FunctionCall, resultPtr *Response) (*genai.Part, bool, error) {
		kvs := make([]any, 0, 4+2*len(call.Args))
		kvs = append(kvs, "tool", argLog.ToolName(call.Name), "id", call.ID)
		kvs = argLog.AppendArgs(kvs, call.Name, call.Args)
		clog.InfoContext(ctx, "Executing tool call", kvs...)

		// Record tool call metric
		e.telemetry.RecordToolCall(ctx, call.Name)

		// Find and execute the handler for this tool
		var toolResponse *genai.FunctionResponse
		committed := false
		switch toolMeta, found := tools[call.Name]; {
		case found:
			// Execute the tool handler
			toolResponse = toolMeta.Handler(ctx, call, trace, resultPtr)
			// Preserve the model's universal `reasoning` argument on
			// the recorded call (handlers record curated param maps
			// that drop it).
			if r, ok := call.Args["reasoning"].(string); ok {
				trace.AttachToolCallReasoning(call.ID, r)
			}
		case isSubmit(call.Name):
			// Terminal submit tool: parse the call, gate the parsed response
			// on the registered result validators, and only then commit it as
			// the run's final result. A rejected submission returns the
			// validators' findings as the tool result so the model can address
			// them and submit again — the loop continues.
			result, com, err := e.evaluateSubmission(ctx, call, trace, resultPtr)
			if err != nil {
				return nil, false, err
			}
			committed = com
			toolResponse = &genai.FunctionResponse{ID: call.ID, Name: call.Name, Response: result}
		case isSuspend(call.Name):
			// The suspend call's real result is the answer a resume supplies.
			// This placeholder never reaches the model: a terminal result in
			// the same turn ends the run, and otherwise the consumption loop
			// drops it.
			toolResponse = &genai.FunctionResponse{ID: call.ID, Name: call.Name, Response: map[string]any{"status": checkpoint.StatusAwaitingAnswer}}
		default:
			// The name is unregistered by definition on this branch, so it is
			// model text: ToolName withholds it and the trace below keeps it.
			clog.ErrorContext(ctx, "Unknown function call requested by model", "function", argLog.ToolName(call.Name))
			toolResponse = googletool.Error(call, "%s", frameworktext.GeminiUnknownFunction(call.Name))

			// Record bad tool call for unknown function. The wrapped sentinel
			// lets consumers single out the class with errors.Is instead of
			// matching the model-controlled function name in the message; the
			// no-errors eval scorer gates on it.
			trace.BadToolCall(call.ID, call.Name, call.Args, fmt.Errorf("unknown function %q: %w", call.Name, agenttrace.ErrUnknownTool))
		}

		return &genai.Part{FunctionResponse: toolResponse}, committed, nil
	}

	// Execute seed tool calls and build complete history
	for _, call := range seedToolCalls {
		clog.InfoContext(ctx, "Pre-executing seed tool call", "tool", call.Name, "id", call.ID)

		// Guard turns a handler panic into the run's error, as
		// DispatchToolCalls does for a turn's calls.
		var (
			part      *genai.Part
			committed bool
		)
		err := execshared.Guard(call.Name, func() (err error) {
			part, committed, err = executeToolCall(call, finalResultPtr)
			return err
		})
		if err != nil {
			return resp, err
		}

		// Check if a tool set the final result during seed execution. The
		// committed flag is the submit tool's explicit signal; the zero-value
		// check preserves the legacy contract for regular tools that write a
		// non-zero result through their result pointer.
		if e.suspendOnSubmit && committed {
			// The submission suspends the run before its first turn, with
			// the seed call pending in the history's last model content.
			paused := &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{{FunctionCall: call}},
			}
			history = append(history, paused)
			susp, err := e.buildSubmitSuspension(history, paused, nil, tools, startTurn-1, startTurn+budget, call, 0, trace.ID)
			if err != nil {
				return resp, err
			}
			clog.InfoContext(ctx, "Suspending Google AI agent execution on its seeded submission", "id", call.ID)
			recordUnsentCacheCreation(nil)
			trace.Suspend(susp.Reason)
			e.telemetry.RecordTurns(ctx, 0, false)
			return finalResult, susp
		}
		if !e.suspendOnSubmit && (committed || !reflect.ValueOf(finalResult).IsZero()) {
			clog.InfoContext(ctx, "Seed tool set final result, exiting immediately")
			return finalResult, nil
		}

		// Add model response with function call and function response
		history = append(history, &genai.Content{
			Role: "model",
			Parts: []*genai.Part{{
				FunctionCall: call,
			}},
		}, &genai.Content{
			Role:  "user",
			Parts: []*genai.Part{part},
		})
	}

	// Create chat with first n-1 messages, send last message separately
	chat, err := e.client.Chats.Create(ctx, e.model, config, history[:len(history)-1])
	if err != nil {
		return resp, fmt.Errorf("failed to create chat with model %q: %w", e.model, err)
	}

	// The GenAI SDK omits both an invalid model response and the user input
	// that produced it from the curated history used by the next Send. Track
	// the pre-send history and input ourselves so response-level recovery can
	// rebuild the chat and replay the request together with its nudge. Without
	// this, a malformed or empty first response leaves the retry with only the
	// nudge and no original task. The snapshot supplies the model role an
	// answer omitted, so it can seed a new chat.
	var historyBeforeLastSend []*genai.Content
	var lastInputParts []*genai.Part
	send := func(ctx context.Context, parts ...*genai.Part) (*genai.GenerateContentResponse, error) {
		historyBeforeLastSend = withModelRole(chat.History(true))
		lastInputParts = slices.Clone(parts)
		if usedCache {
			e.extendCache(ctx, config.CachedContent)
		}
		response, err := chat.Send(ctx, parts...)
		if !usedCache || !isCacheExpiredError(err) {
			return response, err
		}
		// The executor shares one CachedContent across executions, so a run
		// can outlive it when extendCache could not keep it alive. Replace
		// the cache and resend this request once rather than failing the run.
		e.telemetry.RecordAPIRequest(ctx, err)
		clog.WarnContext(ctx, "Context cache expired mid-run, recreating it", "cache_name", config.CachedContent, "error", err)
		recovered := []error{err}
		cacheName, createdTokens, cerr := e.replaceExpiredCache(ctx, config.CachedContent, setup.systemInstruction, setup.tools)
		if cerr != nil {
			clog.WarnContext(ctx, "Failed to replace expired context cache, sending system instruction and tools inline for the rest of the run", "error", cerr)
			recovered = append(recovered, cerr)
			usedCache = false
			config.CachedContent = ""
			config.SystemInstruction = setup.systemInstruction
			config.Tools = setup.tools
		} else {
			config.CachedContent = cacheName
			pendingCacheCreationTokens += createdTokens
		}
		// The newer error leads each join so retry classification sees it: a
		// transient failure while recovering stays retryable.
		rebuilt, rerr := e.client.Chats.Create(ctx, e.model, config, historyBeforeLastSend)
		if rerr != nil {
			return nil, errors.Join(append([]error{fmt.Errorf("rebuilding chat after cache expiry: %w", rerr)}, recovered...)...)
		}
		chat = rebuilt
		response, rerr = chat.Send(ctx, parts...)
		if rerr != nil {
			return nil, errors.Join(append([]error{rerr}, recovered...)...)
		}
		pendingCacheRecoveries = append(pendingCacheRecoveries, recovered...)
		return response, nil
	}
	// sendFallback sends parts once through the capacity fallback client with
	// the history the rejected request carried, then records the exchange on
	// a primary chat as chat.Send would have, so the next turn returns to the
	// primary client in the state the primary's own answer would leave.
	sendFallback := func(ctx context.Context, parts ...*genai.Part) (*genai.GenerateContentResponse, error) {
		seed := withModelRole(chat.History(true))
		fallbackChat, err := e.capacityFallback.Chats.Create(ctx, e.model, config, seed)
		if err != nil {
			return nil, fmt.Errorf("creating capacity fallback chat: %w", err)
		}
		response, err := fallbackChat.Send(ctx, parts...)
		if err != nil {
			return nil, err
		}
		// The history is built here rather than read from the fallback chat:
		// its curated history drops an unusable answer together with the
		// input that produced it, which the trace and the next turn's
		// recovery both need. Chats.Create rejects content without a role,
		// so the seed and the answer carry the model role the provider
		// omitted; Chats.Create curates the history as chat.Send would.
		history := append(slices.Clone(seed), &genai.Content{Role: genai.RoleUser, Parts: parts}, answerContent(response))
		rebuilt, err := e.client.Chats.Create(ctx, e.model, config, history)
		if err != nil {
			return nil, fmt.Errorf("rebuilding chat after capacity fallback: %w", err)
		}
		chat = rebuilt
		return response, nil
	}
	// lastExchangeDropped reports whether the chat left the last request and
	// its answer out of the history the next send carries, as the SDK does
	// for an answer with no usable parts. A follow-up must then resend that
	// request rather than rely on the history.
	lastExchangeDropped := func() bool {
		return len(chat.History(true)) <= len(historyBeforeLastSend)
	}
	replayLastInput := func(ctx context.Context, nudge genai.Part) ([]*genai.Part, error) {
		if len(lastInputParts) == 0 {
			return nil, errors.New("cannot recover invalid response without a previous input")
		}
		rebuilt, err := e.client.Chats.Create(ctx, e.model, config, historyBeforeLastSend)
		if err != nil {
			return nil, fmt.Errorf("rebuilding chat after invalid response: %w", err)
		}
		chat = rebuilt
		// The Gemini API rejects a turn whose text follows its function
		// responses ("Requests ending with a model turn are not supported"),
		// so the nudge goes before them. A turn without function responses
		// keeps the nudge after the original input.
		if slices.ContainsFunc(lastInputParts, func(p *genai.Part) bool { return p != nil && p.FunctionResponse != nil }) {
			return append([]*genai.Part{&nudge}, lastInputParts...), nil
		}
		return append(slices.Clone(lastInputParts), &nudge), nil
	}

	// The first turn sends the last history entry: the prompt, or the last
	// seed tool response.
	clog.InfoContext(ctx, "Sending final message")
	req := &modelRequest{
		parts:      history[len(history)-1].Parts,
		operation:  "send_initial_message",
		errContext: "failed to send final message",
	}

	// Handle the conversation loop with bounded turns to prevent runaway executions.
	var responseText string
	// The named err return is load-bearing: the deferred Fail call below reads
	// it at function exit. Every error path must use `return ..., err` (or set
	// the named err before bare-returning) — a bare return inside a nested
	// block where err is shadowed via `:=` would silently bypass Fail.
	// nudges counts the consecutive turns answered with a corrective nudge,
	// bounded by maxConsecutiveNudges. A turn with text or a tool call resets
	// it, so only a run of unusable turns fails the run.
	nudges := 0
	// recited is set while the turn being answered is the one retry of a
	// response blocked for recitation.
	recited := false

	// callModel sends req as llmTurn's model call, so the turn's span covers
	// the call, and records the response's token counts and the answering
	// attempt's latency on the turn.
	callModel := func(llmTurn *agenttrace.LLMTurn[Response], serving agenttrace.ServingContext, req *modelRequest) (*genai.GenerateContentResponse, error) {
		// Per-turn retry config wires transient API errors that the retry
		// recovers from into the turn's Errors list. Without this, retries
		// that eventually succeed leave no trace of the transients in BQ.
		// Also count every retried attempt in genai.api.requests; the final
		// attempt is counted by sendWithRetry after RetryWithBackoff.
		turnCfg := e.retryConfig
		turnCfg.OnAttemptError = llmTurn.RecordError
		turnCfg = e.telemetry.WithAPIRequestCounter(ctx, turnCfg)
		var fallback func(context.Context) (*genai.GenerateContentResponse, error)
		if e.capacityFallback != nil && !continuesAutomatically(config) {
			fallback = func(ctx context.Context) (*genai.GenerateContentResponse, error) {
				return sendFallback(ctx, req.parts...)
			}
		}
		response, latency, err := e.sendWithRetry(ctx, turnCfg, req.operation, req.errContext, func(ctx context.Context) (*genai.GenerateContentResponse, error) {
			return send(ctx, req.parts...)
		}, fallback)
		if err == nil && response == nil {
			err = fmt.Errorf("%s: model returned a nil response", req.errContext)
		}
		if err != nil {
			// A failed request still wrote any cache created for it, and no
			// later turn records that write.
			if pendingCacheCreationTokens > 0 {
				llmTurn.RecordCacheTokens(0, pendingCacheCreationTokens)
				pendingCacheCreationTokens = 0
			}
			return nil, err
		}
		for _, rerr := range pendingCacheRecoveries {
			llmTurn.RecordError(rerr)
		}
		pendingCacheRecoveries = nil

		var cacheReadTokens int64
		if response.UsageMetadata != nil {
			serving.ServiceTier, serving.InferenceMode = servedTierAndMode(response.UsageMetadata.TrafficType)
			if err := llmTurn.RecordServingContext(serving); err != nil {
				clog.WarnContext(ctx, "Failed to record serving context", "error", err)
			}
			inputTokens, outputTokens := inputOutputTokenCounts(response.UsageMetadata)
			llmTurn.RecordTokens(inputTokens, outputTokens)
			llmTurn.RecordReasoningTokens(int64(response.UsageMetadata.ThoughtsTokenCount))
			cacheReadTokens = int64(response.UsageMetadata.CachedContentTokenCount)
		}
		execshared.RecordCallLatency(ctx, trace, llmTurn, latency)

		// Cache creation prepares the context for the request this turn sent,
		// so its token count belongs to this turn.
		// Cache reads are recorded even without cacheControl: Gemini reports
		// implicit cache hits in CachedContentTokenCount and bills them at the
		// cache-read rate.
		createdTokens := pendingCacheCreationTokens
		pendingCacheCreationTokens = 0
		if cacheReadTokens > 0 || createdTokens > 0 {
			llmTurn.RecordCacheTokens(cacheReadTokens, createdTokens)
		}
		return response, nil
	}

	// executeTurn sends req, then processes the response it gets back: it
	// runs the requested tools, or returns the request the next turn sends.
	executeTurn := func(turn int, req *modelRequest) (_ Response, _ *modelRequest, _ bool, err error) {
		var zero Response
		attribution := e.servingAttribution(usedCache)
		llmTurn := trace.BeginTurnWithAttribution(turn, e.model, attribution)
		defer func() {
			// A suspension is an intentional halt, not a failure, so it does
			// not fail the turn.
			execshared.FailTurnUnlessSuspended(llmTurn, err)
			llmTurn.End()
		}()

		response, err := callModel(llmTurn, attribution.Serving, req)
		if err != nil {
			return zero, nil, true, err
		}

		clog.InfoContext(ctx, "Received response from model", "candidates_count", len(response.Candidates))

		if len(response.Candidates) == 0 {
			// A blocked prompt returns no candidate; only PromptFeedback says why.
			if fb := response.PromptFeedback; fb != nil && fb.BlockReason != "" {
				return zero, nil, true, fmt.Errorf("no content generated - prompt blocked (%s): %q", fb.BlockReason, fb.BlockReasonMessage)
			}
			return zero, nil, true, errors.New("no content generated - no candidates")
		}

		candidate := response.Candidates[0]

		// Capture per-turn LLM payload alongside RecordTokens. Unlike the
		// claude/openai executors (which capture params.Messages before the
		// SDK call), the genai chat handle owns conversation state — so we
		// read it from chat.History(false), which at this point includes the
		// just-returned response. PromptMessages therefore carries the full
		// context the model saw *plus* its own response; Completion holds
		// just the response candidate. The redundancy is benign — SQL queries
		// pick the column matching the question, and prompt_hash stays unique
		// per (context, response) pair. History(false) is uncurated so
		// malformed/filtered turns persist verbatim, matching the security
		// posture documented on agenttrace.SpanEventType; a chat rebuilt
		// after a cache expiry or a capacity fallback starts from curated
		// history, so turns filtered before the rebuild are absent. Gated
		// inside on agenttrace.WithPayloadsEnabled.
		if err := llmTurn.RecordRequest(chat.History(false)); err != nil {
			clog.WarnContext(ctx, "failed to record llm prompt payload", "error", err)
		}
		if err := llmTurn.RecordResponse(candidate.Content); err != nil {
			clog.WarnContext(ctx, "failed to record llm response payload", "error", err)
		}

		// Check for safety/blocking reasons before processing content
		if candidate.FinishReason == genai.FinishReasonSafety {
			clog.WarnContext(ctx, "Gemini blocked response due to safety filters",
				"finish_message", candidate.FinishMessage,
				"safety_ratings", candidate.SafetyRatings)
			return zero, nil, true, fmt.Errorf("response blocked by safety filters: %s", candidate.FinishMessage)
		}

		// A recitation block is about the wording of this one response, so
		// the turn is asked again once, told to paraphrase. A second block in
		// a row is the model's answer and fails the run.
		if candidate.FinishReason == genai.FinishReasonRecitation {
			clog.WarnContext(ctx, "Gemini blocked response due to recitation concerns",
				"finish_message", candidate.FinishMessage, "retried", recited)
			if recited {
				return zero, nil, true, fmt.Errorf("response blocked due to recitation: %s", candidate.FinishMessage)
			}
			recited = true
			retryParts, err := replayLastInput(ctx, genai.Part{Text: recitationNudge})
			if err != nil {
				return zero, nil, true, err
			}
			return zero, &modelRequest{
				parts:      retryParts,
				operation:  "send_recitation_retry",
				errContext: "failed to send retry message after a recitation block",
			}, false, nil
		}

		// countNudge counts this turn as one the executor answers with a
		// corrective nudge. It returns an error once more than
		// maxConsecutiveNudges turns in a row needed one. reason names this
		// turn's problem in the log and the error.
		countNudge := func(reason string) error {
			nudges++
			if nudges > maxConsecutiveNudges {
				clog.ErrorContext(ctx, "Model returned an unusable response repeatedly",
					"reason", reason, "attempts", nudges, "turn", turn)
				return fmt.Errorf(
					"unexpected response format from model (%s) after %d consecutive attempts", reason, nudges)
			}
			return nil
		}

		// Check for MAX_TOKENS - response was truncated due to output token limit
		if candidate.FinishReason == genai.FinishReasonMaxTokens {
			if err := countNudge(fmt.Sprintf("stopped at the output token limit of %d", e.maxOutputTokens)); err != nil {
				return zero, nil, true, err
			}
			clog.WarnContext(ctx, "Gemini hit max output tokens limit, asking for more concise response",
				"finish_message", candidate.FinishMessage,
				"attempt", nudges,
				"turn", turn)

			// Ask the model to provide a more concise version. A truncated
			// answer with no usable parts leaves the history without the
			// request, so the nudge then carries the request again.
			retryMsg := genai.Part{Text: frameworktext.GeminiMaxTokens}
			retryParts := []*genai.Part{&retryMsg}
			if lastExchangeDropped() {
				var err error
				if retryParts, err = replayLastInput(ctx, retryMsg); err != nil {
					return zero, nil, true, err
				}
			}
			return zero, &modelRequest{
				parts:      retryParts,
				operation:  "send_max_tokens_retry",
				errContext: "failed to send retry message after hitting max tokens",
			}, false, nil
		}

		// Check for malformed function call
		if candidate.FinishReason == genai.FinishReasonMalformedFunctionCall {
			if err := countNudge("malformed function call"); err != nil {
				return zero, nil, true, err
			}
			// On this finish reason the message quotes the call the model
			// failed to emit, arguments included, so only its size is logged.
			clog.WarnContext(ctx, "Model attempted a malformed function call, asking it to retry",
				"finish_message_bytes", len(candidate.FinishMessage),
				"attempt", nudges,
				"turn", turn)

			// Build available function names for retry message
			var funcNames []string
			for _, decl := range toolDeclarations {
				funcNames = append(funcNames, decl.Name)
			}

			// Send a message asking the model to try again with retry for transient errors
			retryMsg := genai.Part{Text: frameworktext.GeminiMalformedCall(funcNames)}
			retryParts, err := replayLastInput(ctx, retryMsg)
			if err != nil {
				return zero, nil, true, err
			}
			return zero, &modelRequest{
				parts:      retryParts,
				operation:  "send_malformed_retry",
				errContext: "failed to send retry message after malformed function call",
			}, false, nil
		}

		// retryDegenerateTurn nudges the model after a turn that produced nothing
		// usable, and reports whether it handled the case.
		//
		// A turn with no content, no parts, or neither text nor a tool call is a
		// degenerate turn rather than a judgement, and it is transient: it was
		// the most common non-deterministic CI failure across the model-backed
		// suites. Nudging matches the max-tokens and malformed-function-call
		// branches above.
		//
		// Only unset/STOP finish reasons are retried. An explicit blocking reason
		// is a decision, not noise, and must not burn three more calls to say the
		// same thing; recitation gets its own single retry above.
		retryDegenerateTurn := func(what string) (*modelRequest, bool, error) {
			switch candidate.FinishReason {
			case "", genai.FinishReasonStop:
			default:
				return nil, false, nil
			}
			if err := countNudge(what); err != nil {
				return nil, true, err
			}
			clog.WarnContext(ctx, "Model returned an unusable response, asking it to continue",
				"reason", what, "attempt", nudges, "turn", turn)
			retryMsg := genai.Part{Text: frameworktext.GeminiEmptyTurn}
			retryParts, err := replayLastInput(ctx, retryMsg)
			if err != nil {
				return nil, true, err
			}
			return &modelRequest{
				parts:      retryParts,
				operation:  "send_empty_response_retry",
				errContext: "failed to send retry message after an empty response",
			}, true, nil
		}

		if candidate.Content == nil {
			if next, handled, err := retryDegenerateTurn("candidate content is nil"); handled {
				if err != nil {
					return zero, nil, true, err
				}
				return zero, next, false, nil
			}
			clog.ErrorContext(ctx, "Gemini returned nil content",
				"finish_reason", candidate.FinishReason,
				"finish_message", candidate.FinishMessage)
			return zero, nil, true, fmt.Errorf("no content generated - candidate content is nil (finish_reason=%v, finish_message=%q)",
				candidate.FinishReason, candidate.FinishMessage)
		}

		if len(candidate.Content.Parts) == 0 {
			if next, handled, err := retryDegenerateTurn("no parts in candidate"); handled {
				if err != nil {
					return zero, nil, true, err
				}
				return zero, next, false, nil
			}
			clog.ErrorContext(ctx, "Gemini returned empty parts",
				"finish_reason", candidate.FinishReason,
				"finish_message", candidate.FinishMessage)
			return zero, nil, true, fmt.Errorf("no content generated - no parts in candidate (finish_reason=%v, finish_message=%q)",
				candidate.FinishReason, candidate.FinishMessage)
		}

		// Check for function calls or text. The answer is every text part in
		// order: a long decode merges one part per provider request.
		var toolCalls []*genai.FunctionCall
		var hasText bool
		var turnText strings.Builder

		for i, part := range candidate.Content.Parts {
			switch {
			case part.Thought:
				// Gated on the WithPayloadsEnabled opt-in inside AppendReasoning:
				// raw thinking is confidential completion content, not structural
				// metadata, so it is only captured when payloads are enabled.
				trace.AppendReasoning(agenttrace.ReasoningContent{
					Thinking: part.Text,
				})
				clog.InfoContext(ctx, "Found thought part",
					"part_index", i,
					"thinking_length", len(part.Text))
			case part.Text != "":
				turnText.WriteString(part.Text)
				hasText = true
				clog.InfoContext(ctx, "Found text part",
					"part_index", i,
					"text_length", len(part.Text))
			case part.FunctionCall != nil:
				toolCalls = append(toolCalls, part.FunctionCall)
				clog.InfoContext(ctx, "Found function call part",
					"part_index", i,
					"function_name", argLog.ToolName(part.FunctionCall.Name),
					"function_id", part.FunctionCall.ID)
			default:
				clog.WarnContext(ctx, "Found part with unexpected content", "part_index", i)
			}
		}
		if hasText {
			responseText = turnText.String()
		}
		if hasText || len(toolCalls) > 0 {
			nudges = 0
			recited = false
		}

		// If there are tool calls, execute them and send responses
		if len(toolCalls) > 0 {
			// Dispatch the turn's function calls under a bounded pool; calls
			// of tools that declare AfterSiblings run once it drains, and
			// submit calls after those — see
			// execshared.DispatchToolCalls for the concurrency and
			// submit-quiesce semantics. Each handler writes into its own result
			// slot so the shared finalResultPtr is never raced; the response
			// parts are then consumed in the model's original order and the
			// first terminal result (in order) ends the run. Tool handlers must
			// be safe for concurrent use when concurrency exceeds 1.
			type toolOutcome struct {
				committed bool
				err       error
			}
			outcomes := make([]toolOutcome, len(toolCalls))
			perCallResults := make([]Response, len(toolCalls))
			parts := make([]*genai.Part, len(toolCalls))

			if err := execshared.DispatchToolCalls(toolCalls, e.toolCallConcurrency,
				func(call *genai.FunctionCall) string { return call.Name },
				func(call *genai.FunctionCall) bool { return tools[call.Name].AfterSiblings },
				func(call *genai.FunctionCall) bool { return heldOut(call.Name) },
				func(i int, call *genai.FunctionCall) {
					part, committed, cerr := executeToolCall(call, &perCallResults[i])
					parts[i] = part
					outcomes[i] = toolOutcome{committed: committed, err: cerr}
				}); err != nil {
				return zero, nil, true, err
			}

			// slots holds each call's response part in call order. A pending
			// call's slot stays nil: its result is the answer a resume
			// supplies.
			slots := make([]*genai.Part, len(toolCalls))
			suspendIdx, submitIdx := -1, -1
			for i, call := range toolCalls {
				if outcomes[i].err != nil {
					return zero, nil, true, outcomes[i].err
				}
				if e.suspendOnSubmit && outcomes[i].committed {
					if submitIdx < 0 {
						submitIdx = i
						continue
					}
					// Only the turn's first submission is reviewed; a later
					// one must not read as accepted.
					parts[i] = extraSubmissionPart(call)
				}
				if isSuspend(call.Name) {
					if suspendIdx < 0 {
						suspendIdx = i
						continue
					}
					parts[i] = extraSuspendPart(call)
				}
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
					return perCallResults[i], nil, true, nil
				}
				slots[i] = parts[i]
			}

			// A submission that suspends the turn makes a sibling ask moot,
			// but the conversation goes on, so the ask needs a result.
			if submitIdx >= 0 && suspendIdx >= 0 {
				slots[suspendIdx] = notAskedPart(toolCalls[suspendIdx])
			}

			// A pending call suspends the run here. The curated history ends
			// with this turn's model content, which is what the next send
			// would build on.
			switch {
			case submitIdx >= 0:
				susp, err := e.buildSubmitSuspension(slices.Clone(chat.History(true)), candidate.Content, slots, tools, turn, startTurn+budget, toolCalls[submitIdx], submitIdx, trace.ID)
				if err != nil {
					return zero, nil, true, err
				}
				clog.InfoContext(ctx, "Suspending Google AI agent execution on its submission",
					"turn", turn, "id", toolCalls[submitIdx].ID)
				trace.Suspend(susp.Reason)
				e.telemetry.RecordTurns(ctx, turn+1, false)
				return perCallResults[submitIdx], nil, true, susp
			case suspendIdx >= 0:
				susp, err := e.buildSuspension(slices.Clone(chat.History(true)), candidate.Content, slots, tools, turn, startTurn+budget, toolCalls[suspendIdx], suspendIdx, trace.ID)
				if err != nil {
					return zero, nil, true, err
				}
				clog.InfoContext(ctx, "Suspending Google AI agent execution to await an answer",
					"turn", turn, "tool", toolCalls[suspendIdx].Name, "id", toolCalls[suspendIdx].ID)
				trace.Suspend(susp.Reason)
				e.telemetry.RecordTurns(ctx, turn+1, false)
				return zero, nil, true, susp
			}

			// The next turn sends the tool responses back to the chat.
			return zero, &modelRequest{
				parts:      slots,
				operation:  "send_tool_responses",
				errContext: "failed to send tool responses",
			}, false, nil
		}

		// When submit_result is configured, it is the only valid exit path.
		// If the model responds with text instead of calling submit_result,
		// redirect it back to use the tool.
		if e.submitTool.Handler != nil && hasText {
			clog.WarnContext(ctx, "Model responded with text instead of calling submit_result, redirecting")
			e.telemetry.RecordToolCall(ctx, "submit_result_redirect")

			return zero, &modelRequest{
				parts: []*genai.Part{{
					Text: frameworktext.SubmitRedirect(submitToolName),
				}},
				operation:  "send_submit_redirect",
				errContext: "failed to send submit_result redirect",
			}, false, nil
		}

		// Fallback: parse text response as JSON when submit_result is not configured
		if hasText {
			extractedResponse, err := result.Extract[Response](responseText)
			if err != nil {
				clog.ErrorContext(ctx, "Failed to parse AI response",
					"response", responseText,
					"error", err)
				return zero, nil, true, fmt.Errorf("failed to parse AI response: %w", err)
			}
			clog.InfoContext(ctx, "Successfully completed Google AI agent execution", "turns_completed", turn+1)
			e.telemetry.RecordTurns(ctx, turn+1, false)
			return extractedResponse, nil, true, nil
		}

		// Neither text nor a tool call: same degenerate turn, same handling.
		if next, handled, err := retryDegenerateTurn("no text and no tool calls"); handled {
			if err != nil {
				return zero, nil, true, err
			}
			return zero, next, false, nil
		}
		clog.ErrorContext(ctx, "Unexpected response format - no text and no tool calls")
		return zero, nil, true, errors.New("unexpected response format from model")
	}

	for i := range budget {
		turn := startTurn + i
		result, next, done, err := executeTurn(turn, req)
		// done=true on all terminal paths (including errors); || err != nil is a
		// safety net in case a future path sets err without setting done.
		if done || err != nil {
			return result, err
		}
		req = next
	}

	// The last turn returned a request that no turn has sent. A synthetic
	// turn sends it and records the response's tokens without processing the
	// response. Those tokens are billable, and turns[] is the source of truth
	// for cost analysis (DEV-1140), so leaving them off would undercount
	// maxTurns-exhausted runs.
	lastTurn := startTurn + budget
	attribution := e.servingAttribution(usedCache)
	llmTurn := trace.BeginTurnWithAttribution(lastTurn, e.model, attribution)
	if _, err := callModel(llmTurn, attribution.Serving, req); err != nil {
		llmTurn.Fail(err)
		llmTurn.End()
		return resp, err
	}
	llmTurn.End()

	clog.ErrorContext(ctx, "Agent exceeded maximum conversation turns", "max_turns", budget)
	e.telemetry.RecordTurns(ctx, lastTurn, true)
	return resp, fmt.Errorf("%w (%d)", agentexecutor.ErrMaxTurns, budget)
}

// modelRequest is the request a turn sends to the model: the parts, and the
// operation name and error context that sendWithRetry logs and wraps
// failures with.
type modelRequest struct {
	parts      []*genai.Part
	operation  string
	errContext string
}

// servingAttribution records cache TTL only when this execution attached
// cached content to its model requests.
func (e *executor[Request, Response]) servingAttribution(usedCache bool) agenttrace.Attribution {
	attribution := e.attribution
	attribution.Serving.ServiceTier = ""
	attribution.Serving.InferenceMode = ""
	if usedCache && e.cacheControl {
		ttl := int64(e.cacheTTL / time.Second)
		attribution.Serving.CacheTTLSeconds = &ttl
	}
	return attribution
}

func servedTierAndMode(traffic genai.TrafficType) (tier, mode string) {
	switch traffic {
	case genai.TrafficTypeOnDemandFlex:
		return string(genai.ServiceTierFlex), "flex"
	case genai.TrafficTypeOnDemand:
		return string(genai.ServiceTierStandard), "on_demand"
	default:
		return "", ""
	}
}

func (e *executor[Request, Response]) generationConfig() *genai.GenerateContentConfig {
	config := &genai.GenerateContentConfig{
		MaxOutputTokens: e.maxOutputTokens,
		Labels:          e.resourceLabels,
	}
	info := model.Resolve(e.capabilityModel)
	// A long-decode model stops each request at a per-request output cap,
	// which varies by model and sits below MaxOutputTokens, and returns a
	// continuation token. Ask the SDK to follow it, so one call returns the
	// whole generation up to MaxOutputTokens.
	//
	// A capacity fallback may run only for sends that cannot continue (see
	// continuesAutomatically), so it turns continuation off, but only when the
	// provider model the request names is a Google model known to answer in
	// one request. That takes precedence over the capability lookup, because a
	// routed logical name can alias any provider model. Any other model keeps
	// the SDK default, which continues, and never falls back: a long-decode
	// model the name does not reveal would otherwise stop at its first segment.
	switch {
	case e.capacityFallback != nil && answersInOneRequest(e.model):
		config.AutomaticContinuation = new(false)
	case info.LongDecode:
		config.AutomaticContinuation = new(true)
	}
	// Gemini 3 models are tuned for the provider's default temperature, and
	// low values can cause looping or degraded output, so the 0.1 executor
	// default applies only to Gemini 2.x. An explicit WithTemperature is sent
	// to any model that takes sampling parameters.
	if !e.omitTemperature && info.SamplingParams && (e.temperatureSet || !usesThinkingLevel(e.capabilityModel)) {
		config.Temperature = new(e.temperature)
	}
	return config
}

// singleRequestGemini matches a Gemini 1, 2, or 3 model id:
// gemini-<major>[.<minor>]-<name>, such as gemini-3.8-flash.
var singleRequestGemini = regexp.MustCompile(`^gemini-[1-3](\.[0-9]+)?-[a-z0-9][a-z0-9.-]*$`)

// answersInOneRequest reports whether name names a Google Gemini model of a
// generation known to return a whole answer in one request: Gemini 1 through
// 3, matched case-insensitively. Long decode, which continues across
// requests, arrived with Gemini 4, so any other model, including a later or
// malformed version or a resource such as an endpoint whose name does not
// reveal its model, reports false.
func answersInOneRequest(name string) bool {
	id, ok := googleModelID(name)
	return ok && singleRequestGemini.MatchString(strings.ToLower(id))
}

// googleModelID returns the bare model ID of a Vertex AI model name that names
// a Google publisher model: a bare ID, google/<id>,
// publishers/google/models/<id>, or
// projects/<p>/locations/<l>/publishers/google/models/<id>.
func googleModelID(name string) (string, bool) {
	const publisher = "publishers/google/models/"
	var id string
	if rest, ok := strings.CutPrefix(name, "projects/"); ok {
		project, rest, ok := strings.Cut(rest, "/")
		if !ok || project == "" {
			return "", false
		}
		rest, ok = strings.CutPrefix(rest, "locations/")
		if !ok {
			return "", false
		}
		location, rest, ok := strings.Cut(rest, "/")
		if !ok || location == "" {
			return "", false
		}
		if id, ok = strings.CutPrefix(rest, publisher); !ok {
			return "", false
		}
	} else if m, ok := strings.CutPrefix(name, publisher); ok {
		id = m
	} else if m, ok := strings.CutPrefix(name, "google/"); ok {
		id = m
	} else {
		id = name
	}
	if id == "" || strings.Contains(id, "/") {
		return "", false
	}
	return id, true
}

// answerContent returns the history entry for response when a chat is
// rebuilt: a copy of the first candidate's content under the model role,
// which Chats.Create requires, or an empty model turn when there is none.
// chat.Send records the candidate as received, so a role-less candidate needs
// the role supplied here.
func answerContent(response *genai.GenerateContentResponse) *genai.Content {
	if response == nil || len(response.Candidates) == 0 || response.Candidates[0].Content == nil {
		return &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{}}
	}
	answer := *response.Candidates[0].Content
	answer.Role = genai.RoleModel
	return &answer
}

// withModelRole returns a copy of history in which each entry without a role
// carries the model role. chat.Send records a role-less answer as received,
// and Chats.Create rejects such an entry when the history seeds a new chat.
func withModelRole(history []*genai.Content) []*genai.Content {
	out := make([]*genai.Content, len(history))
	for i, content := range history {
		if content != nil && content.Role == "" {
			copied := *content
			copied.Role = genai.RoleModel
			content = &copied
		}
		out[i] = content
	}
	return out
}

// continuesAutomatically reports whether a send under config may follow a
// continuation token with further requests. The SDK does that unless config
// turns it off. When a continued request fails, the SDK returns only the
// error and drops the segments already billed, so a capacity fallback would
// generate them again; such sends never fall back. This reads the request's
// configuration rather than its traffic, so it holds for any client.
func continuesAutomatically(config *genai.GenerateContentConfig) bool {
	return config.AutomaticContinuation == nil || *config.AutomaticContinuation
}

// submitToolName returns the configured terminal submit tool's name, or ""
// when no submit tool is registered. The default name "submit_result" is used
// when a submit tool is registered without an explicit name.
func (e *executor[Request, Response]) submitToolName() string {
	if e.submitTool.Handler == nil {
		return ""
	}
	if e.submitTool.Definition != nil && e.submitTool.Definition.Name != "" {
		return e.submitTool.Definition.Name
	}
	return "submit_result"
}

// evaluateSubmission runs the terminal submit tool handler for a single call
// and gates its accepted response on the registered result validators via
// execshared.GateSubmission (see there for the gate semantics). It returns
// the tool result to send back to the model and whether the response
// committed as the run's final result (written through resultPtr).
func (e *executor[Request, Response]) evaluateSubmission(
	ctx context.Context,
	call *genai.FunctionCall,
	trace *agenttrace.Trace[Response],
	resultPtr *Response,
) (map[string]any, bool, error) {
	return execshared.GateSubmission(ctx, e.submitTool.Handler(ctx, call, trace),
		trace, call.ID, call.Name, call.Args,
		e.resultValidators, e.telemetry, e.submitToolName(), resultPtr)
}

// sendWithRetry runs a single chat send under RetryWithBackoff, counts the
// final attempt on the API-request counter, and applies the shared error
// policy: errors from RequeueIfRetryable propagate unwrapped (the workqueue
// requeue path depends on the error type), any other failure is wrapped with
// errContext. send must make its request with the context it is given, which
// times that attempt. On success it records the response's usage metadata as
// OTel token metrics and returns the answering attempt's timing; per-turn
// token and latency attribution onto the trace happens in the caller, on the
// turn that wraps the call.
//
// With automatic continuation one send can make several requests; the timing
// is the last one's.
//
// A non-nil fallback gets one attempt when the retries end on a capacity
// rejection, before the requeue policy applies. The rejection is reported
// through cfg.OnAttemptError like any other attempt that was followed by
// another. The fallback's request is counted once. While the caller's
// context is live, a failed fallback leaves the capacity rejection to decide
// the requeue; otherwise the fallback's error is returned.
func (e *executor[Request, Response]) sendWithRetry(
	ctx context.Context,
	cfg retry.RetryConfig,
	operation, errContext string,
	send, fallback func(context.Context) (*genai.GenerateContentResponse, error),
) (*genai.GenerateContentResponse, agenttrace.TurnLatency, error) {
	isRetryable := func(err error) bool {
		return isRetryableVertexErrorWithin(ctx, err, e.retryRequestTimeouts)
	}
	var timer *calltiming.Timer
	attempt := func(send func(context.Context) (*genai.GenerateContentResponse, error)) (*genai.GenerateContentResponse, error) {
		timer = new(calltiming.Timer)
		response, err := send(timer.Context(ctx))
		return response, markRequestTimeout(ctx, err, e.retryRequestTimeouts)
	}
	response, err := retry.RetryWithBackoff(ctx, cfg, operation, isRetryable, func() (*genai.GenerateContentResponse, error) {
		return attempt(send)
	})
	if err != nil && fallback != nil && ctx.Err() == nil && isCapacityRejection(err) {
		clog.WarnContext(ctx, "Vertex AI rejected the request for capacity, sending it once through the capacity fallback client", "operation", operation, "error", err)
		if cfg.OnAttemptError != nil {
			cfg.OnAttemptError(fmt.Errorf("capacity rejection, retrying once through the capacity fallback client: %w", err))
		}
		rejection := err
		response, err = attempt(fallback)
		switch {
		case err == nil:
			e.telemetry.RecordAPIRequest(ctx, nil)
		case ctx.Err() != nil:
			// The caller's cancellation or deadline ends the item; it is
			// not a capacity rejection to requeue.
			e.telemetry.RecordAPIRequest(ctx, err)
		default:
			// The capacity rejection, not the fallback's error, decides the
			// requeue, so a fallback that fails for another reason leaves
			// the item on the delayed requeue it would take without one.
			// cfg.OnAttemptError records the fallback's failure on the turn
			// and counts the request, so it is not counted again here.
			clog.WarnContext(ctx, "capacity fallback failed, requeueing the capacity rejection", "operation", operation, "error", err)
			if cfg.OnAttemptError != nil {
				cfg.OnAttemptError(fmt.Errorf("capacity fallback failed: %w", err))
			} else {
				e.telemetry.RecordAPIRequest(ctx, err)
			}
			err = rejection
		}
	} else {
		e.telemetry.RecordAPIRequest(ctx, err)
	}
	if err != nil {
		// A request the transport dropped on every attempt fails the item as
		// infrastructure WITHOUT a requeue delay. A delayed requeue resets the
		// workqueue's attempt count, and a drop can repeat for one request (a
		// long decode that always outlives a proxy's stream limit), so it
		// stays on the counted path that dead-letters.
		if isTransportDrop(err) {
			clog.WarnContext(ctx, "Vertex AI request dropped by the transport on every attempt", "operation", operation, "error", err)
			return nil, agenttrace.TurnLatency{}, workqueue.InfrastructureError(fmt.Errorf("%s: %w", errContext, err))
		}
		if requeueErr := retry.RequeueIfRetryable(ctx, err, isRetryable, "Vertex AI"); requeueErr != nil {
			return nil, agenttrace.TurnLatency{}, requeueErr
		}
		return nil, agenttrace.TurnLatency{}, fmt.Errorf("%s: %w", errContext, err)
	}

	if response != nil && response.UsageMetadata != nil {
		e.recordTokenMetrics(ctx, response.UsageMetadata)
	}
	return response, timer.Latency(), nil
}

// errCacheCreationHeld reports that getOrCreateCache skipped the create
// because the provider rejected one less than a cache TTL ago.
var errCacheCreationHeld = errors.New("context cache creation held after a rejected create")

// getOrCreateCache returns the name of a valid CachedContent and the number of
// tokens used when this call creates it. On cache creation it records
// cache_creation metrics so the write is visible in dashboards. It is safe
// for concurrent use.
func (e *executor[Request, Response]) getOrCreateCache(ctx context.Context, systemInstruction *genai.Content, tools []*genai.Tool) (string, int64, error) {
	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()

	// Cache validity is TTL-only — tool set changes between calls are not detected.
	// Callers must ensure a stable tool set for the lifetime of this executor;
	// use WithoutCacheControl() if the tool set varies per call.
	// A reused cache must outlast the first send that references it. The
	// margin stays below the half-TTL point where extendCache resets the TTL,
	// so even a one-minute cache is reused and extended instead of replaced.
	reuseMargin := min(time.Minute, e.cacheTTL/4)
	if e.cachedContentName != "" && time.Now().Add(reuseMargin).Before(e.cachedContentExpiry) {
		return e.cachedContentName, 0, nil
	}
	// Checked under the lock so that callers queued behind a rejected create
	// do not each send one.
	if time.Now().Before(e.cacheRetryAfter) {
		return "", 0, errCacheCreationHeld
	}

	cached, err := e.client.Caches.Create(ctx, e.model, &genai.CreateCachedContentConfig{
		SystemInstruction: systemInstruction,
		Tools:             tools,
		TTL:               e.cacheTTL,
		DisplayName:       fmt.Sprintf("driftlessaf-%s", e.model),
	})
	// Caches.Create is a Vertex API call subject to the same quotas as
	// chat.Send; count it on the same counter so a cache-creation 429 storm
	// shows up on the rate-limit dashboard alongside chat-send 429s.
	e.telemetry.RecordAPIRequest(ctx, err)
	if err != nil {
		if isCacheBelowMinimumError(err) {
			// Content below the model's minimum is rejected on every create,
			// so skip creates for one TTL and send it inline. The held
			// sentinel keeps callers from logging a warning.
			e.cacheRetryAfter = time.Now().Add(e.cacheTTL)
			clog.InfoContext(ctx, "Cached content is below the model's explicit caching minimum, sending it inline", "model", e.model, "skip_until", e.cacheRetryAfter, "error", err)
			return "", 0, fmt.Errorf("%w: creating cached content: %w", errCacheCreationHeld, err)
		}
		if isCacheRejection(err) {
			e.cacheRetryAfter = time.Now().Add(e.cacheTTL)
			clog.WarnContext(ctx, "Holding context cache creation after the provider rejected a create", "model", e.model, "hold", e.cacheTTL, "error", err)
		}
		return "", 0, fmt.Errorf("creating cached content: %w", err)
	}

	e.cachedContentName = cached.Name
	e.cachedContentExpiry = cached.ExpireTime

	// Record cache creation metrics and log.
	var totalTokenCount int32
	if cached.UsageMetadata != nil {
		totalTokenCount = cached.UsageMetadata.TotalTokenCount
		if totalTokenCount > 0 {
			e.telemetry.RecordCacheTokens(ctx, 0, int64(totalTokenCount))
		}
	}

	clog.InfoContext(ctx, "Created context cache",
		"cache_name", cached.Name,
		"expire_time", cached.ExpireTime,
		"total_token_count", totalTokenCount,
	)

	return cached.Name, int64(totalTokenCount), nil
}

// replaceExpiredCache returns a valid CachedContent to use in place of the
// expired one the provider rejected, with the tokens written if this call
// created it. Concurrent executions that observe the same expiry share one
// replacement: only the first clears the stale name, and the rest find the new
// cache through getOrCreateCache.
func (e *executor[Request, Response]) replaceExpiredCache(ctx context.Context, expired string, systemInstruction *genai.Content, tools []*genai.Tool) (string, int64, error) {
	e.cacheMu.Lock()
	if e.cachedContentName == expired {
		e.cachedContentName = ""
	}
	e.cacheMu.Unlock()
	return e.getOrCreateCache(ctx, systemInstruction, tools)
}

// extendCache resets the shared CachedContent's TTL once less than half of it
// remains, so executions in flight keep a valid cache instead of recovering
// from its expiry. Executions sharing the cache extend it once between them:
// the first claims the extension under cacheMu and calls the provider after
// releasing it, so a slow update never holds up other executions' sends.
// A cache that has already been replaced is left to expire, and a failed
// extension is not retried for that cache: the expired-cache recovery covers
// the run instead. A failure caused by the caller's own cancellation says
// nothing about the cache, so another execution may still extend it.
func (e *executor[Request, Response]) extendCache(ctx context.Context, name string) {
	e.cacheMu.Lock()
	if name == e.extendingCache || name != e.cachedContentName || name == e.unextendableCache || time.Until(e.cachedContentExpiry) > e.cacheTTL/2 {
		e.cacheMu.Unlock()
		return
	}
	e.extendingCache = name
	e.cacheMu.Unlock()

	updated, err := e.client.Caches.Update(ctx, name, &genai.UpdateCachedContentConfig{TTL: e.cacheTTL})
	e.telemetry.RecordAPIRequest(ctx, err)

	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()
	if e.extendingCache == name {
		e.extendingCache = ""
	}
	if err != nil {
		if ctx.Err() == nil && name == e.cachedContentName {
			e.unextendableCache = name
		}
		clog.WarnContext(ctx, "Failed to extend context cache TTL", "cache_name", name, "error", err)
		return
	}
	if name == e.cachedContentName {
		e.cachedContentExpiry = updated.ExpireTime
	}
	clog.InfoContext(ctx, "Extended context cache TTL", "cache_name", name, "expire_time", updated.ExpireTime)
}

// recordTokenMetrics unpacks the genai usage-metadata shape into the shared
// recorder. When the response includes cached tokens, from explicit or
// implicit caching, OTel cache metrics are also recorded. Per-turn cache token
// attribution onto the trace happens in Execute's callModel
// (LLMTurn.RecordCacheTokens) — this path only emits the OTel metrics counter.
func (e *executor[Request, Response]) recordTokenMetrics(ctx context.Context, usage *genai.GenerateContentResponseUsageMetadata) {
	if usage == nil {
		return
	}

	inputTokens, outputTokens := inputOutputTokenCounts(usage)
	e.telemetry.RecordTokens(ctx, inputTokens, outputTokens)

	if usage.CachedContentTokenCount > 0 {
		e.telemetry.RecordCacheTokens(ctx, int64(usage.CachedContentTokenCount), 0)
		clog.DebugContext(ctx, "Prompt cache metrics",
			"cache_read_tokens", usage.CachedContentTokenCount)
	}
}

// inputOutputTokenCounts normalises Gemini's usage categories into the input
// and output totals used by traces and metrics. PromptTokenCount includes
// CachedContentTokenCount; agent_trace_costs.sql subtracts cache reads from
// Gemini input, so excluding them here would double-correct.
func inputOutputTokenCounts(usage *genai.GenerateContentResponseUsageMetadata) (int64, int64) {
	inputTokens := int64(usage.PromptTokenCount) + int64(usage.ToolUsePromptTokenCount)
	outputTokens := int64(usage.CandidatesTokenCount) + int64(usage.ThoughtsTokenCount)

	return inputTokens, outputTokens
}
