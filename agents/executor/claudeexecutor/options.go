/*
Copyright 2025 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package claudeexecutor

import (
	"cmp"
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
	"chainguard.dev/driftlessaf/agents/toolcall/claudetool"
	"github.com/anthropics/anthropic-sdk-go"
)

// Option is a functional option for configuring the executor
type Option[Request promptbuilder.Bindable, Response any] func(*executor[Request, Response]) error

// WithAttribution sets explicit route attribution for metrics, turn spans,
// and serialized trace turns. It is provider-extensible: callers supply the
// canonical and legacy provider names directly, without registering them in
// this executor. All fields are required.
func WithAttribution[Request promptbuilder.Bindable, Response any](attribution agenttrace.Attribution) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if err := attribution.Validate(); err != nil {
			return fmt.Errorf("invalid attribution: %w", err)
		}
		e.attribution = attribution
		return nil
	}
}

// WithMaxTokens sets the maximum tokens for responses
func WithMaxTokens[Request promptbuilder.Bindable, Response any](tokens int64) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if tokens <= 0 {
			return fmt.Errorf("max tokens must be positive, got %d", tokens)
		}
		// 128000 is the max output-token ceiling for current Claude models (Sonnet 5,
		// Opus 4.6/4.7/4.8, Fable 5) on both the Vertex and Anthropic-direct backends. The
		// executor streams every response (Messages.NewStreaming), so values well above the
		// old 32000 cap do not risk the SDK's non-streaming HTTP timeout.
		if tokens > 128000 {
			return fmt.Errorf("max tokens %d exceeds maximum of 128000", tokens)
		}
		e.maxTokens = tokens
		return nil
	}
}

// WithTemperature sets the temperature for responses
// Claude models support temperature values from 0.0 to 1.0
// Lower values (e.g., 0.1) produce more deterministic outputs
// Higher values (e.g., 0.9) produce more creative/random outputs
func WithTemperature[Request promptbuilder.Bindable, Response any](temp float64) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if temp < 0.0 || temp > 1.0 {
			return fmt.Errorf("temperature must be between 0.0 and 1.0, got %f", temp)
		}
		e.temperature = temp
		e.temperatureSet = true
		e.omitTemperature = false
		return nil
	}
}

// WithToolReasoning sets whether tools carry the reasoning parameter that
// claudetool.FromTool injects and the submit tool's reasoning parameter.
// Without this option the model decides: the parameters are left out for
// models whose provider facts set model.Info.OmitToolReasoning, because
// asking for reasoning in a tool input draws reasoning_extraction refusals
// on them. Only tools built by FromTool and submit tools from submitresult
// lose the parameter; a hand-built tool is sent as defined.
func WithToolReasoning[Request promptbuilder.Bindable, Response any](include bool) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		e.toolReasoning = &include
		return nil
	}
}

// WithThinkingSummaries sets whether requests ask for summarized adaptive
// thinking, which lands in trace.Reasoning when agenttrace.WithPayloadsEnabled
// is set on the context. Without this option it is on for models whose
// provider facts set model.Info.OmitToolReasoning, whose tools carry no
// reasoning parameter to record why the model acted. The default
// follows the provider facts even when WithToolReasoning overrides them, so an
// older model is never sent adaptive thinking it was not verified to take.
// WithThinking configures thinking itself and takes precedence. Turning it on
// for a Claude model that does not accept adaptive thinking
// (model.Info.AdaptiveThinking) is an error in New.
func WithThinkingSummaries[Request promptbuilder.Bindable, Response any](enable bool) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		e.thinkingSummaries = &enable
		return nil
	}
}

// WithoutTemperature omits sampling temperature from provider requests.
// Explicit routes use this when their effective capabilities narrow sampling
// parameters out, even if the logical model family normally supports them.
// Direct and legacy construction continue to send the executor default.
func WithoutTemperature[Request promptbuilder.Bindable, Response any]() Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		e.omitTemperature = true
		e.temperatureSet = false
		return nil
	}
}

// WithEffort sets the reasoning effort (output_config.effort), which controls
// how deeply the model thinks and its overall token spend. The level is
// validated against the provider-neutral scale here and resolved against the
// configured model's supported set at request time: Opus 4.7+/Sonnet 5/
// Fable 5 take the full scale unchanged; models that predate "xhigh"
// (Sonnet 4.6, Opus 4.5/4.6) clamp it down to "high"; models without effort
// support drop the parameter — each with a logged warning, mirroring the
// nearest-supported mappings on the Gemini and OpenAI backends so a model
// swap never turns a tuned effort into a request error. Leaving it unset
// keeps the model default ("high" where supported). Effort is GA on every
// serving backend (Vertex AI and the first-party API) and needs no beta
// header; effort.XHigh is the recommended setting for hard coding/agentic
// work on the models that take it.
func WithEffort[Request promptbuilder.Bindable, Response any](level effort.Level) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if err := level.Validate(); err != nil {
			return err
		}
		e.effort = anthropic.OutputConfigEffort(level)
		return nil
	}
}

// WithRequestTimeout bounds each Messages or CountTokens attempt, including
// response-body reads. Zero inherits the caller's deadline. Retry waits and
// tool execution use the caller's context; a timeout is not retried.
func WithRequestTimeout[Request promptbuilder.Bindable, Response any](timeout time.Duration) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if timeout < 0 {
			return fmt.Errorf("request timeout must not be negative, got %s", timeout)
		}
		e.requestTimeout = timeout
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

// WithToolCallConcurrency bounds how many of a single turn's tool calls run
// concurrently when the model emits more than one in a turn (parallel tool
// use). Defaults to DefaultToolCallConcurrency.
//
// Results are always consumed in the order the model emitted them, so the
// tool_use/tool_result pairing the API requires is preserved, and the first
// terminal result (in order) ends the run.
//
// A value of 1 runs the turn's tool calls strictly in order, one at a time.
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

// WithSystemInstructions sets the system instructions, replacing any that an
// earlier WithSystemInstructions or WithAppendedSystemInstructions set. New
// resolves them once, against the executor's logical model, and the result is
// the system prompt for the whole conversation, resume included: a
// *promptbuilder.ByModel sends the variant its overlays give that model, and
// a *promptbuilder.Prompt sends its own bytes on every model. With
// WithRefusalFallback set, New also resolves them against the fallback's
// logical model, only to compare variants, so it fails when that resolution
// fails.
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
// separated by a blank line, so both reach the model as one system prompt;
// with none set it behaves like WithSystemInstructions. New joins it onto the
// system instructions after resolving them, so it follows whichever variant
// the logical model resolves. Options apply in order: the prompt lands after
// every system instruction set before it, and a later WithSystemInstructions
// replaces it. A wrapper that owns the closing contract of the system prompt
// (such as the judge's JSON output format) applies it with this option last,
// where a caller's WithSystemInstructions can add to it but not replace it.
// Neither prompt is modified.
func WithAppendedSystemInstructions[Request promptbuilder.Bindable, Response any](prompt *promptbuilder.Prompt) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if prompt == nil {
			return errors.New("appended system instructions prompt cannot be nil")
		}
		e.appendedSystemInstructions = append(e.appendedSystemInstructions, prompt)
		return nil
	}
}

// WithModel allows overriding the model name
func WithModel[Request promptbuilder.Bindable, Response any](modelName string) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if model.Resolve(modelName).Backend != model.BackendClaude {
			return fmt.Errorf("model %q does not appear to be a Claude model (expected claude-* or anthropic.claude-* format)", modelName)
		}
		e.modelName = modelName
		e.capabilityModelName = modelName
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
		if model.Resolve(logicalModelID).Backend != model.BackendClaude {
			return fmt.Errorf("logical model %q does not identify a Claude capability family", logicalModelID)
		}
		e.modelName = providerModelID
		e.capabilityModelName = logicalModelID
		return nil
	}
}

// WithInputBudget makes every turn fit the model's serving context window
// before the provider is called. The input budget is the window minus the
// request's max_tokens minus a 1% tolerance for drift between count_tokens and
// the serving count. A turn over the budget has its older tool results
// shortened in place, and a turn that still does not fit fails with an
// *InputTooLargeError that wraps executor.ErrInputTooLarge.
//
// A contextWindow of 0 takes the window from model.Resolve for the
// capability model, and a positive value overrides it. New fails when no
// window is known or the budget leaves no room for input.
func WithInputBudget[Request promptbuilder.Bindable, Response any](contextWindow int64) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if contextWindow < 0 {
			return fmt.Errorf("context window must not be negative, got %d", contextWindow)
		}
		e.inputBudgetEnabled = true
		e.contextWindow = contextWindow
		return nil
	}
}

// WithContextBudget brings each request's prompt toward budget.Tokens by
// shortening tool results the model has already read. It is a cost control:
// a request that cannot be brought under the budget is sent at the size
// shortening reaches, and the option makes no count_tokens call.
//
// Before each provider call the executor estimates the request's prompt from
// the provider's token count for the previous request plus the bytes
// appended since. Over the budget, it shortens results, the way
// WithInputBudget shortens them, until the estimate is at most
// budget.LowWaterTokens. Results of the newest turn and results
// budget.Protect reports are never shortened. See ContextBudget.
//
// A zero budget.Tokens leaves the executor unchanged.
func WithContextBudget[Request promptbuilder.Bindable, Response any](budget ContextBudget) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if budget.KeepRecentTurns < 0 {
			return fmt.Errorf("context budget keep-recent turns must not be negative, got %d", budget.KeepRecentTurns)
		}
		if budget.Tokens < 0 {
			return fmt.Errorf("context budget tokens must not be negative, got %d", budget.Tokens)
		}
		if budget.LowWaterTokens < 0 || budget.LowWaterTokens > budget.Tokens {
			return fmt.Errorf("context budget low-water tokens must be between 0 and the %d-token budget, got %d", budget.Tokens, budget.LowWaterTokens)
		}
		if budget.StubOverTokens < 0 || budget.StubOverTokens > budget.Tokens {
			return fmt.Errorf("context budget stub-over tokens must be between 0 and the %d-token budget, got %d", budget.Tokens, budget.StubOverTokens)
		}
		if budget.Tokens == 0 {
			e.contextBudget = nil
			return nil
		}
		e.contextBudget = &budget
		return nil
	}
}

// WithInputBudgetNoReduction makes a turn over the input budget fail with an
// *InputTooLargeError at once, with no tool result reduced. The budget itself
// comes from WithInputBudget, and New fails when that option is absent.
//
// Reducing a tool result rewrites a block near the front of the messages,
// which invalidates the prompt cache for everything after the static prefix.
// Once a conversation reaches the budget, every later turn overflows by the
// size of its new tool result and reduces one more old result, so each turn
// re-writes the whole conversation prefix at cache-write price. An agent that
// can answer the error by starting a continuation conversation on a small
// prefix pays less by failing fast than by hovering at the budget.
func WithInputBudgetNoReduction[Request promptbuilder.Bindable, Response any]() Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		e.inputBudgetNoReduction = true
		return nil
	}
}

// WithThinking enables extended thinking mode with the specified token budget
// The budget_tokens parameter sets the maximum tokens Claude can use for reasoning
// This must be less than max_tokens and at least 1024 tokens is recommended
func WithThinking[Request promptbuilder.Bindable, Response any](budgetTokens int64) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if budgetTokens < 1024 {
			return fmt.Errorf("thinking budget_tokens must be at least 1024, got %d", budgetTokens)
		}
		if budgetTokens >= e.maxTokens {
			return fmt.Errorf("thinking budget_tokens (%d) must be less than max_tokens (%d)", budgetTokens, e.maxTokens)
		}
		e.thinkingBudgetTokens = &budgetTokens
		return nil
	}
}

// SubmitResultProvider constructs tool metadata for submit_result.
type SubmitResultProvider[Response any] func() (claudetool.SubmitMetadata[Response], error)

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

// WithRetryConfig sets the retry configuration for handling transient Claude API errors.
// This is particularly useful for handling 429 rate limit and 529 overloaded errors.
// If not set, a default configuration is used.
func WithRetryConfig[Request promptbuilder.Bindable, Response any](cfg retry.RetryConfig) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if err := cfg.Validate(); err != nil {
			return err
		}
		e.retryConfig = cfg
		return nil
	}
}

// WithoutCacheControl disables Anthropic prompt caching.
//
// Prompt caching is enabled by default because it significantly reduces input token
// costs for multi-turn agentic workflows. The API caches the request prefix (tool
// definitions + system prompt) and serves it at 10% of the normal input token price
// on subsequent turns. The only cost is a 1.25x write premium on the first turn,
// which is amortized across all subsequent cache reads within the TTL (5 minutes
// by default; see WithCacheTTL).
//
// You would only disable this if you have a single-turn agent that runs less than
// once every 5 minutes, where the 1.25x write cost would never be recouped.
// See: https://platform.claude.com/docs/en/build-with-claude/prompt-caching
func WithoutCacheControl[Request promptbuilder.Bindable, Response any]() Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		e.cacheControl = false
		return nil
	}
}

// WithoutTailCacheControl stops the executor placing the moving cache breakpoint
// on the conversation tail, while keeping the breakpoints on the tool
// definitions and the system prompt.
//
// The tail marker writes the rendered prompt and every prior tool result to the
// cache at the 1.25x write premium so later turns of the same run read them at
// 10%. When the rendered prompt is unique to each request, no other execution
// reads that write, and only a run with further turns recoups it. Disabling it
// leaves the shared static prefix cacheable across executions. Cache reads and
// writes are still recorded in usage. WithCacheFirstUserBlock is independent and
// still places its marker. Applies to resumed executions too. WithoutCacheControl
// already disables every marker, so this option adds nothing when combined with it.
func WithoutTailCacheControl[Request promptbuilder.Bindable, Response any]() Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		e.disableTailCacheControl = true
		return nil
	}
}

// WithCacheTTL sets the lifetime of every cache breakpoint the executor places.
// Anthropic accepts two values: 5 minutes (the default) and 1 hour; any other
// duration is an error.
//
// An entry's lifetime is measured from the start of the request that reads or
// writes it, so the time a turn spends generating counts against it. When one
// turn generates for longer than 5 minutes, the next turn finds the 5-minute
// entry expired and writes the whole conversation prefix again. A 1-hour write
// costs 2x the base input price instead of 1.25x, but only on newly written
// tokens, while one miss re-bills the entire prefix, so agents whose turns
// regularly run past 5 minutes are cheaper on the 1-hour TTL.
//
// Every marker the executor places carries the TTL. Under the 1-hour TTL,
// markers a caller placed on its own tool definitions are raised to 1 hour as
// well, because the API rejects a request whose 1-hour entries follow a
// 5-minute one. Combining the 1-hour TTL with WithoutCacheControl is an error.
// See: https://platform.claude.com/docs/en/build-with-claude/prompt-caching
func WithCacheTTL[Request promptbuilder.Bindable, Response any](ttl time.Duration) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		switch ttl {
		case 5 * time.Minute:
			// The API default; leaving the field unset keeps request bytes
			// identical to an executor configured without this option.
			e.cacheTTL = ""
		case time.Hour:
			e.cacheTTL = anthropic.CacheControlEphemeralTTLTTL1h
		default:
			return fmt.Errorf("cache TTL must be 5m or 1h, got %v", ttl)
		}
		return nil
	}
}

// WithCacheFirstUserBlock places an additional Anthropic cache breakpoint on
// the first user content block (the rendered prompt), in addition to the tool
// definitions and system prompt that are cached by default.
//
// This is useful when the first user message carries a large payload (for
// example, per-request evidence embedded in the prompt) and the agent loop
// spans several turns: with the breakpoint, the API reads that payload from
// cache at 10% of the base input price on turns after the first, instead of
// re-billing it at full price each turn.
//
// The breakpoint is only placed when prompt caching is enabled and a breakpoint
// slot remains within the API's limit, so it can never cause the API to reject
// a request for having too many breakpoints. Off by default.
//
// Caching benefits accrue within a single model's iteration loop. A workflow
// that switches models mid-flight (for example, a cheap first pass that
// escalates to a stronger model) does not share a cached prefix across the
// switch, because the cache is keyed by the exact request prefix including the
// model.
// See: https://platform.claude.com/docs/en/build-with-claude/prompt-caching
func WithCacheFirstUserBlock[Request promptbuilder.Bindable, Response any]() Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		e.cacheFirstUserBlock = true
		return nil
	}
}

// WithUserPromptSuffix renders an operator-authored prompt as a second
// text block of the initial user message, after the rendered request prompt.
//
// This exists for fleets of executions that share one large payload but vary
// a small trailing instruction — for example multi-pass reviewers that each
// examine the same changeset through a different lens. Anthropic prompt
// caching writes and reads cache entries at cache_control block boundaries,
// and a prefix is only shareable when the bytes up to a marked block are
// identical; splitting the initial message keeps the varying suffix out of
// the shared prefix, so the tool definitions, system prompt, and leading
// payload block are served from one cache entry across all such executions
// while the suffix block varies freely after the breakpoint.
//
// Setting this option implies WithCacheFirstUserBlock: the leading block gets
// the cache breakpoint that ends the shareable prefix — without that marker
// the split would buy nothing. A request that implements
// promptbuilder.SuffixBindable binds its per-execution values into the suffix
// (BindSuffix); for any other request the suffix must be fully bound by the
// caller. It is built once per Execute.
// See: https://platform.claude.com/docs/en/build-with-claude/prompt-caching
func WithUserPromptSuffix[Request promptbuilder.Bindable, Response any](suffix *promptbuilder.Prompt) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if suffix == nil {
			return errors.New("user prompt suffix cannot be nil")
		}
		e.userPromptSuffix = suffix
		// The point of the split is a shareable leading block: place the
		// breakpoint that ends the shared prefix on it.
		e.cacheFirstUserBlock = true
		return nil
	}
}

// WithMaxToolCallsBeforeFinalize soft-caps the agentic loop: after n
// investigative tool calls it asks the model, once, to call its submit tool,
// and forces that tool on the next turn unless the model allows only automatic
// choice or thinking is on. It steers toward a verdict where WithMaxTurns would
// fail the run. Zero, or no submit tool, disables it.
func WithMaxToolCallsBeforeFinalize[Request promptbuilder.Bindable, Response any](n int) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if n < 0 {
			return fmt.Errorf("max tool calls before finalize must be non-negative, got %d", n)
		}
		e.maxToolCallsBeforeFinalize = n
		return nil
	}
}

// WithPromptTokensBeforeFinalize asks the model to submit on every tool turn
// whose next request, before its tool results, is at least n tokens. The run's
// first finalize nudge forces the submit tool unless the model or thinking
// forbids it; after any nudge, WithMaxToolCallsBeforeFinalize sends nothing.
// Zero, or no submit tool, disables it. Leave room below the window for results.
func WithPromptTokensBeforeFinalize[Request promptbuilder.Bindable, Response any](n int64) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if n < 0 {
			return fmt.Errorf("prompt tokens before finalize must be non-negative, got %d", n)
		}
		e.promptTokensBeforeFinalize = n
		return nil
	}
}

// WithFinalizeBeforeDeadline asks the model once to call its submit tool on the
// first tool turn that ends with less than d before the context deadline, and
// forces that tool on the next turn unless the model allows only automatic
// choice or thinking is on. The deadline is not moved and the submission still
// passes the result validators. Zero, no submit tool, or a context with no
// deadline disables it.
func WithFinalizeBeforeDeadline[Request promptbuilder.Bindable, Response any](d time.Duration) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if d < 0 {
			return fmt.Errorf("finalize before deadline must be non-negative, got %s", d)
		}
		e.finalizeBeforeDeadline = d
		return nil
	}
}

// WithMinRequestBudget stops the run with an error matching
// agentexecutor.ErrDeadlineBudget instead of starting a turn with less than d
// before the context deadline, so a run that is out of time ends between turns
// with no request cancelled mid-stream. Zero, or a context with no deadline,
// disables it.
func WithMinRequestBudget[Request promptbuilder.Bindable, Response any](d time.Duration) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if d < 0 {
			return fmt.Errorf("min request budget must be non-negative, got %s", d)
		}
		e.minRequestBudget = d
		return nil
	}
}

// WithForceSubmitToolChoice forces the model to call its terminal submit tool
// via tool_choice instead of leaving the choice to the model. This eliminates
// the wasted turn the executor would otherwise spend reactively redirecting a
// model that answered with plain text instead of calling the submit tool.
//
// The force is applied on the first turn when deferUntilToolName is empty or
// names a tool that is NOT registered for the run. When deferUntilToolName
// names a tool that IS registered (for example a deferred-evidence fetch tool),
// the first turn stays at tool_choice auto so the model can gather that
// deferred evidence first; the submit tool is forced only on the turn after
// that gate tool has been called at least once.
//
// The option is a no-op unless a terminal submit tool is configured via
// WithSubmitResultProvider — without one there is no tool to force toward. It
// is opt-in and off by default, so callers that do not set it keep the existing
// reactive behavior unchanged.
//
// Not compatible with WithThinking: the API requires tool_choice auto/none
// while extended thinking is active and returns a 400 for a forced tool_choice,
// so construction fails when both are set. The order in which the two options
// are applied does not matter — the conflict is checked after all options are
// applied.
// Models that only support automatic tool selection also reject this option
// at construction; the normal reactive redirect remains available.
func WithForceSubmitToolChoice[Request promptbuilder.Bindable, Response any](deferUntilToolName string) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		e.forceSubmitToolChoice = true
		e.forceSubmitDeferUntilTool = deferUntilToolName
		return nil
	}
}

// WithRefusalNudge enables bounded in-loop recovery when a turn is refused by
// Anthropic's safety classifier (Message.StopReason == "refusal") instead of
// failing the run on the first refusal. Each refusal, up to maxRetries in a
// row (a turn that completes without a refusal resets the count),
// appends a synthetic user-turn message naming the refusal category and
// instructing the model to continue via tool calls rather than a
// natural-language response (see frameworktext.RefusalNudge), then retries
// the turn.
// If a retried turn also refuses and the bound is exhausted, the run fails
// with a *RefusalError carrying the category and Anthropic's explanation.
//
// Off by default (maxRetries must be >= 1 to enable): a refusal fails the
// run immediately, as it always did, just now as a *RefusalError instead of
// the generic "no content in Claude's response".
//
// This exists because a bare, single-turn completion over content that
// addresses or manipulates an AI reviewer is refused by Anthropic's `cyber`
// classifier far more often than the same content read inside a multi-turn
// agentic tool loop — the loop framing itself is protective. The nudge leans
// into that: it steers the model back toward tool calls without asking it to
// explain or repeat whatever triggered the classifier, which would risk
// tripping it again.
func WithRefusalNudge[Request promptbuilder.Bindable, Response any](maxRetries int) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if maxRetries < 1 {
			return fmt.Errorf("refusal nudge max retries must be at least 1, got %d", maxRetries)
		}
		e.refusalNudgeMaxRetries = maxRetries
		return nil
	}
}

// WithRefusalFallback retries a turn refused by Anthropic's safety classifier
// (Message.StopReason == "refusal") on another model before any nudge
// WithRefusalNudge sends: the refused request goes to fallback unchanged. Once
// a turn has fallen back, the rest of the call (Execute, Resume or Continue)
// stays on the fallback, as Anthropic recommends, rather than sending each
// later turn back to a model that refused the context it extends. The next
// call starts on the configured model again. A refusal on the fallback is
// handled as one without it: nudged under WithRefusalNudge, fatal otherwise.
// So is the refused turn when the fallback's retry of it fails outright (an
// API error, exhausted retries, a dropped stream): the call goes back to the
// configured model, and the nudge gets the turn it would have had.
//
// The conversation's earlier thinking blocks are sent to the fallback
// unchanged; the API drops, unbilled, any block the fallback model cannot
// read, so a cross-model retry needs no stripping.
//
// The refused turn stays in the trace with the refusal among its errors, and
// every turn sent to the fallback is traced and metered under the fallback's
// model, so refusals stay countable and each model's tokens are its own.
//
// The fallback must accept the request built for the configured model: New
// fails when the fallback rejects the sampling parameters, thinking
// configuration or forced tool choice that request can carry, resolves the
// effort to another level, needs tool schemas without the reasoning parameter
// the request's tools carry, or has a smaller context window than the one
// WithInputBudget measures against. It also fails on a zero Messages.
func WithRefusalFallback[Request promptbuilder.Bindable, Response any](fallback RefusalFallback) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		// A constructed service always carries its client's options; the
		// zero value has no endpoint or credentials, and would fail only on
		// the first refusal.
		if len(fallback.Messages.Options) == 0 {
			return errors.New("refusal fallback: Messages is the zero value; pass the service that serves the fallback model")
		}
		if strings.TrimSpace(fallback.ProviderModelID) == "" {
			return errors.New("refusal fallback: provider model ID cannot be empty")
		}
		if strings.TrimSpace(fallback.ProviderModelID) != fallback.ProviderModelID {
			return fmt.Errorf("refusal fallback: provider model ID %q cannot have leading or trailing whitespace", fallback.ProviderModelID)
		}
		fallback.LogicalModelID = cmp.Or(fallback.LogicalModelID, fallback.ProviderModelID)
		if model.Resolve(fallback.LogicalModelID).Backend != model.BackendClaude {
			return fmt.Errorf("refusal fallback: logical model %q does not identify a Claude capability family", fallback.LogicalModelID)
		}
		if fallback.Attribution != (agenttrace.Attribution{}) {
			if err := fallback.Attribution.Validate(); err != nil {
				return fmt.Errorf("refusal fallback: invalid attribution: %w", err)
			}
		}
		e.refusalFallback = &fallback
		return nil
	}
}

// WithTruncatedToolCallRetries bounds how many turns per run cut off at the
// output-token cap while the model was writing a tool call are retried before
// the run fails. The cut-off call is never dispatched to its handler; the
// turn's other calls run as usual, and the cut-off one is answered with an
// error tool_result naming the tool and the limit, so the model can shrink
// the input rather than rewrite the same call at the same length. Once the
// bound is reached the run fails with a *TruncatedToolCallError, which also
// matches *MaxTokensError through its Unwrap.
//
// Defaults to 1. Zero disables the retry: the first cut-off call fails the
// run. The count spans the whole run and never resets, and a suspension
// carries it into the envelope so a resumed run continues it: with the
// default, the second cut-off call anywhere in the run's turn budget fails
// it, whatever happened in between.
func WithTruncatedToolCallRetries[Request promptbuilder.Bindable, Response any](maxRetries int) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if maxRetries < 0 {
			return fmt.Errorf("truncated tool call max retries must not be negative, got %d", maxRetries)
		}
		e.truncatedToolCallRetries = maxRetries
		return nil
	}
}

// Provider identifies the serving backend a Claude request goes to. The same
// Claude model can be served by Google Vertex AI, the Anthropic first-party
// API, or AWS Bedrock Mantle. The provider is stamped on every metric
// (gen_ai.provider.name) and trace turn (system), so stored telemetry
// distinguishes the backends explicitly instead of inferring them from model
// ID shape.
type Provider string

const (
	// ProviderVertex is Claude served by Google Vertex AI.
	ProviderVertex Provider = "vertex"
	// ProviderAnthropic is Claude served by the Anthropic first-party API.
	ProviderAnthropic Provider = "anthropic"
	// ProviderBedrock is Claude served by AWS Bedrock Mantle.
	ProviderBedrock Provider = "bedrock"
)

// metricName is the OTel gen_ai.provider.name value for the backend, aligned
// with the semconv well-known values the sibling executors use
// (googleexecutor: "gcp.vertex_ai", chatcompletionexecutor: "openai-compat").
func (p Provider) metricName() string {
	switch p {
	case ProviderAnthropic:
		return "anthropic"
	case ProviderBedrock:
		return "aws.bedrock"
	default:
		return "gcp.vertex_ai"
	}
}

// traceSystem is the agenttrace system value for the backend.
func (p Provider) traceSystem() string {
	switch p {
	case ProviderAnthropic:
		return agenttrace.SystemAnthropic
	case ProviderBedrock:
		return agenttrace.SystemBedrock
	default:
		return agenttrace.SystemGoogleVertex
	}
}

// WithProvider declares which backend serves this executor's requests, so
// metrics and traces carry the true serving provider. Defaults to
// ProviderVertex, which matches anthropicauth.NewClient's fallback when no
// federation config is present. Callers must pass ProviderAnthropic for a
// federation client or ProviderBedrock for a Bedrock Mantle client.
func WithProvider[Request promptbuilder.Bindable, Response any](p Provider) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		switch p {
		case ProviderVertex, ProviderAnthropic, ProviderBedrock:
			e.provider = p
			e.attribution.ProviderName = p.metricName()
			e.attribution.System = p.traceSystem()
			return nil
		default:
			return fmt.Errorf("unknown provider %q", p)
		}
	}
}

// WithResourceLabels sets labels for GCP billing attribution when using Claude via Vertex AI.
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
