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
	"net/http"
	"strings"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/executor/openai/chatcompletionexecutor"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/submitresult"
	"chainguard.dev/driftlessaf/agents/toolcall/openaistool"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

// openAICompatAgent implements Agent using the OpenAI-compatible API (e.g. Vertex AI partner models).
type openAICompatAgent[Req promptbuilder.Bindable, Resp, CB any] struct {
	executor chatcompletionexecutor.Interface[Req, Resp]
	config   Config[Resp, CB]
}

// OpenAICompatibleProvider configures an external OpenAI-compatible backend.
// APIKey is used only to construct the authenticated client; it is not added
// to logs, traces, metrics, or resource labels.
type OpenAICompatibleProvider struct {
	BaseURL             string
	APIKey              string
	Provider            chatcompletionexecutor.Provider
	TokenLimitParameter chatcompletionexecutor.TokenLimitParameter
}

// NewOpenAICompatible creates an agent for an explicitly configured external
// OpenAI-compatible backend. Callers must provide the serving provider and
// token-limit parameter rather than relying on model-name routing.
func NewOpenAICompatible[Req promptbuilder.Bindable, Resp, CB any](
	provider OpenAICompatibleProvider,
	model string,
	config Config[Resp, CB],
) (Agent[Req, Resp, CB], error) {
	if strings.TrimSpace(provider.BaseURL) == "" {
		return nil, fmt.Errorf("creating OpenAI-compatible executor: base URL cannot be empty")
	}
	if strings.TrimSpace(provider.APIKey) == "" {
		return nil, fmt.Errorf("creating OpenAI-compatible executor: API key cannot be empty")
	}
	if strings.TrimSpace(model) == "" {
		return nil, fmt.Errorf("creating OpenAI-compatible executor: model cannot be empty")
	}
	if err := validateOpenAICompatibleConfig(config); err != nil {
		return nil, err
	}

	client := openai.NewClient(
		option.WithBaseURL(provider.BaseURL),
		option.WithAPIKey(provider.APIKey),
		// The SDK's own default client stops waiting for response headers
		// after 10 minutes. A non-streaming completion sends its headers only
		// when generation ends, so that bound would cut off long reasoning
		// turns. http.DefaultClient has no such bound.
		option.WithHTTPClient(http.DefaultClient),
	)

	return newOpenAICompatibleAgentWithClient[Req, Resp, CB](
		client,
		model,
		provider.Provider,
		provider.TokenLimitParameter,
		map[string]string{"model_name": strings.ToLower(model)},
		config,
	)
}

// newOpenAICompatAgent creates an agent using Vertex AI's OpenAI-compatible endpoint.
// Model names use publisher/model format (e.g. "google/gemini-3.1-pro-preview").
func newOpenAICompatAgent[Req promptbuilder.Bindable, Resp, CB any](
	ctx context.Context,
	projectID, region, model string,
	config Config[Resp, CB],
) (Agent[Req, Resp, CB], error) {
	if err := validateOpenAICompatibleConfig(config); err != nil {
		return nil, err
	}

	// Use GCP Application Default Credentials for authentication.
	// The oauth2 transport overwrites the Authorization header set by the OpenAI SDK,
	// replacing the dummy API key with a real GCP access token on each request.
	tokenSource, err := google.DefaultTokenSource(ctx, "https://www.googleapis.com/auth/cloud-platform")
	if err != nil {
		return nil, fmt.Errorf("creating GCP token source: %w", err)
	}

	// The "global" region uses a different hostname than regional endpoints.
	var baseURL string
	if region == "global" {
		baseURL = fmt.Sprintf(
			"https://aiplatform.googleapis.com/v1beta1/projects/%s/locations/global/endpoints/openapi",
			projectID,
		)
	} else {
		baseURL = fmt.Sprintf(
			"https://%s-aiplatform.googleapis.com/v1beta1/projects/%s/locations/%s/endpoints/openapi",
			region, projectID, region,
		)
	}

	client := openai.NewClient(
		option.WithBaseURL(baseURL),
		// Provide a non-empty placeholder; the oauth2 transport replaces this with a real GCP token.
		option.WithAPIKey("vertex-ai-auth"),
		option.WithHTTPClient(&http.Client{
			Transport: &oauth2.Transport{Source: tokenSource},
		}),
	)

	return newOpenAICompatibleAgentWithClient[Req, Resp, CB](
		client,
		model,
		chatcompletionexecutor.ProviderOpenAICompatible,
		chatcompletionexecutor.TokenLimitMaxCompletionTokens,
		map[string]string{
			"projectID":  projectID,
			"region":     region,
			"model_name": strings.ToLower(model),
		},
		config,
	)
}

func newOpenAICompatibleAgentWithClient[Req promptbuilder.Bindable, Resp, CB any](
	client openai.Client,
	model string,
	provider chatcompletionexecutor.Provider,
	tokenLimitParameter chatcompletionexecutor.TokenLimitParameter,
	resourceLabels map[string]string,
	config Config[Resp, CB],
) (Agent[Req, Resp, CB], error) {
	return newOpenAIAgentWithClient[Req, Resp, CB](openAIAgentConstruction{
		client:              client,
		providerModelID:     model,
		legacyProvider:      &provider,
		tokenLimitParameter: tokenLimitParameter,
		applyTemperature:    true,
		maxTokens:           32768,
		resourceLabels:      resourceLabels,
	}, config)
}

type openAIAgentConstruction struct {
	client              openai.Client
	providerModelID     string
	legacyProvider      *chatcompletionexecutor.Provider
	tokenLimitParameter chatcompletionexecutor.TokenLimitParameter
	applyTemperature    bool
	maxTokens           int64
	resourceLabels      map[string]string
	attribution         *agenttrace.Attribution
}

func newRoutedOpenAIChatCompletionsAgent[Req promptbuilder.Bindable, Resp, CB any](
	binding OpenAIChatCompletionsBinding,
	config Config[Resp, CB],
) (Agent[Req, Resp, CB], error) {
	plan := binding.Plan()
	maxTokens := cmp.Or(config.MaxTokens, int64(32768))
	attribution := routedAttribution(plan)
	attribution.Serving.Location = binding.ResourceLabels()["region"]
	return newOpenAIAgentWithClient[Req, Resp, CB](openAIAgentConstruction{
		client:              binding.Client(),
		providerModelID:     plan.ProviderModelID(),
		tokenLimitParameter: binding.TokenLimitParameter(),
		applyTemperature:    plan.Capabilities().SamplingParameters,
		maxTokens:           maxTokens,
		resourceLabels:      binding.ResourceLabels(),
		attribution:         &attribution,
	}, config)
}

func newOpenAIAgentWithClient[Req promptbuilder.Bindable, Resp, CB any](
	construction openAIAgentConstruction,
	config Config[Resp, CB],
) (Agent[Req, Resp, CB], error) {
	// Build the terminal submit_result tool. The executor gates accepted
	// submissions on the configured result validators before committing them
	// as the run's final result.
	submitTool, err := submitresult.OpenAITool(submitOptions(config))
	if err != nil {
		return nil, fmt.Errorf("building submit tool: %w", err)
	}

	executorOpts := []chatcompletionexecutor.Option[Req, Resp]{
		chatcompletionexecutor.WithModel[Req, Resp](construction.providerModelID),
		chatcompletionexecutor.WithMaxTokens[Req, Resp](construction.maxTokens),
		chatcompletionexecutor.WithTokenLimitParameter[Req, Resp](construction.tokenLimitParameter),
		chatcompletionexecutor.WithSubmitResultProvider[Req, Resp](func() (openaistool.SubmitMetadata[Resp], error) { return submitTool, nil }),
		chatcompletionexecutor.WithResourceLabels[Req, Resp](construction.resourceLabels),
	}
	if construction.legacyProvider != nil {
		executorOpts = append(executorOpts, chatcompletionexecutor.WithProvider[Req, Resp](*construction.legacyProvider))
	}
	if construction.applyTemperature {
		executorOpts = append(executorOpts, chatcompletionexecutor.WithTemperature[Req, Resp](0.2))
	} else {
		executorOpts = append(executorOpts, chatcompletionexecutor.WithoutTemperature[Req, Resp]())
	}
	if construction.attribution != nil {
		executorOpts = append(executorOpts, chatcompletionexecutor.WithAttribution[Req, Resp](*construction.attribution))
	}
	for _, v := range config.ResultValidators {
		executorOpts = append(executorOpts, chatcompletionexecutor.WithResultValidator[Req, Resp](v))
	}

	if config.MaxTurns > 0 {
		executorOpts = append(executorOpts, chatcompletionexecutor.WithMaxTurns[Req, Resp](config.MaxTurns))
	}

	if config.ToolCallConcurrency > 0 {
		executorOpts = append(executorOpts, chatcompletionexecutor.WithToolCallConcurrency[Req, Resp](config.ToolCallConcurrency))
	}

	if config.WithholdToolArgs {
		executorOpts = append(executorOpts, chatcompletionexecutor.WithToolArgsWithheld[Req, Resp]())
	}

	if instructions := systemInstructions(config.SystemInstructions); instructions != nil {
		executorOpts = append(executorOpts, chatcompletionexecutor.WithSystemInstructions[Req, Resp](instructions))
	}

	// The OpenAI-compatible API has no per-block prompt-cache semantics, so
	// the suffix is simply appended to the built user prompt (see
	// chatcompletionexecutor.WithUserPromptSuffix).
	if config.UserPromptSuffix != nil {
		executorOpts = append(executorOpts, chatcompletionexecutor.WithUserPromptSuffix[Req, Resp](config.UserPromptSuffix))
	}

	if config.Effort != "" {
		executorOpts = append(executorOpts, chatcompletionexecutor.WithEffort[Req, Resp](config.Effort))
	}

	if config.Retry != nil {
		executorOpts = append(executorOpts, chatcompletionexecutor.WithRetryConfig[Req, Resp](*config.Retry))
	}

	exec, err := chatcompletionexecutor.New[Req, Resp](construction.client, config.UserPrompt, executorOpts...)
	if err != nil {
		return nil, fmt.Errorf("creating OpenAI-compatible executor: %w", err)
	}

	return &openAICompatAgent[Req, Resp, CB]{
		executor: exec,
		config:   config,
	}, nil
}

func validateOpenAICompatibleConfig[Resp, CB any](config Config[Resp, CB]) error {
	if config.UserPrompt == nil {
		return fmt.Errorf("creating OpenAI-compatible executor: prompt cannot be nil")
	}
	// These constructors set no logical model, so the executor would resolve
	// a ByModel against the empty id and send every slot's default.
	if instructions := systemInstructions(config.SystemInstructions); instructions != nil {
		if _, ok := instructions.(*promptbuilder.Prompt); !ok {
			return fmt.Errorf("creating OpenAI-compatible executor: system instructions must be a *promptbuilder.Prompt, got %T: this constructor has no logical model to resolve them against; use NewWithTarget or NewRouted", instructions)
		}
	}
	// Suspend/resume is not wired for this backend yet: chatcompletionexecutor has no
	// suspend tool option, so a set SuspendToolName would otherwise be silently
	// dropped and the advertised pause lifecycle could never fire. Fail closed
	// with a clear error until the chatcompletionexecutor suspend/resume slice lands
	// (DEV-2247). openAICompatAgent likewise does not implement Resumer, so
	// AsResumer reports false for agents built here.
	if config.SuspendToolName != "" {
		return fmt.Errorf("suspend/resume (SuspendToolName %q) is not yet supported on the OpenAI-compatible backend; it lands with the chatcompletionexecutor suspend/resume slice", config.SuspendToolName)
	}
	if config.SuspendOnSubmit {
		return errors.New("suspend/resume (SuspendOnSubmit) is not yet supported on the OpenAI-compatible backend")
	}
	if config.MaxToolCallsBeforeFinalize != 0 {
		return fmt.Errorf("MaxToolCallsBeforeFinalize (%d) is not supported on the OpenAI-compatible backend", config.MaxToolCallsBeforeFinalize)
	}
	if config.PromptTokensBeforeFinalize != 0 {
		return fmt.Errorf("PromptTokensBeforeFinalize (%d) is not supported on the OpenAI-compatible backend", config.PromptTokensBeforeFinalize)
	}
	if config.FinalizeBeforeDeadline != 0 {
		return fmt.Errorf("FinalizeBeforeDeadline (%s) is not supported on the OpenAI-compatible backend", config.FinalizeBeforeDeadline)
	}
	if config.MinRequestBudget != 0 {
		return fmt.Errorf("MinRequestBudget (%s) is not supported on the OpenAI-compatible backend", config.MinRequestBudget)
	}
	if config.EnforceInputBudget {
		return errors.New("EnforceInputBudget is not supported on the OpenAI-compatible backend")
	}
	if config.InputBudgetNoReduction {
		return errors.New("InputBudgetNoReduction is not supported on the OpenAI-compatible backend")
	}
	if config.ContextBudget.Tokens != 0 {
		return errors.New("ContextBudget is not supported on the OpenAI-compatible backend")
	}
	if config.CacheTTL != 0 {
		return errors.New("CacheTTL is not supported on the OpenAI-compatible backend")
	}
	return nil
}

func (a *openAICompatAgent[Req, Resp, CB]) Execute(ctx context.Context, request Req, callbacks CB) (Resp, error) {
	tools, err := a.config.Tools.Tools(ctx, callbacks)
	if err != nil {
		var zero Resp
		return zero, fmt.Errorf("building tools: %w", err)
	}
	return a.executor.Execute(ctx, request, openaistool.Map(tools))
}
