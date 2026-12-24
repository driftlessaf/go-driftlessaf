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
	"strings"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/checkpoint"
	"chainguard.dev/driftlessaf/agents/executor/claudeexecutor"
	"chainguard.dev/driftlessaf/agents/internal/claudebackend"
	agentmodel "chainguard.dev/driftlessaf/agents/model"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/submitresult"
	"chainguard.dev/driftlessaf/agents/toolcall/claudetool"
	"github.com/anthropics/anthropic-sdk-go"
)

// defaultMaxTokens is the per-turn output-token cap applied when Config.MaxTokens
// is unset. It matches the historical meta-agent default; agents that need room
// for extended thinking plus a tool call on the same turn raise it via Config.
const defaultMaxTokens int64 = 32000

// defaultClaudeTemperature is the meta-agent's sampling temperature on models
// whose provider surface accepts sampling parameters.
const defaultClaudeTemperature = 0.2

// claudeAgent implements Agent using the Claude backend selected by
// claudebackend.
type claudeAgent[Req promptbuilder.Bindable, Resp, CB any] struct {
	executor claudeexecutor.Interface[Req, Resp]
	config   Config[Resp, CB]
}

// suspendToolParam builds the suspend tool's schema: a required question and
// an optional context. Only question is required, so a caller or model that
// sends question alone keeps working exactly as before the context property
// existed; checkpoint.QuestionFromPending reads the same required key.
func suspendToolParam(name, desc string) anthropic.ToolParam {
	return anthropic.ToolParam{
		Name:        name,
		Description: anthropic.String(desc),
		InputSchema: anthropic.ToolInputSchemaParam{
			Type: "object",
			Properties: map[string]any{
				suspendQuestionProperty: map[string]any{
					"type":        "string",
					"description": suspendQuestionDescription,
				},
				suspendContextProperty: map[string]any{
					"type":        "string",
					"description": suspendContextDescription,
				},
			},
			Required: []string{suspendQuestionProperty},
		},
	}
}

func newClaudeAgent[Req promptbuilder.Bindable, Resp, CB any](
	ctx context.Context,
	projectID, region, model string,
	config Config[Resp, CB],
) (Agent[Req, Resp, CB], error) {
	backend, err := claudebackend.Resolve(ctx, projectID, region, model)
	if err != nil {
		return nil, err
	}
	return newClaudeAgentWithMessages[Req, Resp, CB](claudeAgentConstruction{
		messages:         backend.Messages,
		providerModelID:  backend.ModelID,
		logicalModelID:   backend.ModelID,
		legacyProvider:   &backend.Provider,
		applyTemperature: agentmodel.Resolve(backend.ModelID).SamplingParams,
		resourceLabels:   map[string]string{"projectID": projectID, "region": region, "model_name": strings.ToLower(backend.ModelID)},
	}, config)
}

type claudeAgentConstruction struct {
	messages         anthropic.MessageService
	providerModelID  string
	logicalModelID   string
	routed           bool
	legacyProvider   *claudeexecutor.Provider
	applyTemperature bool
	resourceLabels   map[string]string
	attribution      *agenttrace.Attribution
	refusalFallback  *claudeexecutor.RefusalFallback
}

// newRoutedClaudeAgent builds the agent binding serves, retrying refused
// turns on fallback when it is not nil.
func newRoutedClaudeAgent[Req promptbuilder.Bindable, Resp, CB any](
	binding AnthropicMessagesBinding,
	fallback *AnthropicMessagesBinding,
	config Config[Resp, CB],
) (Agent[Req, Resp, CB], error) {
	plan := binding.Plan()
	construction := claudeAgentConstruction{
		messages:         binding.Messages(),
		providerModelID:  plan.ProviderModelID(),
		logicalModelID:   plan.LogicalModel(),
		routed:           true,
		applyTemperature: plan.Capabilities().SamplingParameters,
		resourceLabels:   binding.ResourceLabels(),
		attribution:      new(bindingAttribution(binding)),
	}
	if fallback != nil {
		construction.refusalFallback = &claudeexecutor.RefusalFallback{
			Messages:        fallback.Messages(),
			ProviderModelID: fallback.Plan().ProviderModelID(),
			LogicalModelID:  fallback.Plan().LogicalModel(),
			Attribution:     bindingAttribution(*fallback),
			ResourceLabels:  fallback.ResourceLabels(),
		}
	}
	return newClaudeAgentWithMessages[Req, Resp, CB](construction, config)
}

// bindingAttribution is the attribution of the turns binding serves.
func bindingAttribution(binding AnthropicMessagesBinding) agenttrace.Attribution {
	attribution := routedAttribution(binding.Plan())
	attribution.Serving.Location = binding.ResourceLabels()["region"]
	return attribution
}

func newClaudeAgentWithMessages[Req promptbuilder.Bindable, Resp, CB any](
	construction claudeAgentConstruction,
	config Config[Resp, CB],
) (Agent[Req, Resp, CB], error) {
	// Build the terminal submit_result tool. The executor gates accepted
	// submissions on the configured result validators before committing them
	// as the run's final result.
	submitTool, err := submitresult.ClaudeTool(submitOptions(config))
	if err != nil {
		return nil, fmt.Errorf("building submit tool: %w", err)
	}

	modelOption := claudeexecutor.WithModel[Req, Resp](construction.providerModelID)
	if construction.routed {
		modelOption = claudeexecutor.WithRoutedModel[Req, Resp](construction.providerModelID, construction.logicalModelID)
	}
	executorOpts := []claudeexecutor.Option[Req, Resp]{
		modelOption,
		claudeexecutor.WithRequestTimeout[Req, Resp](config.ClaudeRequestTimeout),
		claudeexecutor.WithMaxTokens[Req, Resp](cmp.Or(config.MaxTokens, defaultMaxTokens)),
		claudeexecutor.WithSubmitResultProvider[Req, Resp](func() (claudetool.SubmitMetadata[Resp], error) { return submitTool, nil }),
		claudeexecutor.WithResourceLabels[Req, Resp](construction.resourceLabels),
	}
	if construction.legacyProvider != nil {
		executorOpts = append(executorOpts, claudeexecutor.WithProvider[Req, Resp](*construction.legacyProvider))
	}
	if construction.applyTemperature {
		executorOpts = append(executorOpts, claudeexecutor.WithTemperature[Req, Resp](defaultClaudeTemperature))
	} else {
		executorOpts = append(executorOpts, claudeexecutor.WithoutTemperature[Req, Resp]())
	}
	if construction.attribution != nil {
		executorOpts = append(executorOpts, claudeexecutor.WithAttribution[Req, Resp](*construction.attribution))
	}
	for _, v := range config.ResultValidators {
		executorOpts = append(executorOpts, claudeexecutor.WithResultValidator[Req, Resp](v))
	}

	if config.MaxTurns > 0 {
		executorOpts = append(executorOpts, claudeexecutor.WithMaxTurns[Req, Resp](config.MaxTurns))
	}

	if config.ToolCallConcurrency > 0 {
		executorOpts = append(executorOpts, claudeexecutor.WithToolCallConcurrency[Req, Resp](config.ToolCallConcurrency))
	}

	if config.WithholdToolArgs {
		executorOpts = append(executorOpts, claudeexecutor.WithToolArgsWithheld[Req, Resp]())
	}

	if instructions := systemInstructions(config.SystemInstructions); instructions != nil {
		executorOpts = append(executorOpts, claudeexecutor.WithSystemInstructions[Req, Resp](instructions))
	}

	if config.UserPromptSuffix != nil {
		executorOpts = append(executorOpts, claudeexecutor.WithUserPromptSuffix[Req, Resp](config.UserPromptSuffix))
	}

	if config.ThinkingBudget > 0 {
		executorOpts = append(executorOpts, claudeexecutor.WithThinking[Req, Resp](config.ThinkingBudget))
	}

	if config.Effort != "" {
		executorOpts = append(executorOpts, claudeexecutor.WithEffort[Req, Resp](config.Effort))
	}

	if config.DisableTailPromptCaching {
		executorOpts = append(executorOpts, claudeexecutor.WithoutTailCacheControl[Req, Resp]())
	}

	if config.RefusalNudgeMaxRetries > 0 {
		executorOpts = append(executorOpts, claudeexecutor.WithRefusalNudge[Req, Resp](config.RefusalNudgeMaxRetries))
	}

	if config.Retry != nil {
		executorOpts = append(executorOpts, claudeexecutor.WithRetryConfig[Req, Resp](*config.Retry))
	}

	if construction.refusalFallback != nil {
		executorOpts = append(executorOpts, claudeexecutor.WithRefusalFallback[Req, Resp](*construction.refusalFallback))
	}

	if config.MaxToolCallsBeforeFinalize != 0 {
		if config.ThinkingBudget > 0 {
			return nil, errors.New("MaxToolCallsBeforeFinalize is incompatible with ThinkingBudget: explicit thinking forbids the forced submit tool_choice")
		}
		executorOpts = append(executorOpts, claudeexecutor.WithMaxToolCallsBeforeFinalize[Req, Resp](config.MaxToolCallsBeforeFinalize))
	}

	if config.FinalizeBeforeDeadline != 0 {
		if config.ThinkingBudget > 0 {
			return nil, errors.New("FinalizeBeforeDeadline is incompatible with ThinkingBudget: explicit thinking forbids the forced submit tool_choice")
		}
		executorOpts = append(executorOpts, claudeexecutor.WithFinalizeBeforeDeadline[Req, Resp](config.FinalizeBeforeDeadline))
	}

	if config.MinRequestBudget != 0 {
		executorOpts = append(executorOpts, claudeexecutor.WithMinRequestBudget[Req, Resp](config.MinRequestBudget))
	}

	if config.PromptTokensBeforeFinalize != 0 {
		if config.ThinkingBudget > 0 {
			return nil, errors.New("PromptTokensBeforeFinalize is incompatible with ThinkingBudget: explicit thinking forbids the forced submit tool_choice")
		}
		executorOpts = append(executorOpts, claudeexecutor.WithPromptTokensBeforeFinalize[Req, Resp](config.PromptTokensBeforeFinalize))
	}

	if config.EnforceInputBudget {
		executorOpts = append(executorOpts, claudeexecutor.WithInputBudget[Req, Resp](config.InputContextWindow))
	}

	if config.InputBudgetNoReduction {
		executorOpts = append(executorOpts, claudeexecutor.WithInputBudgetNoReduction[Req, Resp]())
	}

	if config.ContextBudget.Tokens != 0 {
		executorOpts = append(executorOpts, claudeexecutor.WithContextBudget[Req, Resp](config.ContextBudget))
	}

	if config.CacheTTL != 0 {
		executorOpts = append(executorOpts, claudeexecutor.WithCacheTTL[Req, Resp](config.CacheTTL))
	}

	if config.SuspendToolName != "" {
		name, desc := config.SuspendToolName, config.SuspendToolDescription
		executorOpts = append(executorOpts, claudeexecutor.WithSuspendTool[Req, Resp](func() (anthropic.ToolParam, error) {
			return suspendToolParam(name, desc), nil
		}))
	}

	if config.SuspendOnSubmit {
		executorOpts = append(executorOpts, claudeexecutor.WithSuspendOnSubmit[Req, Resp]())
	}

	executor, err := claudeexecutor.NewWithMessages[Req, Resp](construction.messages, config.UserPrompt, executorOpts...)
	if err != nil {
		return nil, fmt.Errorf("creating Claude executor: %w", err)
	}

	return &claudeAgent[Req, Resp, CB]{
		executor: executor,
		config:   config,
	}, nil
}

// claudeTemperatureOptions preserves the meta-agent's sampling behavior on
// models that accept temperature while leaving adaptive-thinking models free
// of a parameter their API rejects.
func claudeTemperatureOptions[Req promptbuilder.Bindable, Resp any](modelID string) []claudeexecutor.Option[Req, Resp] {
	if !agentmodel.Resolve(modelID).SamplingParams {
		return nil
	}
	return []claudeexecutor.Option[Req, Resp]{
		claudeexecutor.WithTemperature[Req, Resp](defaultClaudeTemperature),
	}
}

func (a *claudeAgent[Req, Resp, CB]) Execute(ctx context.Context, request Req, callbacks CB) (Resp, error) {
	tools, err := a.config.Tools.Tools(ctx, callbacks)
	if err != nil {
		var zero Resp
		return zero, fmt.Errorf("building tools: %w", err)
	}
	return a.executor.Execute(ctx, request, claudetool.Map(tools))
}

// Resume implements Resumer by delegating to the concrete Claude executor's
// resume capability. Resume is deliberately off the executor's exported
// Interface (see claudeexecutor.Resumer), so the concrete type is reached by
// type assertion; the executor built by claudeexecutor.NewWithMessages always
// satisfies it, making the ok-check a guard against a non-resumable Interface
// implementation being injected, not an expected runtime path.
func (a *claudeAgent[Req, Resp, CB]) Resume(ctx context.Context, env checkpoint.Envelope, answers map[string]string, callbacks CB) (Resp, error) {
	var zero Resp
	tools, err := a.config.Tools.Tools(ctx, callbacks)
	if err != nil {
		return zero, fmt.Errorf("building tools: %w", err)
	}
	resumer, ok := a.executor.(claudeexecutor.Resumer[Req, Resp])
	if !ok {
		return zero, fmt.Errorf("claude executor does not support resume")
	}
	return resumer.Resume(ctx, env, answers, claudetool.Map(tools))
}

// ResumeWithResults implements ResultResumer by delegating to the concrete
// Claude executor, reached by type assertion as in Resume.
func (a *claudeAgent[Req, Resp, CB]) ResumeWithResults(ctx context.Context, env checkpoint.Envelope, results map[string]string, callbacks CB) (Resp, error) {
	var zero Resp
	tools, err := a.config.Tools.Tools(ctx, callbacks)
	if err != nil {
		return zero, fmt.Errorf("building tools: %w", err)
	}
	resumer, ok := a.executor.(claudeexecutor.ResultResumer[Req, Resp])
	if !ok {
		return zero, fmt.Errorf("claude executor does not support resuming with results")
	}
	return resumer.ResumeWithResults(ctx, env, results, claudetool.Map(tools))
}

// Continue implements Continuer by delegating to the concrete Claude
// executor's continue capability, reached by type assertion as in Resume.
func (a *claudeAgent[Req, Resp, CB]) Continue(ctx context.Context, env checkpoint.Envelope, callbacks CB) (Resp, error) {
	var zero Resp
	tools, err := a.config.Tools.Tools(ctx, callbacks)
	if err != nil {
		return zero, fmt.Errorf("building tools: %w", err)
	}
	continuer, ok := a.executor.(claudeexecutor.Continuer[Req, Resp])
	if !ok {
		return zero, fmt.Errorf("claude executor does not support continuing a conversation")
	}
	return continuer.Continue(ctx, env, claudetool.Map(tools))
}
