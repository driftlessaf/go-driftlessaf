/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metaagent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/model"
	"chainguard.dev/driftlessaf/agents/modelrouter"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/submitresult"
)

// ErrInvalidRouter identifies a nil or incomplete explicit router.
var ErrInvalidRouter = errors.New("invalid model router")

// AdapterRegistries groups the protocol-fixed adapter registries. A nil
// registry is allowed when an application declares no routes for that
// protocol; selecting one of those routes returns ErrAdapterNotFound.
type AdapterRegistries struct {
	GoogleGenAI           *GoogleGenAIAdapterRegistry
	AnthropicMessages     *AnthropicMessagesAdapterRegistry
	OpenAIChatCompletions *OpenAIChatCompletionsAdapterRegistry
	OpenAIResponses       *OpenAIResponsesAdapterRegistry
	SystemOne             *SystemOneAdapterRegistry
}

// Router combines an immutable route registry with explicitly constructed,
// typed adapter registries. It contains no package-global registration state.
// A Router is safe for concurrent use when its registered adapters are safe
// for concurrent use.
type Router struct {
	routes         *modelrouter.Registry
	adapters       AdapterRegistries
	resourceLabels map[string]string
}

// withResourceLabels gives one target its own labels without changing the
// backend's shared router or another target's bindings.
func (r *Router) withResourceLabels(labels map[string]string) *Router {
	if len(labels) == 0 {
		return r
	}
	copy := *r
	copy.resourceLabels = maps.Clone(labels)
	return &copy
}

func (r *Router) bindingResourceLabels(providerLabels map[string]string) map[string]string {
	if len(r.resourceLabels) == 0 {
		return providerLabels
	}
	labels := maps.Clone(r.resourceLabels)
	maps.Copy(labels, providerLabels)
	return labels
}

// RouteResolution carries one route plan together with the Router that
// resolved it. Its private fields preserve plan provenance while allowing
// protocol consumers such as judge to request one typed adapter binding.
// Its exported API exposes no credentials or provider client. A
// RouteResolution is safe to copy and use concurrently; binding concurrently
// requires the selected adapter to be safe for concurrent use.
type RouteResolution struct {
	router *Router
	plan   modelrouter.Plan
}

// NewRouter constructs an explicit meta-agent router.
func NewRouter(routes *modelrouter.Registry, adapters AdapterRegistries) (*Router, error) {
	if routes == nil {
		return nil, fmt.Errorf("%w: route registry is nil", ErrInvalidRouter)
	}
	return &Router{routes: routes, adapters: adapters}, nil
}

// Resolve resolves selection without loading credentials or invoking an
// adapter. The returned RouteResolution can bind only the exact plan produced
// by this Router.
func (r *Router) Resolve(selection modelrouter.Selection) (RouteResolution, error) {
	if r == nil || r.routes == nil {
		return RouteResolution{}, fmt.Errorf("%w: router is nil", ErrInvalidRouter)
	}
	plan, err := r.routes.Resolve(selection)
	if err != nil {
		return RouteResolution{}, fmt.Errorf("resolving model route: %w", err)
	}
	return RouteResolution{router: r, plan: plan}, nil
}

// Plan returns the immutable, secret-free plan carried by r.
func (r RouteResolution) Plan() modelrouter.Plan {
	return r.plan
}

// BindGoogleGenAI validates requirements and invokes the one Google Gen AI
// adapter selected by r.
func (r RouteResolution) BindGoogleGenAI(ctx context.Context, requirements modelrouter.Requirements) (GoogleGenAIBinding, error) {
	if err := r.validate(modelrouter.ProtocolGoogleGenAI, requirements); err != nil {
		return GoogleGenAIBinding{}, err
	}
	adapter, err := r.router.adapters.GoogleGenAI.lookup(r.plan.Provider())
	if err != nil {
		return GoogleGenAIBinding{}, err
	}
	binding, err := adapter(ctx, r.plan)
	if err != nil {
		return GoogleGenAIBinding{}, r.adapterError(err)
	}
	if !binding.initialized {
		return GoogleGenAIBinding{}, fmt.Errorf("%w: adapter returned a zero Google Gen AI binding", ErrInvalidBinding)
	}
	if err := validateReturnedPlan(r.plan, binding.Plan()); err != nil {
		return GoogleGenAIBinding{}, err
	}
	binding.resourceLabels = r.router.bindingResourceLabels(binding.resourceLabels)
	return binding, nil
}

// BindAnthropicMessages validates requirements and invokes the one Anthropic
// Messages adapter selected by r.
func (r RouteResolution) BindAnthropicMessages(ctx context.Context, requirements modelrouter.Requirements) (AnthropicMessagesBinding, error) {
	if err := r.validate(modelrouter.ProtocolAnthropicMessages, requirements); err != nil {
		return AnthropicMessagesBinding{}, err
	}
	adapter, err := r.router.adapters.AnthropicMessages.lookup(r.plan.Provider())
	if err != nil {
		return AnthropicMessagesBinding{}, err
	}
	binding, err := adapter(ctx, r.plan)
	if err != nil {
		return AnthropicMessagesBinding{}, r.adapterError(err)
	}
	if !binding.initialized {
		return AnthropicMessagesBinding{}, fmt.Errorf("%w: adapter returned a zero Anthropic Messages binding", ErrInvalidBinding)
	}
	if err := validateReturnedPlan(r.plan, binding.Plan()); err != nil {
		return AnthropicMessagesBinding{}, err
	}
	binding.resourceLabels = r.router.bindingResourceLabels(binding.resourceLabels)
	return binding, nil
}

// BindSystemOne validates the route and binds the selected provider's typed
// question service. It does not construct a conversational meta-agent.
func (r RouteResolution) BindSystemOne(ctx context.Context, requirements modelrouter.Requirements) (SystemOneBinding, error) {
	if err := r.validate(modelrouter.ProtocolSystemOne, requirements); err != nil {
		return SystemOneBinding{}, err
	}
	adapter, err := r.router.adapters.SystemOne.lookup(r.plan.Provider())
	if err != nil {
		return SystemOneBinding{}, err
	}
	binding, err := adapter(ctx, r.plan)
	if err != nil {
		return SystemOneBinding{}, r.adapterError(err)
	}
	if !binding.initialized {
		return SystemOneBinding{}, fmt.Errorf("%w: adapter returned a zero System One binding", ErrInvalidBinding)
	}
	if err := validateReturnedPlan(r.plan, binding.Plan()); err != nil {
		return SystemOneBinding{}, err
	}
	binding.resourceLabels = r.router.bindingResourceLabels(binding.resourceLabels)
	return binding, nil
}

func (r RouteResolution) bindOpenAIChatCompletions(ctx context.Context, requirements modelrouter.Requirements) (OpenAIChatCompletionsBinding, error) {
	if err := r.validate(modelrouter.ProtocolOpenAIChatCompletions, requirements); err != nil {
		return OpenAIChatCompletionsBinding{}, err
	}
	adapter, err := r.router.adapters.OpenAIChatCompletions.lookup(r.plan.Provider())
	if err != nil {
		return OpenAIChatCompletionsBinding{}, err
	}
	binding, err := adapter(ctx, r.plan)
	if err != nil {
		return OpenAIChatCompletionsBinding{}, r.adapterError(err)
	}
	if !binding.initialized {
		return OpenAIChatCompletionsBinding{}, fmt.Errorf("%w: adapter returned a zero OpenAI Chat Completions binding", ErrInvalidBinding)
	}
	if err := validateReturnedPlan(r.plan, binding.Plan()); err != nil {
		return OpenAIChatCompletionsBinding{}, err
	}
	binding.resourceLabels = r.router.bindingResourceLabels(binding.resourceLabels)
	return binding, nil
}

func (r RouteResolution) validate(protocol modelrouter.Protocol, requirements modelrouter.Requirements) error {
	if r.router == nil || r.router.routes == nil {
		return fmt.Errorf("%w: route resolution is uninitialized", ErrInvalidRouter)
	}
	if err := r.plan.Validate(); err != nil {
		return fmt.Errorf("%w: route resolution plan: %w", ErrInvalidRouter, err)
	}
	if r.plan.Protocol() != protocol {
		return fmt.Errorf("resolved route protocol is %q, want %q", r.plan.Protocol(), protocol)
	}
	return r.plan.ValidateRequirements(requirements)
}

func (r RouteResolution) adapterError(err error) error {
	return fmt.Errorf("constructing adapter binding for provider %q and protocol %q: %w", r.plan.Provider(), r.plan.Protocol(), err)
}

// NewRouted resolves selection, validates every requested capability, invokes
// exactly one typed adapter, and constructs the matching protocol agent. It
// never falls back to another provider or protocol.
func NewRouted[Req promptbuilder.Bindable, Resp, CB any](
	ctx context.Context,
	router *Router,
	selection modelrouter.Selection,
	config Config[Resp, CB],
) (Agent[Req, Resp, CB], error) {
	if router == nil || router.routes == nil {
		return nil, fmt.Errorf("%w: router is nil", ErrInvalidRouter)
	}
	if err := validateRoutedConfig(config); err != nil {
		return nil, err
	}

	resolution, err := router.Resolve(selection)
	if err != nil {
		return nil, err
	}
	plan := resolution.Plan()
	if plan.Protocol() != modelrouter.ProtocolOpenAIResponses && (config.ResponsesRequestTimeout != 0 || config.ResponsesExecutionTimeout != 0) {
		return nil, errors.New("creating routed meta-agent: Responses timeouts require openai-responses")
	}
	requirements := requirementsForConfig(plan.Protocol(), config)
	// Preserve the legacy NewRouted validation order: route capabilities fail
	// before protocol-specific config and submit-schema validation. The typed
	// binder validates again so direct RouteResolution consumers remain safe.
	if err := plan.ValidateRequirements(requirements); err != nil {
		return nil, err
	}
	if err := validateRoutedConfigForProtocol(plan.Protocol(), plan.LogicalModel(), config); err != nil {
		return nil, err
	}
	// Validate response-schema configuration before an adapter loads
	// credentials or constructs a provider client.
	if err := validateSubmitToolForProtocol(plan.Protocol(), config); err != nil {
		return nil, err
	}

	switch plan.Protocol() {
	case modelrouter.ProtocolGoogleGenAI:
		binding, err := resolution.BindGoogleGenAI(ctx, requirements)
		if err != nil {
			return nil, err
		}
		return newRoutedGoogleAgent[Req, Resp, CB](binding, config)

	case modelrouter.ProtocolAnthropicMessages:
		binding, err := resolution.BindAnthropicMessages(ctx, requirements)
		if err != nil {
			return nil, err
		}
		var fallback *AnthropicMessagesBinding
		if config.RefusalFallbackModel != "" {
			if fallback, err = bindRefusalFallback(ctx, router, plan, requirements, config.RefusalFallbackModel); err != nil {
				return nil, err
			}
		}
		return newRoutedClaudeAgent[Req, Resp, CB](binding, fallback, config)

	case modelrouter.ProtocolOpenAIChatCompletions:
		binding, err := resolution.bindOpenAIChatCompletions(ctx, requirements)
		if err != nil {
			return nil, err
		}
		return newRoutedOpenAIChatCompletionsAgent[Req, Resp, CB](binding, config)
	case modelrouter.ProtocolOpenAIResponses:
		binding, err := resolution.bindOpenAIResponses(ctx, requirements)
		if err != nil {
			return nil, err
		}
		return newRoutedResponsesAgent[Req, Resp, CB](binding, config)

	default:
		// Registry resolution already validates the controlled protocol set. Keep
		// this guard so a corrupted Router never reaches an adapter.
		return nil, fmt.Errorf("%w: unsupported resolved protocol %q", ErrInvalidRouter, plan.Protocol())
	}
}

func requirementsForConfig[Resp, CB any](protocol modelrouter.Protocol, config Config[Resp, CB]) modelrouter.Requirements {
	return modelrouter.Requirements{
		Effort:                 config.Effort,
		ExplicitThinkingBudget: config.ThinkingBudget != 0,
		// UserPromptSuffix requests an explicit cache boundary only on the
		// Anthropic Messages path. Google and OpenAI preserve their documented
		// concatenation behavior without claiming prompt-cache semantics.
		PromptCaching:       config.UserPromptSuffix != nil && protocol == modelrouter.ProtocolAnthropicMessages,
		ToolCalling:         true,
		TerminalSubmission:  true,
		SuspendResume:       config.SuspendToolName != "" || config.SuspendOnSubmit,
		MaximumOutputTokens: config.MaxTokens != 0,
		RefusalRecovery:     config.RefusalNudgeMaxRetries != 0 || config.RefusalFallbackModel != "",
	}
}

// bindRefusalFallback resolves logicalModel on router, on the provider plan
// was selected for, and binds it as the refusal fallback of plan's agent. The
// fallback must serve the Anthropic Messages protocol and every requirement
// the agent's own route serves.
func bindRefusalFallback(ctx context.Context, router *Router, plan modelrouter.Plan, requirements modelrouter.Requirements, logicalModel string) (*AnthropicMessagesBinding, error) {
	if logicalModel == plan.LogicalModel() {
		return nil, fmt.Errorf("creating routed meta-agent: RefusalFallbackModel %q is the selected model", logicalModel)
	}
	resolution, err := router.Resolve(modelrouter.Selection{Provider: plan.Provider(), LogicalModel: logicalModel})
	if err != nil {
		return nil, fmt.Errorf("creating routed meta-agent: refusal fallback: %w", err)
	}
	// The agent sends a temperature when the selected route allows sampling
	// parameters; Requirements carries no sampling field, so the fallback's
	// route is held to it here.
	if plan.Capabilities().SamplingParameters && !resolution.Plan().Capabilities().SamplingParameters {
		return nil, fmt.Errorf("creating routed meta-agent: refusal fallback %q: its route does not take the sampling parameters the selected route sends", logicalModel)
	}
	binding, err := resolution.BindAnthropicMessages(ctx, requirements)
	if err != nil {
		return nil, fmt.Errorf("creating routed meta-agent: refusal fallback %q: %w", logicalModel, err)
	}
	return &binding, nil
}

func validateRoutedConfig[Resp, CB any](config Config[Resp, CB]) error {
	if config.ClaudeRequestTimeout < 0 {
		return fmt.Errorf("creating routed meta-agent: ClaudeRequestTimeout must not be negative, got %s", config.ClaudeRequestTimeout)
	}
	if config.ResponsesRequestTimeout < 0 || config.ResponsesExecutionTimeout < 0 {
		return errors.New("creating routed meta-agent: Responses timeouts cannot be negative")
	}
	if config.UserPrompt == nil {
		return errors.New("creating routed meta-agent: prompt cannot be nil")
	}
	if config.Tools == nil {
		return errors.New("creating routed meta-agent: tools provider cannot be nil")
	}
	if config.MaxTurns < 0 {
		return fmt.Errorf("creating routed meta-agent: max turns must not be negative, got %d", config.MaxTurns)
	}
	if config.ToolCallConcurrency < 0 {
		return fmt.Errorf("creating routed meta-agent: tool call concurrency must not be negative, got %d", config.ToolCallConcurrency)
	}
	if config.MaxTokens < 0 {
		return fmt.Errorf("creating routed meta-agent: max tokens must not be negative, got %d", config.MaxTokens)
	}
	if config.ThinkingBudget < 0 {
		return fmt.Errorf("creating routed meta-agent: thinking budget must not be negative, got %d", config.ThinkingBudget)
	}
	if config.ThinkingBudget != 0 && config.Effort != "" {
		return errors.New("creating routed meta-agent: ThinkingBudget and Effort are mutually exclusive")
	}
	if config.RefusalNudgeMaxRetries < 0 {
		return fmt.Errorf("creating routed meta-agent: refusal nudge max retries must not be negative, got %d", config.RefusalNudgeMaxRetries)
	}
	if config.Retry != nil {
		if err := config.Retry.Validate(); err != nil {
			return fmt.Errorf("creating routed meta-agent: retry: %w", err)
		}
	}
	if config.MaxToolCallsBeforeFinalize < 0 {
		return fmt.Errorf("creating routed meta-agent: max tool calls before finalize must not be negative, got %d", config.MaxToolCallsBeforeFinalize)
	}
	if config.PromptTokensBeforeFinalize < 0 {
		return fmt.Errorf("creating routed meta-agent: prompt tokens before finalize must not be negative, got %d", config.PromptTokensBeforeFinalize)
	}
	if config.FinalizeBeforeDeadline < 0 {
		return fmt.Errorf("creating routed meta-agent: finalize before deadline must not be negative, got %s", config.FinalizeBeforeDeadline)
	}
	if config.MinRequestBudget < 0 {
		return fmt.Errorf("creating routed meta-agent: min request budget must not be negative, got %s", config.MinRequestBudget)
	}
	if config.ContextBudget.Tokens < 0 {
		return fmt.Errorf("creating routed meta-agent: context budget tokens must not be negative, got %d", config.ContextBudget.Tokens)
	}
	if config.InputContextWindow < 0 {
		return fmt.Errorf("creating routed meta-agent: input context window must not be negative, got %d", config.InputContextWindow)
	}
	for i, validator := range config.ResultValidators {
		if validator == nil {
			return fmt.Errorf("creating routed meta-agent: result validator at index %d is nil", i)
		}
	}
	return nil
}

func validateRoutedConfigForProtocol[Resp, CB any](protocol modelrouter.Protocol, logicalModel string, config Config[Resp, CB]) error {
	if config.ClaudeRequestTimeout != 0 && protocol != modelrouter.ProtocolAnthropicMessages {
		return fmt.Errorf("creating routed meta-agent: ClaudeRequestTimeout requires Anthropic Messages, not %s", protocol)
	}
	if config.MaxToolCallsBeforeFinalize != 0 && protocol != modelrouter.ProtocolAnthropicMessages {
		return fmt.Errorf("creating routed meta-agent: MaxToolCallsBeforeFinalize is supported only on the Anthropic Messages protocol, not %s", protocol)
	}
	if config.PromptTokensBeforeFinalize != 0 && protocol != modelrouter.ProtocolAnthropicMessages {
		return fmt.Errorf("creating routed meta-agent: PromptTokensBeforeFinalize is supported only on the Anthropic Messages protocol, not %s", protocol)
	}
	if config.FinalizeBeforeDeadline != 0 && protocol != modelrouter.ProtocolAnthropicMessages {
		return fmt.Errorf("creating routed meta-agent: FinalizeBeforeDeadline is supported only on the Anthropic Messages protocol, not %s", protocol)
	}
	if config.MinRequestBudget != 0 && protocol != modelrouter.ProtocolAnthropicMessages {
		return fmt.Errorf("creating routed meta-agent: MinRequestBudget is supported only on the Anthropic Messages protocol, not %s", protocol)
	}
	if config.EnforceInputBudget && protocol != modelrouter.ProtocolAnthropicMessages {
		return fmt.Errorf("creating routed meta-agent: EnforceInputBudget is supported only on the Anthropic Messages protocol, not %s", protocol)
	}
	if config.InputBudgetNoReduction && protocol != modelrouter.ProtocolAnthropicMessages {
		return fmt.Errorf("creating routed meta-agent: InputBudgetNoReduction is supported only on the Anthropic Messages protocol, not %s", protocol)
	}
	if config.ContextBudget.Tokens != 0 && protocol != modelrouter.ProtocolAnthropicMessages {
		return fmt.Errorf("creating routed meta-agent: ContextBudget is supported only on the Anthropic Messages protocol, not %s", protocol)
	}
	if config.CacheTTL != 0 && protocol != modelrouter.ProtocolAnthropicMessages {
		return fmt.Errorf("creating routed meta-agent: CacheTTL is supported only on the Anthropic Messages protocol, not %s", protocol)
	}
	if config.RefusalFallbackModel != "" && protocol != modelrouter.ProtocolAnthropicMessages {
		return fmt.Errorf("creating routed meta-agent: RefusalFallbackModel is supported only on the Anthropic Messages protocol, not %s", protocol)
	}
	if config.Retry != nil && protocol == modelrouter.ProtocolOpenAIResponses {
		return fmt.Errorf("creating routed meta-agent: Retry is not supported on the %s protocol", protocol)
	}
	switch protocol {
	case modelrouter.ProtocolGoogleGenAI:
		// Long-decode models (Gemini 4) accept more output than one request
		// returns; the registry carries that limit.
		if limit := cmp.Or(model.Resolve(logicalModel).MaxOutputTokens, int64(65536)); config.MaxTokens > limit {
			return fmt.Errorf("creating routed Google executor: max output tokens %d exceeds maximum of %d for model %q", config.MaxTokens, limit, logicalModel)
		}
		if config.ThinkingBudget > math.MaxInt32 {
			return fmt.Errorf("creating routed Google executor: thinking budget %d exceeds maximum integer value of %d", config.ThinkingBudget, int64(math.MaxInt32))
		}
		maxOutputTokens := cmp.Or(config.MaxTokens, int64(65536))
		if config.ThinkingBudget > 0 && config.ThinkingBudget >= maxOutputTokens {
			return fmt.Errorf("creating routed Google executor: thinking budget (%d) must be less than max output tokens (%d)", config.ThinkingBudget, maxOutputTokens)
		}

	case modelrouter.ProtocolAnthropicMessages:
		maxTokens := cmp.Or(config.MaxTokens, defaultMaxTokens)
		if maxTokens > 128000 {
			return fmt.Errorf("creating routed Claude executor: max tokens %d exceeds maximum of 128000", maxTokens)
		}
		if config.ThinkingBudget > 0 && config.ThinkingBudget < 1024 {
			return fmt.Errorf("creating routed Claude executor: thinking budget_tokens must be at least 1024, got %d", config.ThinkingBudget)
		}
		if config.ThinkingBudget > 0 && config.ThinkingBudget >= maxTokens {
			return fmt.Errorf("creating routed Claude executor: thinking budget_tokens (%d) must be less than max_tokens (%d)", config.ThinkingBudget, maxTokens)
		}

	case modelrouter.ProtocolOpenAIChatCompletions:
		// The OpenAI executor accepts every positive int64 output limit. Other
		// unsupported features were rejected by Plan.ValidateRequirements.
	}
	return nil
}

func validateSubmitToolForProtocol[Resp, CB any](protocol modelrouter.Protocol, config Config[Resp, CB]) error {
	var err error
	switch protocol {
	case modelrouter.ProtocolGoogleGenAI:
		tool, buildErr := submitresult.GoogleTool(submitOptions(config))
		err = buildErr
		if err == nil && config.SuspendToolName != "" && config.SuspendToolName == tool.Definition.Name {
			return fmt.Errorf("creating routed meta-agent: suspend tool name %q collides with the submit tool name", config.SuspendToolName)
		}
	case modelrouter.ProtocolAnthropicMessages:
		tool, buildErr := submitresult.ClaudeTool(submitOptions(config))
		err = buildErr
		if err == nil && config.SuspendToolName != "" && config.SuspendToolName == tool.Definition.Name {
			return fmt.Errorf("creating routed meta-agent: suspend tool name %q collides with the submit tool name", config.SuspendToolName)
		}
	case modelrouter.ProtocolOpenAIChatCompletions:
		_, err = submitresult.OpenAITool(submitOptions(config))
	case modelrouter.ProtocolOpenAIResponses:
		tool, buildErr := submitresult.ResponsesTool(submitOptions(config))
		err = buildErr
		if err == nil && config.SuspendToolName != "" && config.SuspendToolName == tool.Definition.Name {
			return fmt.Errorf("creating routed meta-agent: suspend tool name %q collides with the submit tool name", config.SuspendToolName)
		}
	}
	if err != nil {
		return fmt.Errorf("building submit tool: %w", err)
	}
	return nil
}

func routedAttribution(plan modelrouter.Plan) agenttrace.Attribution {
	attribution := plan.Attribution()
	return agenttrace.Attribution{
		ProviderName: attribution.ProviderName,
		System:       attribution.LegacySystem,
		LogicalModel: plan.LogicalModel(),
		Protocol:     string(plan.Protocol()),
	}
}
