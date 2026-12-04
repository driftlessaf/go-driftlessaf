/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package chatcompletionexecutor

import (
	"errors"
	"fmt"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/effort"
	"chainguard.dev/driftlessaf/agents/executor/internal/execshared"
	"chainguard.dev/driftlessaf/agents/executor/retry"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"chainguard.dev/driftlessaf/agents/toolcall/openaistool"
	"github.com/openai/openai-go/v3/shared"
)

// Option is a functional option for configuring the executor.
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

// WithModel sets the model name.
func WithModel[Request promptbuilder.Bindable, Response any](model string) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if model == "" {
			return errors.New("model name cannot be empty")
		}
		e.modelName = model
		return nil
	}
}

// WithTemperature sets the sampling temperature (0.0–2.0).
func WithTemperature[Request promptbuilder.Bindable, Response any](temp float64) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if temp < 0.0 || temp > 2.0 {
			return fmt.Errorf("temperature must be between 0.0 and 2.0, got %f", temp)
		}
		e.temperature = temp
		e.omitTemperature = false
		return nil
	}
}

// WithoutTemperature omits sampling temperature from provider requests.
// Explicit routes use this when their effective capabilities narrow sampling
// parameters out, even if the logical model family normally supports them.
// The executor also omits temperature by default; WithTemperature opts in.
func WithoutTemperature[Request promptbuilder.Bindable, Response any]() Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		e.omitTemperature = true
		return nil
	}
}

// WithEffort sets the provider-neutral reasoning-effort level, sent as the
// reasoning_effort request parameter. OpenAI's scale is a subset of the shared
// one — low, medium, and high — so effort.XHigh and effort.Max clamp to
// "high". The parameter is only valid for reasoning models; sending it to a
// non-reasoning model is rejected by the API, so leave it unset for those.
func WithEffort[Request promptbuilder.Bindable, Response any](level effort.Level) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if err := level.Validate(); err != nil {
			return err
		}
		e.reasoningEffort = reasoningEffortForLevel(level)
		return nil
	}
}

// reasoningEffortForLevel maps the shared scale onto OpenAI's reasoning_effort
// values, clamping the levels OpenAI does not have down to "high".
func reasoningEffortForLevel(level effort.Level) shared.ReasoningEffort {
	switch level {
	case effort.Low:
		return shared.ReasoningEffortLow
	case effort.Medium:
		return shared.ReasoningEffortMedium
	default: // High, XHigh, Max
		return shared.ReasoningEffortHigh
	}
}

// WithMaxTokens sets the maximum completion tokens.
func WithMaxTokens[Request promptbuilder.Bindable, Response any](tokens int64) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if tokens <= 0 {
			return fmt.Errorf("max tokens must be positive, got %d", tokens)
		}
		e.maxTokens = tokens
		return nil
	}
}

// Provider identifies the backend serving an OpenAI-compatible request.
// Provider attribution is explicit because model slugs are not sufficient to
// distinguish Vertex-hosted models from external OpenAI-compatible services.
type Provider string

const (
	// ProviderOpenAICompatible preserves the executor's existing generic
	// OpenAI-compatible telemetry attribution.
	ProviderOpenAICompatible Provider = "openai-compatible"
	// ProviderBaseten identifies Baseten Model APIs.
	ProviderBaseten Provider = "baseten"
)

func (p Provider) metricName() string {
	if p == ProviderBaseten {
		return "baseten"
	}
	return "openai-compat"
}

func (p Provider) traceSystem() string {
	if p == ProviderBaseten {
		return agenttrace.SystemBaseten
	}
	return agenttrace.SystemOpenAI
}

// WithProvider declares which backend serves the executor's requests so
// metrics and trace turns remain attributable. The default is
// ProviderOpenAICompatible, preserving existing behavior.
func WithProvider[Request promptbuilder.Bindable, Response any](provider Provider) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		switch provider {
		case ProviderOpenAICompatible, ProviderBaseten:
			e.provider = provider
			e.attribution.ProviderName = provider.metricName()
			e.attribution.System = provider.traceSystem()
			return nil
		default:
			return fmt.Errorf("unknown provider %q", provider)
		}
	}
}

// TokenLimitParameter selects the request field used to cap output tokens.
// OpenAI recommends max_completion_tokens, while some compatible providers,
// including Baseten Model APIs, require max_tokens.
type TokenLimitParameter string

const (
	// TokenLimitMaxCompletionTokens sends the OpenAI max_completion_tokens field.
	TokenLimitMaxCompletionTokens TokenLimitParameter = "max_completion_tokens"
	// TokenLimitMaxTokens sends the legacy-compatible max_tokens field.
	TokenLimitMaxTokens TokenLimitParameter = "max_tokens"
)

// WithTokenLimitParameter selects the token-limit request field. The default
// is TokenLimitMaxCompletionTokens, preserving existing behavior.
func WithTokenLimitParameter[Request promptbuilder.Bindable, Response any](parameter TokenLimitParameter) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		switch parameter {
		case TokenLimitMaxCompletionTokens, TokenLimitMaxTokens:
			e.tokenLimitParam = parameter
			return nil
		default:
			return fmt.Errorf("unknown token limit parameter %q", parameter)
		}
	}
}

// WithMaxTurns sets the maximum number of conversation turns before aborting.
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
// calls). Defaults to DefaultToolCallConcurrency.
//
// Tool result messages are always appended in the order the model emitted the
// calls. A value of 1 forces strictly sequential dispatch. Set it to 1 for
// agents whose tool handlers mutate shared state (a worktree, a cache) without
// their own synchronization; concurrent dispatch is otherwise safe because
// handlers share only the trace, which is concurrency-safe.
//
// Note: some OpenAI-compatible models disable parallel tool calls when strict
// structured output is in force, in which case the model emits one tool call
// per turn and this option has no effect.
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
// submit tool's arguments.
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

// WithSystemInstructions sets the system prompt. New resolves it once,
// against the logical model WithAttribution sets, and the result is the
// system prompt for the whole conversation: a *promptbuilder.ByModel sends the
// variant its overlays give that model, and a *promptbuilder.Prompt sends its
// own bytes on every model. Without WithAttribution the logical model is
// empty, so a *promptbuilder.ByModel sends every slot's default.
func WithSystemInstructions[Request promptbuilder.Bindable, Response any](instructions promptbuilder.Resolver) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		// A nil *Prompt passed here is a non-nil Resolver.
		if p, ok := instructions.(*promptbuilder.Prompt); instructions == nil || ok && p == nil {
			return errors.New("system instructions prompt cannot be nil")
		}
		e.systemResolver = instructions
		return nil
	}
}

// WithUserPromptSuffix appends an operator-authored prompt to the end
// of the built user prompt, separated by a blank line. It is the
// OpenAI-compatible counterpart of the Claude executor's user-prompt-suffix
// option: agents that share one large payload but vary a small trailing
// instruction (for example multi-pass reviewers examining one changeset
// through different lenses) keep the payload in the main prompt and the
// varying instruction in the suffix. The OpenAI-compatible API has no
// per-block prompt-cache semantics, so the suffix is simply concatenated and
// there is no cache-shaping side effect. A request that implements
// promptbuilder.SuffixBindable binds its per-execution values into the
// suffix; for any other request it must be fully bound by the caller.
func WithUserPromptSuffix[Request promptbuilder.Bindable, Response any](suffix *promptbuilder.Prompt) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if suffix == nil {
			return errors.New("user prompt suffix cannot be nil")
		}
		e.userPromptSuffix = suffix
		return nil
	}
}

// SubmitResultProvider constructs tool metadata for submit_result.
type SubmitResultProvider[Response any] func() (openaistool.SubmitMetadata[Response], error)

// WithSubmitResultProvider registers the submit_result tool.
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

// WithRetryConfig sets the retry configuration for transient API errors.
func WithRetryConfig[Request promptbuilder.Bindable, Response any](cfg retry.RetryConfig) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if err := cfg.Validate(); err != nil {
			return err
		}
		e.retryConfig = cfg
		return nil
	}
}

// WithResourceLabels sets labels for observability attribution.
// Automatically includes default labels from environment variables:
//   - service_name: from K_SERVICE, falling back to CLOUD_RUN_JOB (defaults to "unknown")
//   - product: from CHAINGUARD_PRODUCT (defaults to "unknown")
//   - team: from CHAINGUARD_TEAM (defaults to "unknown")
func WithResourceLabels[Request promptbuilder.Bindable, Response any](labels map[string]string) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		e.resourceLabels = execshared.DefaultResourceLabels(labels)
		return nil
	}
}
