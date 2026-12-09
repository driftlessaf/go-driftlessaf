/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metaagent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/executor/openai/chatcompletionexecutor"
	"chainguard.dev/driftlessaf/agents/model"
	"chainguard.dev/driftlessaf/agents/modelrouter"
	"github.com/anthropics/anthropic-sdk-go"
	sdkoption "github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/vertex"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/genai"
)

const vertexCloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"

type vertexConfig struct {
	projectID string
	region    string
}

type vertexGoogleGenAIClientFactory func(context.Context, *genai.ClientConfig) (*genai.Client, error)
type vertexAnthropicMessagesFactory func(context.Context, string, string) (anthropic.MessageService, error)
type vertexAnthropicCredentialsOptionFactory func(context.Context, string, string, *google.Credentials) sdkoption.RequestOption
type vertexTokenSourceFactory func(context.Context, ...string) (oauth2.TokenSource, error)

// longDecodeRequestTimeout bounds each Google Gen AI request on a long-decode
// route when the adapter sets no request timeout of its own. One request
// returns up to 65,536 output tokens, and the provider asks clients to allow
// at least 15 minutes per request. The bound applies to each HTTP request, so
// a generation that continues across requests is not cut short. A request
// that stalls past the bound is retried rather than holding the turn until
// the caller's deadline.
const longDecodeRequestTimeout = 20 * time.Minute

// NewVertexGoogleGenAIAdapter constructs a Vertex AI adapter for the Google
// Gen AI protocol. Application Default Credentials remain captured by the SDK
// client and never enter a route or plan. On a long-decode route (Gemini 4)
// each request is bounded by a 20-minute timeout, and the executor retries a
// request that reaches it; other routes have no per-request bound.
func NewVertexGoogleGenAIAdapter(projectID, region string) (GoogleGenAIAdapter, error) {
	return newVertexGoogleGenAIAdapter(projectID, region, genai.NewClient)
}

func newVertexGoogleGenAIAdapter(projectID, region string, newClient vertexGoogleGenAIClientFactory) (GoogleGenAIAdapter, error) {
	return newVertexGoogleGenAIAdapterWithRequestTimeout(projectID, region, 0, newClient, nil)
}

// NewVertexGoogleGenAIAdapterWithRequestTimeout constructs a Vertex AI adapter
// whose individual Google Gen AI requests are bounded by requestTimeout. The
// bound applies to each attempt independently, so the executor's retry policy
// can recover from a stalled request while the caller's context remains the
// authority for the overall agent deadline.
func NewVertexGoogleGenAIAdapterWithRequestTimeout(projectID, region string, requestTimeout time.Duration) (GoogleGenAIAdapter, error) {
	if requestTimeout <= 0 {
		return nil, fmt.Errorf("%w: Vertex Google Gen AI request timeout must be greater than zero", ErrInvalidAdapter)
	}
	return newVertexGoogleGenAIAdapterWithRequestTimeout(projectID, region, requestTimeout, genai.NewClient, nil)
}

// newVertexGoogleGenAIAdapterWithRequestTimeout builds the binding's client
// with newClient. A non-nil newFallbackClient also builds the binding's
// capacity fallback client from the same configuration, before newClient can
// change it.
func newVertexGoogleGenAIAdapterWithRequestTimeout(projectID, region string, requestTimeout time.Duration, newClient, newFallbackClient vertexGoogleGenAIClientFactory) (GoogleGenAIAdapter, error) {
	config, err := newVertexConfig(projectID, region)
	if err != nil {
		return nil, err
	}
	if newClient == nil {
		return nil, fmt.Errorf("%w: Vertex Google Gen AI client factory is nil", ErrInvalidAdapter)
	}
	return func(ctx context.Context, plan modelrouter.Plan) (GoogleGenAIBinding, error) {
		if err := validateVertexPlan(plan, modelrouter.ProtocolGoogleGenAI); err != nil {
			return GoogleGenAIBinding{}, err
		}
		clientConfig := &genai.ClientConfig{
			Project:  config.projectID,
			Location: config.region,
			Backend:  genai.BackendVertexAI,
		}
		timeout := requestTimeout
		if timeout == 0 && model.Resolve(plan.LogicalModel()).LongDecode {
			timeout = longDecodeRequestTimeout
		}
		if timeout > 0 {
			clientConfig.HTTPOptions.Timeout = &timeout
		}
		// Bindings run concurrently, so every error here stays local to this
		// call rather than reusing the adapter constructor's.
		var fallback *genai.Client
		if newFallbackClient != nil {
			fallbackConfig := *clientConfig
			client, err := newFallbackClient(ctx, &fallbackConfig)
			if err != nil {
				return GoogleGenAIBinding{}, fmt.Errorf("creating Google AI capacity fallback client: %w", err)
			}
			fallback = client
		}
		client, err := newClient(ctx, clientConfig)
		if err != nil {
			return GoogleGenAIBinding{}, fmt.Errorf("creating Google AI client: %w", err)
		}
		binding, err := NewGoogleGenAIBinding(plan, client, config.resourceLabels(plan))
		if err != nil {
			return GoogleGenAIBinding{}, err
		}
		binding.retryRequestTimeouts = timeout > 0
		binding.capacityFallback = fallback
		return binding, nil
	}, nil
}

// vertexFlexRegion is the only location that serves Flex PayGo.
const vertexFlexRegion = "global"

// newVertexFlexGoogleGenAIAdapter constructs a Vertex AI adapter for the Google
// Gen AI protocol that requests Flex PayGo on every call. Flex serves only the
// global endpoint, so the adapter ignores the target's region. The
// Flex-only header pair bills every request as Flex and skips Provisioned
// Throughput. Binding a plan whose model Flex does not serve fails before a
// client is built.
//
// With standardFallback, each binding also carries a client for the same
// endpoint that sends only the shared request type, which Vertex AI serves at
// Standard PayGo, still skipping Provisioned Throughput. The executor sends a
// call through it once when Flex rejects the call for capacity.
func newVertexFlexGoogleGenAIAdapter(projectID string, standardFallback bool, newClient vertexGoogleGenAIClientFactory) (GoogleGenAIAdapter, error) {
	if newClient == nil {
		return nil, fmt.Errorf("%w: Vertex Google Gen AI client factory is nil", ErrInvalidAdapter)
	}
	// withHeaders returns a factory that adds headers to every request of
	// the client it builds.
	withHeaders := func(headers map[string]string) vertexGoogleGenAIClientFactory {
		return func(ctx context.Context, config *genai.ClientConfig) (*genai.Client, error) {
			merged := config.HTTPOptions.Headers.Clone()
			if merged == nil {
				merged = make(http.Header, len(headers))
			}
			for name, value := range headers {
				merged.Set(name, value)
			}
			config.HTTPOptions.Headers = merged
			return newClient(ctx, config)
		}
	}
	var newStandardClient vertexGoogleGenAIClientFactory
	if standardFallback {
		newStandardClient = withHeaders(map[string]string{"X-Vertex-AI-LLM-Request-Type": "shared"})
	}
	adapter, err := newVertexGoogleGenAIAdapterWithRequestTimeout(projectID, vertexFlexRegion, 0, withHeaders(map[string]string{
		"X-Vertex-AI-LLM-Request-Type":        "shared",
		"X-Vertex-AI-LLM-Shared-Request-Type": "flex",
	}), newStandardClient)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, plan modelrouter.Plan) (GoogleGenAIBinding, error) {
		if err := checkVertexFlexServes(plan); err != nil {
			return GoogleGenAIBinding{}, err
		}
		return adapter(ctx, plan)
	}, nil
}

// checkVertexFlexServes returns an error when Flex PayGo does not serve the
// plan's provider model ID.
func checkVertexFlexServes(plan modelrouter.Plan) error {
	if !vertexFlexServes(plan) {
		return fmt.Errorf("%w: Vertex AI Flex PayGo does not serve model %q (logical model %q); bind it on a Vertex backend without Flex",
			ErrInvalidBinding, plan.ProviderModelID(), plan.LogicalModel())
	}
	return nil
}

// NewVertexAnthropicMessagesAdapter constructs a Vertex AI adapter for the
// Anthropic Messages protocol. Application Default Credentials are bound only
// while constructing the typed Messages service.
func NewVertexAnthropicMessagesAdapter(projectID, region string) (AnthropicMessagesAdapter, error) {
	return newVertexAnthropicMessagesAdapter(projectID, region, func(ctx context.Context, projectID, region string) (anthropic.MessageService, error) {
		credentials, err := google.FindDefaultCredentials(ctx, vertexCloudPlatformScope)
		if err != nil {
			return anthropic.MessageService{}, fmt.Errorf("finding Google Application Default Credentials: %w", err)
		}
		if credentials == nil {
			return anthropic.MessageService{}, errors.New("finding Google Application Default Credentials: returned nil credentials")
		}
		return newVertexAnthropicMessageService(ctx, projectID, region, credentials, vertex.WithCredentials)
	})
}

// newVertexAnthropicMessageService confines recovery to the SDK constructor.
// vertex.WithCredentials panics when Google transport construction fails even
// though this adapter's public constructor reports setup failures as errors.
func newVertexAnthropicMessageService(
	ctx context.Context,
	projectID, region string,
	credentials *google.Credentials,
	withCredentials vertexAnthropicCredentialsOptionFactory,
) (anthropic.MessageService, error) {
	if credentials == nil {
		return anthropic.MessageService{}, errors.New("vertex anthropic credentials are nil")
	}
	if withCredentials == nil {
		return anthropic.MessageService{}, errors.New("vertex anthropic credentials option factory is nil")
	}

	credentialsOption, err := func() (option sdkoption.RequestOption, err error) {
		defer func() {
			if recovered := recover(); recovered != nil {
				if contextErr := ctx.Err(); contextErr != nil {
					err = contextErr
					return
				}
				switch cause := recovered.(type) {
				case error:
					err = fmt.Errorf("configuring Vertex Anthropic transport: %w", cause)
				default:
					err = fmt.Errorf("configuring Vertex Anthropic transport: %v", cause)
				}
			}
		}()
		return withCredentials(ctx, region, projectID, credentials), nil
	}()
	if err != nil {
		return anthropic.MessageService{}, err
	}

	// Disable SDK retries; the executor owns retry and backoff.
	return anthropic.NewClient(
		credentialsOption,
		sdkoption.WithMaxRetries(0),
	).Messages, nil
}

func newVertexAnthropicMessagesAdapter(projectID, region string, newMessages vertexAnthropicMessagesFactory) (AnthropicMessagesAdapter, error) {
	config, err := newVertexConfig(projectID, region)
	if err != nil {
		return nil, err
	}
	if newMessages == nil {
		return nil, fmt.Errorf("%w: Vertex Anthropic Messages factory is nil", ErrInvalidAdapter)
	}
	return func(ctx context.Context, plan modelrouter.Plan) (AnthropicMessagesBinding, error) {
		if err := validateVertexPlan(plan, modelrouter.ProtocolAnthropicMessages); err != nil {
			return AnthropicMessagesBinding{}, err
		}
		messages, err := newMessages(ctx, config.projectID, config.region)
		if err != nil {
			return AnthropicMessagesBinding{}, fmt.Errorf("creating Vertex Anthropic Messages client: %w", err)
		}
		return NewAnthropicMessagesBinding(plan, messages, config.resourceLabels(plan))
	}, nil
}

// NewVertexOpenAIChatCompletionsAdapter constructs a Vertex AI adapter for the
// OpenAI Chat Completions protocol. The OAuth token source remains attached to
// the SDK transport and never enters a route or plan.
func NewVertexOpenAIChatCompletionsAdapter(projectID, region string) (OpenAIChatCompletionsAdapter, error) {
	return newVertexOpenAIChatCompletionsAdapter(projectID, region, google.DefaultTokenSource)
}

func newVertexOpenAIChatCompletionsAdapter(projectID, region string, newTokenSource vertexTokenSourceFactory) (OpenAIChatCompletionsAdapter, error) {
	config, err := newVertexConfig(projectID, region)
	if err != nil {
		return nil, err
	}
	if newTokenSource == nil {
		return nil, fmt.Errorf("%w: Vertex token-source factory is nil", ErrInvalidAdapter)
	}
	return func(ctx context.Context, plan modelrouter.Plan) (OpenAIChatCompletionsBinding, error) {
		if err := validateVertexPlan(plan, modelrouter.ProtocolOpenAIChatCompletions); err != nil {
			return OpenAIChatCompletionsBinding{}, err
		}
		tokenSource, err := newTokenSource(ctx, vertexCloudPlatformScope)
		if err != nil {
			return OpenAIChatCompletionsBinding{}, fmt.Errorf("creating GCP token source: %w", err)
		}
		if tokenSource == nil {
			return OpenAIChatCompletionsBinding{}, fmt.Errorf("creating GCP token source: returned nil token source")
		}

		return NewOpenAIChatCompletionsBinding(
			plan,
			openai.NewClient(
				option.WithBaseURL(config.openAIBaseURL()),
				// The oauth2 transport replaces this non-empty placeholder with a
				// GCP access token on every request.
				option.WithAPIKey("vertex-ai-auth"),
				option.WithHTTPClient(&http.Client{
					Transport: &oauth2.Transport{Source: tokenSource},
				}),
			),
			chatcompletionexecutor.TokenLimitMaxCompletionTokens,
			config.resourceLabels(plan),
		)
	}, nil
}

func newVertexConfig(projectID, region string) (vertexConfig, error) {
	if strings.TrimSpace(projectID) == "" {
		return vertexConfig{}, fmt.Errorf("%w: Vertex project ID cannot be empty", ErrInvalidAdapter)
	}
	if !isVertexResourceComponent(projectID) {
		return vertexConfig{}, fmt.Errorf("%w: Vertex project ID must contain only lowercase letters, digits, or hyphens", ErrInvalidAdapter)
	}
	if strings.TrimSpace(region) == "" {
		return vertexConfig{}, fmt.Errorf("%w: Vertex region cannot be empty", ErrInvalidAdapter)
	}
	if !isVertexResourceComponent(region) {
		return vertexConfig{}, fmt.Errorf("%w: Vertex region must contain only lowercase letters, digits, or hyphens", ErrInvalidAdapter)
	}
	return vertexConfig{projectID: projectID, region: region}, nil
}

func isVertexResourceComponent(value string) bool {
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			continue
		}
		return false
	}
	return true
}

func validateVertexPlan(plan modelrouter.Plan, protocol modelrouter.Protocol) error {
	if err := validateBindingPlan(plan, protocol); err != nil {
		return err
	}
	if plan.Provider() != modelrouter.ProviderVertexAI {
		return fmt.Errorf("%w: Vertex adapter received provider %q", ErrInvalidBinding, plan.Provider())
	}
	attribution := plan.Attribution()
	if attribution.ProviderName != "gcp.vertex_ai" || attribution.LegacySystem != agenttrace.SystemGoogleVertex {
		return fmt.Errorf("%w: Vertex route attribution must use provider name %q and legacy system %q, got %q and %q",
			ErrInvalidBinding, "gcp.vertex_ai", agenttrace.SystemGoogleVertex, attribution.ProviderName, attribution.LegacySystem)
	}
	return nil
}

func (c vertexConfig) resourceLabels(plan modelrouter.Plan) map[string]string {
	return map[string]string{
		"projectID":  c.projectID,
		"region":     c.region,
		"model_name": strings.ToLower(plan.ProviderModelID()),
	}
}

func (c vertexConfig) openAIBaseURL() string {
	if c.region == "global" {
		return fmt.Sprintf(
			"https://aiplatform.googleapis.com/v1beta1/projects/%s/locations/global/endpoints/openapi",
			c.projectID,
		)
	}
	return fmt.Sprintf(
		"https://%s-aiplatform.googleapis.com/v1beta1/projects/%s/locations/%s/endpoints/openapi",
		c.region, c.projectID, c.region,
	)
}
