/*
Copyright 2025 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package googleexecutor

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/effort"
	"chainguard.dev/driftlessaf/agents/executor/internal/execshared"
	"chainguard.dev/driftlessaf/agents/executor/retry"
	"chainguard.dev/driftlessaf/agents/model"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"chainguard.dev/driftlessaf/agents/toolcall/googletool"
	"google.golang.org/genai"
)

// Option is a functional option for configuring an executor
type Option[Request promptbuilder.Bindable, Response any] func(*executor[Request, Response]) error

// WithAttribution sets explicit route attribution for metrics, turn spans,
// and serialized trace turns. It is provider-extensible: callers supply the
// canonical and legacy provider names directly, without registering them in
// this executor. All fields are required. The executor ignores the supplied
// Serving.ServiceTier and Serving.InferenceMode: each turn records the tier
// the response reports, or none when the response reports no known tier.
func WithAttribution[Request promptbuilder.Bindable, Response any](attribution agenttrace.Attribution) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if err := attribution.Validate(); err != nil {
			return fmt.Errorf("invalid attribution: %w", err)
		}
		e.attribution = attribution
		return nil
	}
}

// WithModel sets the model to use for generation
func WithModel[Request promptbuilder.Bindable, Response any](model string) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if !strings.HasPrefix(model, "gemini-") {
			return fmt.Errorf("model %q does not appear to be a Gemini model (expected gemini-* format)", model)
		}
		e.model = model
		e.capabilityModel = model
		return nil
	}
}

// WithRoutedModel atomically sets the exact provider model ID used on the wire
// and the logical model ID used for capability decisions. Unlike WithModel,
// the provider model ID is opaque: an explicit route has already validated
// its protocol and exact provider mapping.
func WithRoutedModel[Request promptbuilder.Bindable, Response any](providerModelID, logicalModelID string) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if strings.TrimSpace(providerModelID) == "" {
			return errors.New("provider model ID cannot be empty")
		}
		if strings.TrimSpace(providerModelID) != providerModelID {
			return fmt.Errorf("provider model ID %q cannot have leading or trailing whitespace", providerModelID)
		}
		if model.Resolve(logicalModelID).Backend != model.BackendGemini {
			return fmt.Errorf("logical model %q does not identify a Gemini capability family", logicalModelID)
		}
		e.model = providerModelID
		e.capabilityModel = logicalModelID
		return nil
	}
}

// WithTemperature sets the temperature for generation
// Gemini models support temperature values from 0.0 to 2.0
// This is a wider range than Claude (0.0-1.0) allowing for more creative outputs
// Lower values (e.g., 0.1) produce more deterministic outputs
// Higher values (e.g., 1.5-2.0) produce very creative/random outputs
//
// Without this option, the executor sends a temperature of 0.1 to Gemini 2.x
// models and omits it for Gemini 3 models, which are tuned for the provider
// default. Low values can cause Gemini 3 models to loop.
//
// Requests to a model whose model.Info.SamplingParams is false, such as
// Gemini 4, never carry a temperature, even with this option set. Those
// models ignore the value.
func WithTemperature[Request promptbuilder.Bindable, Response any](temperature float32) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if temperature < 0.0 || temperature > 2.0 {
			return fmt.Errorf("temperature must be between 0.0 and 2.0, got %f", temperature)
		}
		e.temperature = temperature
		e.temperatureSet = true
		e.omitTemperature = false
		return nil
	}
}

// WithoutTemperature omits the sampling temperature from provider requests.
// Explicit routes use this when their effective capabilities narrow sampling
// parameters out, even if the logical model family normally supports them.
// Without either option, direct and legacy construction send the executor
// default described on WithTemperature.
func WithoutTemperature[Request promptbuilder.Bindable, Response any]() Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		e.omitTemperature = true
		return nil
	}
}

// defaultMaxOutputTokensLimit caps WithMaxOutputTokens for models whose
// registry entry declares no output limit; Gemini 3.1 Pro accepts 65,536.
const defaultMaxOutputTokensLimit int64 = 65536

// WithMaxOutputTokens sets the maximum output tokens for generation. New
// checks it against the configured model once every option is applied: up to
// 1,048,576 for long-decode models (Gemini 4), 65,536 otherwise.
func WithMaxOutputTokens[Request promptbuilder.Bindable, Response any](tokens int32) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if tokens <= 0 {
			return fmt.Errorf("max output tokens must be positive, got %d", tokens)
		}
		e.maxOutputTokens = tokens
		return nil
	}
}

// WithMaxTurns sets the maximum number of conversation turns (LLM round-trips)
// before the executor aborts. This prevents runaway loops where the model
// keeps calling tools without converging on a result.
// Default is DefaultMaxTurns.
func WithMaxTurns[Request promptbuilder.Bindable, Response any](turns int) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if turns <= 0 {
			return fmt.Errorf("max turns must be positive, got %d", turns)
		}
		e.maxTurns = turns
		return nil
	}
}

// WithToolCallConcurrency bounds how many of a single turn's function calls run
// concurrently when the model emits more than one in a turn (parallel function
// calling). Defaults to DefaultToolCallConcurrency.
//
// Response parts are always consumed in the order the model emitted the calls,
// and the first terminal result (in order) ends the run.
//
// A value of 1 runs the turn's function calls strictly in order, one at a time.
// Set it to 1 for agents whose tool handlers mutate shared state (a worktree, a
// cache) without their own synchronization; concurrent dispatch is otherwise
// safe because handlers share only the trace, which is concurrency-safe.
func WithToolCallConcurrency[Request promptbuilder.Bindable, Response any](n int) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if n < 1 {
			return fmt.Errorf("tool call concurrency must be at least 1, got %d", n)
		}
		e.toolCallConcurrency = n
		return nil
	}
}

// WithToolArgsWithheld withholds from the "Executing tool call" log line every
// tool-call argument that no toolcall.ArgLogPolicy allows, including the
// arguments of the submit and suspend tools.
//
// Without it, a run in which no tool declares a policy logs every argument.
// A single-shot call serves only its submit tool, so it declares none, and its
// submitted result can carry the caller's input text. Set this option on such
// an executor to keep that text out of the "Executing tool call" line. The
// option covers that line only: other log lines and trace payloads can still
// carry model text. The line still names the tool and counts the withheld
// arguments, and a tool name the run never registered is logged as
// "[unknown]". A run whose tools declare policies behaves the same with or
// without it.
func WithToolArgsWithheld[Request promptbuilder.Bindable, Response any]() Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		e.toolArgsWithheld = true
		return nil
	}
}

// WithToolReasoning sets whether tools carry the reasoning parameter that
// googletool.FromTool injects and the submit tool's reasoning parameter.
// Without this option the model decides: the parameters are left out for
// models whose provider facts set model.Info.OmitToolReasoning, which think
// before every call, so the parameter repeats that thinking as output tokens.
// Only tools built by FromTool and submit tools from submitresult lose the
// parameter; a hand-built tool is sent as defined.
func WithToolReasoning[Request promptbuilder.Bindable, Response any](include bool) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		e.toolReasoning = &include
		return nil
	}
}

// WithThinkingSummaries sets whether requests ask for thinking summaries,
// which land in trace.Reasoning when agenttrace.WithPayloadsEnabled is set on
// the context. Without this option they are asked for unless the model's
// provider facts set model.Info.OmitThinkingSummaries. It takes effect only
// when WithEffort or WithThinking configures thinking.
func WithThinkingSummaries[Request promptbuilder.Bindable, Response any](enable bool) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		e.thinkingSummaries = &enable
		return nil
	}
}

// WithSystemInstructions sets the system instructions, replacing any that an
// earlier WithSystemInstructions or WithAppendedSystemInstructions set. New
// resolves them once, against the executor's logical model, and the result is
// the system instruction for the whole conversation, resume included: a
// *promptbuilder.ByModel sends the variant its overlays give that model, and
// a *promptbuilder.Prompt sends its own bytes on every model. With context
// caching on, the resolved text is what the executor's cache holds.
func WithSystemInstructions[Request promptbuilder.Bindable, Response any](instructions promptbuilder.Resolver) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		// A nil *Prompt passed here is a non-nil Resolver.
		if p, ok := instructions.(*promptbuilder.Prompt); instructions == nil || ok && p == nil {
			return errors.New("system instructions prompt cannot be nil")
		}
		e.systemResolver = instructions
		e.appendedSystemInstructions = nil
		return nil
	}
}

// WithAppendedSystemInstructions adds prompt after the system instructions,
// separated by a blank line, so both reach the model as one system
// instruction; with none set it behaves like WithSystemInstructions. New joins
// it onto the system instructions after resolving them, so it follows
// whichever variant the logical model resolves. Options apply in order: the
// prompt lands after every system instruction set before it, and a later
// WithSystemInstructions replaces it. A wrapper that owns the closing contract
// of the system instruction (such as the judge's JSON output format) applies
// it with this option last, where a caller's WithSystemInstructions can add to
// it but not replace it. Neither prompt is modified.
func WithAppendedSystemInstructions[Request promptbuilder.Bindable, Response any](prompt *promptbuilder.Prompt) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if prompt == nil {
			return errors.New("appended system instructions prompt cannot be nil")
		}
		e.appendedSystemInstructions = append(e.appendedSystemInstructions, prompt)
		return nil
	}
}

// WithUserPromptSuffix appends an operator-authored prompt to the end
// of the built user prompt, separated by a blank line. It is the Gemini
// counterpart of the Claude executor's user-prompt-suffix option: agents that
// share one large payload but vary a small trailing instruction (for example
// multi-pass reviewers examining one changeset through different lenses) keep
// the payload in the main prompt and the varying instruction in the suffix.
// Gemini takes no cache breakpoints, so the suffix is concatenated onto the
// prompt. The provider's implicit cache matches on a shared request prefix,
// so executions that vary only the suffix can hit the cache for the payload
// ahead of it. A request that
// implements promptbuilder.SuffixBindable binds its per-execution values into
// the suffix; for any other request it must be fully bound by the caller.
func WithUserPromptSuffix[Request promptbuilder.Bindable, Response any](suffix *promptbuilder.Prompt) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if suffix == nil {
			return errors.New("user prompt suffix cannot be nil")
		}
		e.userPromptSuffix = suffix
		return nil
	}
}

// WithResponseMIMEType sets the response MIME type (e.g., "application/json")
func WithResponseMIMEType[Request promptbuilder.Bindable, Response any](mimeType string) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if mimeType != "" && mimeType != "application/json" && mimeType != "text/plain" {
			return fmt.Errorf("unsupported MIME type %q, must be 'application/json' or 'text/plain'", mimeType)
		}
		e.responseMIMEType = mimeType
		return nil
	}
}

// WithResponseSchema sets the response schema for structured output
func WithResponseSchema[Request promptbuilder.Bindable, Response any](schema *genai.Schema) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		e.responseSchema = schema
		return nil
	}
}

// WithThinking enables thinking mode with the specified token budget
// The budget parameter sets the maximum tokens the model can use for reasoning
// Special value -1 enables dynamic thinking where the model adjusts based on complexity
// See https://ai.google.dev/gemini-api/docs/thinking
// Must be less than max_output_tokens to leave room for actual output.
// Gemini 4 rejects a thinking budget, so New refuses it there; use WithEffort.
func WithThinking[Request promptbuilder.Bindable, Response any](budgetTokens int32) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		// Gemini models allow -1 for dynamic thinking
		// See https://ai.google.dev/gemini-api/docs/thinking#set-budget
		if budgetTokens == -1 {
			e.thinkingBudget = &budgetTokens
			return nil
		}
		if budgetTokens <= 0 {
			return fmt.Errorf("thinking budget must be positive (or -1 for dynamic), got %d", budgetTokens)
		}

		// Must be less than maxOutputTokens because the API counts
		// thoughts_token_count + output_token_count together against the limit
		if budgetTokens >= e.maxOutputTokens {
			return fmt.Errorf("thinking budget (%d) must be less than max_output_tokens (%d)", budgetTokens, e.maxOutputTokens)
		}
		e.thinkingBudget = &budgetTokens
		return nil
	}
}

// WithEffort sets the provider-neutral reasoning-effort level. The executor
// maps it onto whichever thinking control the configured model understands:
// Gemini 3.x and later take a discrete thinking level, while earlier models
// (the Gemini 2.5 family and before) take a token budget — see
// thinkingConfigForEffort for both mappings. Incompatible with WithThinking:
// configure exactly one depth control.
func WithEffort[Request promptbuilder.Bindable, Response any](level effort.Level) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if err := level.Validate(); err != nil {
			return err
		}
		e.effortLevel = level
		return nil
	}
}

// thinkingConfigForEffort maps the provider-neutral effort level onto the
// generation of Gemini thinking control the model understands.
func thinkingConfigForEffort(model string, level effort.Level, includeThoughts bool) *genai.ThinkingConfig {
	if usesThinkingLevel(model) {
		return &genai.ThinkingConfig{
			IncludeThoughts: includeThoughts,
			ThinkingLevel:   thinkingLevelForEffort(model, level),
		}
	}
	return &genai.ThinkingConfig{
		IncludeThoughts: includeThoughts,
		ThinkingBudget:  new(thinkingBudgetForEffort(level)),
	}
}

// usesThinkingLevel reports whether the model takes the discrete thinkingLevel
// control, which replaced thinkingBudget with Gemini 3. The generation is
// derived from the model capability registry; models whose thinking-knob
// generation cannot be determined fall back to the budget control.
func usesThinkingLevel(modelName string) bool {
	return model.Resolve(modelName).ThinkingControl == model.ThinkingControlLevel
}

// thinkingLevelXHigh is the thinking level above HIGH, which the genai SDK
// declares no constant for.
const thinkingLevelXHigh genai.ThinkingLevel = "XHIGH"

// thinkingLevelForEffort maps the shared scale onto Gemini thinking levels.
// XHigh and Max take the model's top level: XHIGH where the registry sets
// model.Info.XHighThinkingLevel, HIGH on every other model.
func thinkingLevelForEffort(modelName string, level effort.Level) genai.ThinkingLevel {
	switch level {
	case effort.Low:
		return genai.ThinkingLevelLow
	case effort.Medium:
		return genai.ThinkingLevelMedium
	case effort.High:
		return genai.ThinkingLevelHigh
	default: // XHigh, Max
		if model.Resolve(modelName).XHighThinkingLevel {
			return thinkingLevelXHigh
		}
		return genai.ThinkingLevelHigh
	}
}

// thinkingBudgetForEffort maps the shared scale onto token-budget tiers for
// the pre-thinking-level models (the Gemini 2.5 family). High maps to -1,
// dynamic thinking: the model picks a budget per task, which is both the
// model default and the closest analog to Anthropic's default high effort.
// XHigh and Max pin the budget to 24576, the maximum shared across the 2.5
// family (Pro allows more, but a higher value would be rejected on Flash).
func thinkingBudgetForEffort(level effort.Level) int32 {
	switch level {
	case effort.Low:
		return 1024
	case effort.Medium:
		return 8192
	case effort.High:
		return -1
	default: // XHigh, Max
		return 24576
	}
}

// ThinkingBudgetForEffort returns the fixed thinking budget, in tokens, that
// WithEffort(level) sends to modelName. Gemini counts thinking and output
// tokens together against max_output_tokens, so a caller that sets its own
// output cap can add this budget to keep room for the answer. It returns 0
// when the model takes a thinking level instead of a budget, when the level
// is empty, and for High, which selects dynamic thinking.
func ThinkingBudgetForEffort(modelName string, level effort.Level) int32 {
	if level == "" || usesThinkingLevel(modelName) {
		return 0
	}
	return max(thinkingBudgetForEffort(level), 0)
}

// SubmitResultProvider constructs tool metadata for submit_result.
type SubmitResultProvider[Response any] func() (googletool.SubmitMetadata[Response], error)

// WithSubmitResultProvider registers the submit_result tool using the supplied provider.
// This is opt-in - agents must explicitly call this to enable submit_result.
func WithSubmitResultProvider[Request promptbuilder.Bindable, Response any](provider SubmitResultProvider[Response]) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if provider == nil {
			return errors.New("submit_result provider cannot be nil")
		}
		tool, err := provider()
		if err != nil {
			return err
		}
		e.submitTool = tool
		return nil
	}
}

// WithResultValidator registers a validator that gates the terminal submit
// tool. When the model calls the submit tool with a payload that parses, every
// registered validator runs concurrently against the parsed response; any
// findings reject the submission back to the model as the tool's result — the
// loop continues until a submission passes — and a validator error aborts the
// run. Repeatable: each call appends a validator, and their findings are
// concatenated in registration order. Only meaningful when a submit tool is
// configured via WithSubmitResultProvider; without one there is nothing to
// gate.
func WithResultValidator[Request promptbuilder.Bindable, Response any](v callbacks.ResultValidator[Response]) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if v == nil {
			return errors.New("result validator cannot be nil")
		}
		e.resultValidators = append(e.resultValidators, v)
		return nil
	}
}

// WithRetryConfig sets the retry configuration for handling transient Vertex AI errors.
// This is particularly useful for handling 429 RESOURCE_EXHAUSTED errors that occur
// when quota limits are hit. If not set, a default configuration is used.
//
// A long decode (Gemini 4 with max output tokens above one request's cap) is
// one retried call that spans several provider requests. A retryable error on
// a later request restarts the whole generation, and the requests that had
// already succeeded are billed again, so size the retry budget for that cost.
// A client built with genai.HTTPOptions.RetryOptions retries a failed request
// in place, with the same continuation token, without restarting.
func WithRetryConfig[Request promptbuilder.Bindable, Response any](cfg retry.RetryConfig) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if err := cfg.Validate(); err != nil {
			return err
		}
		e.retryConfig = cfg
		return nil
	}
}

// WithRetryRequestTimeouts makes context.DeadlineExceeded from a client-level
// request timeout retryable while the caller's overall context remains active.
// The client must configure the per-request timeout separately. Without this
// option, context deadlines retain their historical fail-fast behavior.
func WithRetryRequestTimeouts[Request promptbuilder.Bindable, Response any]() Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		e.retryRequestTimeouts = true
		return nil
	}
}

// WithCapacityFallback gives a request one more attempt through client when
// Vertex AI rejects it for capacity (HTTP 429, RESOURCE_EXHAUSTED) and the
// retry policy is exhausted, before the error is returned for requeue. The
// intended client requests a different capacity tier from the primary, such
// as Standard PayGo behind a Flex PayGo primary.
//
// The attempt sends the same history and input under the caller's context,
// so the run's deadline still bounds it, and tool calls that already ran are
// not run again. Only a model known to answer in one request (Gemini 1
// through 3) falls back, and for it the option turns off the SDK's automatic
// continuation, which it does not need. Any other model, such as a long-decode
// Gemini 4 model whose answers continue across requests, keeps continuation
// and never falls back: the SDK drops the segments a failed continuation
// already billed, and the fallback would generate them again.
// The rejection is recorded in the turn's errors, naming the fallback.
// Later turns go back to the primary client. Any other error follows the
// usual retry and requeue policy. A fallback attempt that fails is recorded
// on the turn, and the capacity rejection then takes its usual requeue.
// Without this option a capacity rejection is retried and requeued as usual.
func WithCapacityFallback[Request promptbuilder.Bindable, Response any](client *genai.Client) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if client == nil {
			return errors.New("capacity fallback client cannot be nil")
		}
		e.capacityFallback = client
		return nil
	}
}

// WithoutCacheControl disables Vertex AI context caching.
//
// Context caching is enabled by default because it significantly reduces input
// token costs for multi-turn agentic workflows. The API caches the system
// instructions and tool definitions in a CachedContent resource, serving cached
// tokens at reduced cost. The cache has a configurable TTL (default 30 minutes).
//
// You would only disable this if you have a single-turn agent with a very short
// tool/system prompt that doesn't benefit from caching, or for debugging.
// Models that reject explicit caches (Gemini 4) skip it without this option.
// After the provider rejects a create with a 4xx (other than a timeout or a
// rate limit), the executor sends requests inline for one cache TTL before it
// tries to create a cache again.
// See: https://cloud.google.com/vertex-ai/generative-ai/docs/context-cache/context-cache-overview
func WithoutCacheControl[Request promptbuilder.Bindable, Response any]() Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		e.cacheControl = false
		return nil
	}
}

// WithCacheTTL sets the TTL for Vertex AI cached content resources.
// Default is 30 minutes. Minimum is 1 minute; TTLs must use whole seconds.
// Executions reset the TTL when they send a request with less than half of it
// left. A new execution may replace a cache with less than a quarter of the
// TTL (at most a minute) left rather than reuse it, so a TTL comfortably
// longer than twice the longest gap between one execution's requests keeps
// the cache valid however long the run lasts.
func WithCacheTTL[Request promptbuilder.Bindable, Response any](ttl time.Duration) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if ttl < time.Minute {
			return fmt.Errorf("cache TTL must be at least 1 minute, got %v", ttl)
		}
		if ttl%time.Second != 0 {
			return fmt.Errorf("cache TTL must be a whole number of seconds, got %v", ttl)
		}
		e.cacheTTL = ttl
		return nil
	}
}

// WithResourceLabels sets labels that are sent with each Vertex AI API request.
// Automatically includes default labels from environment variables:
//   - service_name: from K_SERVICE, falling back to CLOUD_RUN_JOB (defaults to "unknown")
//   - product: from CHAINGUARD_PRODUCT (defaults to "unknown")
//   - team: from CHAINGUARD_TEAM (defaults to "unknown")
//
// Custom labels passed to this function will override defaults if they use the same keys.
func WithResourceLabels[Request promptbuilder.Bindable, Response any](labels map[string]string) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		e.resourceLabels = execshared.DefaultResourceLabels(labels)
		return nil
	}
}
