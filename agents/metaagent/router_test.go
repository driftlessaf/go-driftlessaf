/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metaagent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/effort"
	"chainguard.dev/driftlessaf/agents/modelrouter"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"github.com/anthropics/anthropic-sdk-go"
	sdkoption "github.com/anthropics/anthropic-sdk-go/option"
	"github.com/openai/openai-go/v3"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/genai"
)

func TestRouteResolutionBindsTheSelectedAnthropicPlan(t *testing.T) {
	t.Parallel()

	selection := modelrouter.Selection{Provider: "selected-provider", LogicalModel: "claude-sonnet-4-6"}
	routes := mustRouteRegistry(t, routedTestRoute(selection, modelrouter.ProtocolAnthropicMessages, "provider-deployment-42"))
	adapterCalls := 0
	adapters, err := NewAnthropicMessagesAdapterRegistry(AnthropicMessagesRegistration{
		Provider: selection.Provider,
		Adapter: func(_ context.Context, plan modelrouter.Plan) (AnthropicMessagesBinding, error) {
			adapterCalls++
			return NewAnthropicMessagesBinding(plan, anthropic.NewMessageService(), map[string]string{"workload": "judge"})
		},
	})
	if err != nil {
		t.Fatalf("NewAnthropicMessagesAdapterRegistry: %v", err)
	}
	router := mustRouter(t, routes, AdapterRegistries{AnthropicMessages: adapters})

	resolution, err := router.Resolve(selection)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got, want := resolution.Plan().ProviderModelID(), "provider-deployment-42"; got != want {
		t.Fatalf("resolved provider model ID = %q, want %q", got, want)
	}
	binding, err := resolution.BindAnthropicMessages(t.Context(), modelrouter.Requirements{MaximumOutputTokens: true})
	if err != nil {
		t.Fatalf("BindAnthropicMessages: %v", err)
	}
	if adapterCalls != 1 {
		t.Fatalf("adapter calls = %d, want 1", adapterCalls)
	}
	if !binding.Plan().SameResolution(resolution.Plan()) {
		t.Error("binding plan does not carry the selected route resolution")
	}
	if got, want := binding.ResourceLabels()["workload"], "judge"; got != want {
		t.Errorf("binding workload label = %q, want %q", got, want)
	}
}

func TestRouteResolutionRejectsProtocolAndRequirementsBeforeAdapter(t *testing.T) {
	t.Parallel()

	selection := modelrouter.Selection{Provider: "selected-provider", LogicalModel: "claude-sonnet-4-6"}
	route := routedTestRoute(selection, modelrouter.ProtocolAnthropicMessages, "provider-deployment-42")
	route.Capabilities.MaximumOutputTokens = false
	adapterCalls := 0
	adapters, err := NewAnthropicMessagesAdapterRegistry(AnthropicMessagesRegistration{
		Provider: selection.Provider,
		Adapter: func(context.Context, modelrouter.Plan) (AnthropicMessagesBinding, error) {
			adapterCalls++
			return AnthropicMessagesBinding{}, errors.New("must not be called")
		},
	})
	if err != nil {
		t.Fatalf("NewAnthropicMessagesAdapterRegistry: %v", err)
	}
	resolution, err := mustRouter(t, mustRouteRegistry(t, route), AdapterRegistries{AnthropicMessages: adapters}).Resolve(selection)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	if _, err := resolution.BindGoogleGenAI(t.Context(), modelrouter.Requirements{}); err == nil || !strings.Contains(err.Error(), "want \"google-gen-ai\"") {
		t.Fatalf("BindGoogleGenAI error = %v, want protocol mismatch", err)
	}
	if _, err := resolution.BindAnthropicMessages(t.Context(), modelrouter.Requirements{MaximumOutputTokens: true}); !errors.Is(err, modelrouter.ErrUnsupportedCapability) {
		t.Fatalf("BindAnthropicMessages error = %v, want ErrUnsupportedCapability", err)
	}
	if adapterCalls != 0 {
		t.Fatalf("adapter calls = %d, want 0", adapterCalls)
	}
}

func TestRouteResolutionRejectsInvalidAdapterBindings(t *testing.T) {
	t.Parallel()

	selection := modelrouter.Selection{Provider: "selected-provider", LogicalModel: "claude-sonnet-4-6"}
	route := routedTestRoute(selection, modelrouter.ProtocolAnthropicMessages, "provider-deployment-42")
	foreignRegistry := mustRouteRegistry(t, route)
	foreignPlan, err := foreignRegistry.Resolve(selection)
	if err != nil {
		t.Fatalf("foreign Resolve: %v", err)
	}

	tests := []struct {
		name    string
		adapter AnthropicMessagesAdapter
	}{
		{
			name: "zero binding",
			adapter: func(context.Context, modelrouter.Plan) (AnthropicMessagesBinding, error) {
				return AnthropicMessagesBinding{}, nil
			},
		},
		{
			name: "same-looking foreign plan",
			adapter: func(context.Context, modelrouter.Plan) (AnthropicMessagesBinding, error) {
				return NewAnthropicMessagesBinding(foreignPlan, anthropic.NewMessageService(), nil)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			adapters, err := NewAnthropicMessagesAdapterRegistry(AnthropicMessagesRegistration{
				Provider: selection.Provider,
				Adapter:  tc.adapter,
			})
			if err != nil {
				t.Fatalf("NewAnthropicMessagesAdapterRegistry: %v", err)
			}
			resolution, err := mustRouter(t, mustRouteRegistry(t, route), AdapterRegistries{AnthropicMessages: adapters}).Resolve(selection)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if _, err := resolution.BindAnthropicMessages(t.Context(), modelrouter.Requirements{}); !errors.Is(err, ErrInvalidBinding) {
				t.Fatalf("BindAnthropicMessages error = %v, want ErrInvalidBinding", err)
			}
		})
	}
}

func TestZeroRouteResolutionCannotBind(t *testing.T) {
	t.Parallel()

	var resolution RouteResolution
	if _, err := resolution.BindAnthropicMessages(t.Context(), modelrouter.Requirements{}); !errors.Is(err, ErrInvalidRouter) {
		t.Fatalf("BindAnthropicMessages error = %v, want ErrInvalidRouter", err)
	}
}

func TestNewRoutedRejectsUnsupportedRequirementsBeforeAdapter(t *testing.T) {
	t.Parallel()

	for name, configure := range map[string]func(*Config[*basetenTestResponse, toolcall.EmptyTools]){
		"suspend tool":      func(c *Config[*basetenTestResponse, toolcall.EmptyTools]) { c.SuspendToolName = "ask_friend" },
		"suspend on submit": func(c *Config[*basetenTestResponse, toolcall.EmptyTools]) { c.SuspendOnSubmit = true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			selection := modelrouter.Selection{Provider: "test-provider", LogicalModel: "test/model"}
			route := routedTestRoute(selection, modelrouter.ProtocolOpenAIChatCompletions, "deployment-42")
			route.Capabilities.SuspendResume = false
			routes := mustRouteRegistry(t, route)

			adapterCalls := 0
			adapters, err := NewOpenAIChatCompletionsAdapterRegistry(OpenAIChatCompletionsRegistration{
				Provider: selection.Provider,
				Adapter: func(context.Context, modelrouter.Plan) (OpenAIChatCompletionsBinding, error) {
					adapterCalls++
					return OpenAIChatCompletionsBinding{}, errors.New("must not be called")
				},
			})
			if err != nil {
				t.Fatalf("NewOpenAIChatCompletionsAdapterRegistry: %v", err)
			}
			router := mustRouter(t, routes, AdapterRegistries{OpenAIChatCompletions: adapters})
			config := routedTestConfig(t)
			configure(&config)

			_, err = NewRouted[*testRequest](t.Context(), router, selection, config)
			if !errors.Is(err, modelrouter.ErrUnsupportedCapability) {
				t.Fatalf("NewRouted error = %v, want ErrUnsupportedCapability", err)
			}
			if adapterCalls != 0 {
				t.Fatalf("adapter calls = %d, want 0", adapterCalls)
			}
		})
	}
}

func TestNewRoutedMaximumOutputTokensAreRequestedOnlyWhenConfigured(t *testing.T) {
	t.Parallel()

	selection := modelrouter.Selection{Provider: "test-provider", LogicalModel: "test/model"}
	route := routedTestRoute(selection, modelrouter.ProtocolOpenAIChatCompletions, "deployment-42")
	route.Capabilities.MaximumOutputTokens = false
	routes := mustRouteRegistry(t, route)
	adapterCalls := 0
	adapters, err := NewOpenAIChatCompletionsAdapterRegistry(OpenAIChatCompletionsRegistration{
		Provider: selection.Provider,
		Adapter: func(_ context.Context, plan modelrouter.Plan) (OpenAIChatCompletionsBinding, error) {
			adapterCalls++
			return NewOpenAIChatCompletionsBinding(plan, openai.Client{}, "max_tokens", nil)
		},
	})
	if err != nil {
		t.Fatalf("NewOpenAIChatCompletionsAdapterRegistry: %v", err)
	}
	router := mustRouter(t, routes, AdapterRegistries{OpenAIChatCompletions: adapters})

	if _, err := NewRouted[*testRequest](t.Context(), router, selection, routedTestConfig(t)); err != nil {
		t.Fatalf("NewRouted with protocol default: %v", err)
	}
	if adapterCalls != 1 {
		t.Fatalf("adapter calls after default construction = %d, want 1", adapterCalls)
	}

	config := routedTestConfig(t)
	config.MaxTokens = 4096
	_, err = NewRouted[*testRequest](t.Context(), router, selection, config)
	if !errors.Is(err, modelrouter.ErrUnsupportedCapability) {
		t.Fatalf("NewRouted with explicit max tokens error = %v, want ErrUnsupportedCapability", err)
	}
	if adapterCalls != 1 {
		t.Fatalf("adapter calls after unsupported max tokens = %d, want unchanged 1", adapterCalls)
	}
}

func TestNewRoutedPreservesCapabilityErrorPrecedence(t *testing.T) {
	t.Parallel()

	selection := modelrouter.Selection{Provider: "selected-provider", LogicalModel: "gemini-2.5-flash"}
	route := routedTestRoute(selection, modelrouter.ProtocolGoogleGenAI, "provider-deployment-42")
	route.Capabilities.MaximumOutputTokens = false
	adapterCalls := 0
	adapters, err := NewGoogleGenAIAdapterRegistry(GoogleGenAIRegistration{
		Provider: selection.Provider,
		Adapter: func(context.Context, modelrouter.Plan) (GoogleGenAIBinding, error) {
			adapterCalls++
			return GoogleGenAIBinding{}, errors.New("must not be called")
		},
	})
	if err != nil {
		t.Fatalf("NewGoogleGenAIAdapterRegistry: %v", err)
	}
	config := routedTestConfig(t)
	config.MaxTokens = 65537 // Also exceeds the Google limit for this model.
	_, err = NewRouted[*testRequest](t.Context(), mustRouter(t, mustRouteRegistry(t, route), AdapterRegistries{GoogleGenAI: adapters}), selection, config)
	if !errors.Is(err, modelrouter.ErrUnsupportedCapability) {
		t.Fatalf("NewRouted error = %v, want capability error before protocol-limit error", err)
	}
	if adapterCalls != 0 {
		t.Fatalf("adapter calls = %d, want 0", adapterCalls)
	}
}

// TestRoutedGoogleMaxTokensLimit checks that the routed Google output cap
// follows the logical model: 65,536 by default, and the registry's
// long-decode limit for Gemini 4.
func TestRoutedGoogleMaxTokensLimit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		model     string
		maxTokens int64
		wantErr   bool
	}{
		{name: "gemini 3.8 at the cap", model: "gemini-3.8-flash", maxTokens: 65536},
		{name: "gemini 3.8 above the cap", model: "gemini-3.8-flash", maxTokens: 65537, wantErr: true},
		{name: "gemini 4 long decode", model: "gemini-4-argon", maxTokens: 1048576},
		{name: "gemini 4 above its limit", model: "gemini-4-argon", maxTokens: 1048577, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			config := routedTestConfig(t)
			config.MaxTokens = tt.maxTokens
			err := validateRoutedConfigForProtocol(modelrouter.ProtocolGoogleGenAI, tt.model, config)
			if gotErr := err != nil; gotErr != tt.wantErr {
				t.Errorf("validateRoutedConfigForProtocol(%q, MaxTokens=%d): got err = %v, want error = %v", tt.model, tt.maxTokens, err, tt.wantErr)
			}
		})
	}
}

func TestRequirementsForConfig(t *testing.T) {
	t.Parallel()

	base := modelrouter.Requirements{ToolCalling: true, TerminalSubmission: true}
	tests := []struct {
		name     string
		protocol modelrouter.Protocol
		mutate   func(*Config[*basetenTestResponse, toolcall.EmptyTools])
		want     modelrouter.Requirements
	}{
		{name: "defaults do not request optional capabilities", protocol: modelrouter.ProtocolGoogleGenAI, want: base},
		{
			name:     "effort",
			protocol: modelrouter.ProtocolGoogleGenAI,
			mutate:   func(config *Config[*basetenTestResponse, toolcall.EmptyTools]) { config.Effort = effort.High },
			want:     modelrouter.Requirements{ToolCalling: true, TerminalSubmission: true, Effort: effort.High},
		},
		{
			name:     "thinking budget",
			protocol: modelrouter.ProtocolGoogleGenAI,
			mutate:   func(config *Config[*basetenTestResponse, toolcall.EmptyTools]) { config.ThinkingBudget = 2048 },
			want:     modelrouter.Requirements{ToolCalling: true, TerminalSubmission: true, ExplicitThinkingBudget: true},
		},
		{
			name:     "Anthropic suffix requests cache boundary",
			protocol: modelrouter.ProtocolAnthropicMessages,
			mutate: func(config *Config[*basetenTestResponse, toolcall.EmptyTools]) {
				config.UserPromptSuffix = config.UserPrompt
			},
			want: modelrouter.Requirements{ToolCalling: true, TerminalSubmission: true, PromptCaching: true},
		},
		{
			name:     "Google suffix remains concatenation only",
			protocol: modelrouter.ProtocolGoogleGenAI,
			mutate: func(config *Config[*basetenTestResponse, toolcall.EmptyTools]) {
				config.UserPromptSuffix = config.UserPrompt
			},
			want: base,
		},
		{
			name:     "OpenAI suffix remains concatenation only",
			protocol: modelrouter.ProtocolOpenAIChatCompletions,
			mutate: func(config *Config[*basetenTestResponse, toolcall.EmptyTools]) {
				config.UserPromptSuffix = config.UserPrompt
			},
			want: base,
		},
		{
			name:     "maximum output tokens",
			protocol: modelrouter.ProtocolOpenAIChatCompletions,
			mutate:   func(config *Config[*basetenTestResponse, toolcall.EmptyTools]) { config.MaxTokens = 4096 },
			want:     modelrouter.Requirements{ToolCalling: true, TerminalSubmission: true, MaximumOutputTokens: true},
		},
		{
			name:     "refusal recovery",
			protocol: modelrouter.ProtocolAnthropicMessages,
			mutate: func(config *Config[*basetenTestResponse, toolcall.EmptyTools]) {
				config.RefusalNudgeMaxRetries = 2
			},
			want: modelrouter.Requirements{ToolCalling: true, TerminalSubmission: true, RefusalRecovery: true},
		},
		{
			name:     "refusal fallback",
			protocol: modelrouter.ProtocolAnthropicMessages,
			mutate: func(config *Config[*basetenTestResponse, toolcall.EmptyTools]) {
				config.RefusalFallbackModel = "claude-opus-5-5"
			},
			want: modelrouter.Requirements{ToolCalling: true, TerminalSubmission: true, RefusalRecovery: true},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			config := routedTestConfig(t)
			if tc.mutate != nil {
				tc.mutate(&config)
			}
			got := requirementsForConfig(tc.protocol, config)
			if got != tc.want {
				t.Errorf("requirementsForConfig = %+v, want %+v", got, tc.want)
			}
			if got.SamplingParameters {
				t.Error("requirementsForConfig unexpectedly requested caller sampling parameters")
			}
		})
	}
}

func TestNewRoutedInvokesExactlyOneAdapterWithoutFallback(t *testing.T) {
	t.Parallel()

	const (
		selectedProvider modelrouter.Provider = "selected-provider"
		fallbackProvider modelrouter.Provider = "fallback-provider"
	)
	selection := modelrouter.Selection{Provider: selectedProvider, LogicalModel: "test/model"}
	routes := mustRouteRegistry(t, routedTestRoute(selection, modelrouter.ProtocolOpenAIChatCompletions, "selected-deployment"))
	wantErr := errors.New("selected adapter authentication failed")
	selectedCalls, fallbackCalls, googleCalls := 0, 0, 0
	openAIAdapters, err := NewOpenAIChatCompletionsAdapterRegistry(
		OpenAIChatCompletionsRegistration{
			Provider: selectedProvider,
			Adapter: func(context.Context, modelrouter.Plan) (OpenAIChatCompletionsBinding, error) {
				selectedCalls++
				return OpenAIChatCompletionsBinding{}, wantErr
			},
		},
		OpenAIChatCompletionsRegistration{
			Provider: fallbackProvider,
			Adapter: func(context.Context, modelrouter.Plan) (OpenAIChatCompletionsBinding, error) {
				fallbackCalls++
				return OpenAIChatCompletionsBinding{}, nil
			},
		},
	)
	if err != nil {
		t.Fatalf("NewOpenAIChatCompletionsAdapterRegistry: %v", err)
	}
	googleAdapters, err := NewGoogleGenAIAdapterRegistry(GoogleGenAIRegistration{
		Provider: selectedProvider,
		Adapter: func(context.Context, modelrouter.Plan) (GoogleGenAIBinding, error) {
			googleCalls++
			return GoogleGenAIBinding{}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewGoogleGenAIAdapterRegistry: %v", err)
	}
	router := mustRouter(t, routes, AdapterRegistries{
		GoogleGenAI:           googleAdapters,
		OpenAIChatCompletions: openAIAdapters,
	})

	_, err = NewRouted[*testRequest](t.Context(), router, selection, routedTestConfig(t))
	if !errors.Is(err, wantErr) {
		t.Fatalf("NewRouted error = %v, want selected adapter error", err)
	}
	if selectedCalls != 1 || fallbackCalls != 0 || googleCalls != 0 {
		t.Fatalf("adapter calls = selected:%d fallback:%d google:%d, want 1,0,0", selectedCalls, fallbackCalls, googleCalls)
	}
}

func TestNewRoutedSupportsExtensionProviderWithoutRouterChanges(t *testing.T) {
	t.Parallel()

	const provider modelrouter.Provider = "test-provider"
	selection := modelrouter.Selection{Provider: provider, LogicalModel: "test/model"}
	routes := mustRouteRegistry(t, routedTestRoute(selection, modelrouter.ProtocolOpenAIChatCompletions, "opaque-deployment-id"))
	adapterCalls := 0
	adapters, err := NewOpenAIChatCompletionsAdapterRegistry(OpenAIChatCompletionsRegistration{
		Provider: provider,
		Adapter: func(_ context.Context, plan modelrouter.Plan) (OpenAIChatCompletionsBinding, error) {
			adapterCalls++
			return NewOpenAIChatCompletionsBinding(plan, openai.Client{}, "max_tokens", map[string]string{"provider": "test"})
		},
	})
	if err != nil {
		t.Fatalf("NewOpenAIChatCompletionsAdapterRegistry: %v", err)
	}
	router := mustRouter(t, routes, AdapterRegistries{OpenAIChatCompletions: adapters})

	agent, err := NewRouted[*testRequest](t.Context(), router, selection, routedTestConfig(t))
	if err != nil {
		t.Fatalf("NewRouted: %v", err)
	}
	if agent == nil {
		t.Fatal("NewRouted returned a nil agent")
	}
	if adapterCalls != 1 {
		t.Fatalf("adapter calls = %d, want 1", adapterCalls)
	}
}

func TestNewRoutedRejectsAdapterPlanSubstitution(t *testing.T) {
	t.Parallel()

	const provider modelrouter.Provider = "test-provider"
	selected := modelrouter.Selection{Provider: provider, LogicalModel: "test/model"}
	substitute := modelrouter.Selection{Provider: provider, LogicalModel: "other/model"}
	routes := mustRouteRegistry(t,
		routedTestRoute(selected, modelrouter.ProtocolOpenAIChatCompletions, "selected-deployment"),
		routedTestRoute(substitute, modelrouter.ProtocolOpenAIChatCompletions, "other-deployment"),
	)
	substitutePlan, err := routes.Resolve(substitute)
	if err != nil {
		t.Fatalf("Resolve substitute: %v", err)
	}
	adapters, err := NewOpenAIChatCompletionsAdapterRegistry(OpenAIChatCompletionsRegistration{
		Provider: provider,
		Adapter: func(context.Context, modelrouter.Plan) (OpenAIChatCompletionsBinding, error) {
			return NewOpenAIChatCompletionsBinding(substitutePlan, openai.Client{}, "max_tokens", nil)
		},
	})
	if err != nil {
		t.Fatalf("NewOpenAIChatCompletionsAdapterRegistry: %v", err)
	}
	router := mustRouter(t, routes, AdapterRegistries{OpenAIChatCompletions: adapters})

	_, err = NewRouted[*testRequest](t.Context(), router, selected, routedTestConfig(t))
	if !errors.Is(err, ErrInvalidBinding) {
		t.Fatalf("NewRouted error = %v, want ErrInvalidBinding", err)
	}
	if !strings.Contains(err.Error(), "substituted") {
		t.Errorf("NewRouted error = %q, want substitution detail", err)
	}
}

func TestVertexRoutesCoverAllControlledProtocols(t *testing.T) {
	t.Parallel()

	routes := []modelrouter.Route{
		routedTestRoute(
			modelrouter.Selection{Provider: modelrouter.ProviderVertexAI, LogicalModel: "gemini-3-flash-preview"},
			modelrouter.ProtocolGoogleGenAI,
			"publishers/google/models/gemini-3-flash-preview",
		),
		routedTestRoute(
			modelrouter.Selection{Provider: modelrouter.ProviderVertexAI, LogicalModel: "claude-sonnet-5"},
			modelrouter.ProtocolAnthropicMessages,
			"publishers/anthropic/models/claude-sonnet-5@20260801",
		),
		routedTestRoute(
			modelrouter.Selection{Provider: modelrouter.ProviderVertexAI, LogicalModel: "google/gemini-3-flash-preview"},
			modelrouter.ProtocolOpenAIChatCompletions,
			"google/gemini-3-flash-preview",
		),
	}
	routeRegistry := mustRouteRegistry(t, routes...)

	googleCalls := 0
	const googleRequestTimeout = 2 * time.Minute
	googleAdapter, err := newVertexGoogleGenAIAdapterWithRequestTimeout("test-project", "us-central1", googleRequestTimeout, func(_ context.Context, config *genai.ClientConfig) (*genai.Client, error) {
		googleCalls++
		if config.Project != "test-project" || config.Location != "us-central1" || config.Backend != genai.BackendVertexAI {
			t.Errorf("Google client config = %+v", config)
		}
		if config.HTTPOptions.Timeout == nil || *config.HTTPOptions.Timeout != googleRequestTimeout {
			t.Errorf("Google client request timeout = %v, want %s", config.HTTPOptions.Timeout, googleRequestTimeout)
		}
		return &genai.Client{}, nil
	}, nil)
	if err != nil {
		t.Fatalf("newVertexGoogleGenAIAdapter: %v", err)
	}
	googleAdapters, err := NewGoogleGenAIAdapterRegistry(GoogleGenAIRegistration{Provider: modelrouter.ProviderVertexAI, Adapter: googleAdapter})
	if err != nil {
		t.Fatalf("NewGoogleGenAIAdapterRegistry: %v", err)
	}

	claudeCalls := 0
	claudeAdapter, err := newVertexAnthropicMessagesAdapter("test-project", "us-central1", func(_ context.Context, projectID, region string) (anthropic.MessageService, error) {
		claudeCalls++
		if projectID != "test-project" || region != "us-central1" {
			t.Errorf("Anthropic factory project/region = %q/%q", projectID, region)
		}
		return anthropic.NewMessageService(), nil
	})
	if err != nil {
		t.Fatalf("newVertexAnthropicMessagesAdapter: %v", err)
	}
	claudeAdapters, err := NewAnthropicMessagesAdapterRegistry(AnthropicMessagesRegistration{Provider: modelrouter.ProviderVertexAI, Adapter: claudeAdapter})
	if err != nil {
		t.Fatalf("NewAnthropicMessagesAdapterRegistry: %v", err)
	}

	openAICalls := 0
	openAIAdapter, err := newVertexOpenAIChatCompletionsAdapter("test-project", "global", func(_ context.Context, scopes ...string) (oauth2.TokenSource, error) {
		openAICalls++
		if len(scopes) != 1 || scopes[0] != vertexCloudPlatformScope {
			t.Errorf("token scopes = %v", scopes)
		}
		return oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}), nil
	})
	if err != nil {
		t.Fatalf("newVertexOpenAIChatCompletionsAdapter: %v", err)
	}
	openAIAdapters, err := NewOpenAIChatCompletionsAdapterRegistry(OpenAIChatCompletionsRegistration{Provider: modelrouter.ProviderVertexAI, Adapter: openAIAdapter})
	if err != nil {
		t.Fatalf("NewOpenAIChatCompletionsAdapterRegistry: %v", err)
	}

	router := mustRouter(t, routeRegistry, AdapterRegistries{
		GoogleGenAI:           googleAdapters,
		AnthropicMessages:     claudeAdapters,
		OpenAIChatCompletions: openAIAdapters,
	})
	for _, route := range routes {
		agent, err := NewRouted[*testRequest](t.Context(), router, route.Selection, routedTestConfig(t))
		if err != nil {
			t.Errorf("NewRouted(%s): %v", route.Protocol, err)
			continue
		}
		if agent == nil {
			t.Errorf("NewRouted(%s) returned nil agent", route.Protocol)
		}
	}
	if googleCalls != 1 || claudeCalls != 1 || openAICalls != 1 {
		t.Errorf("Vertex adapter calls = Google:%d Claude:%d OpenAI:%d, want 1 each", googleCalls, claudeCalls, openAICalls)
	}
}

func TestVertexGoogleGenAIRequestTimeoutMustBePositive(t *testing.T) {
	t.Parallel()
	for _, timeout := range []time.Duration{0, -time.Second} {
		if _, err := NewVertexGoogleGenAIAdapterWithRequestTimeout("test-project", "us-central1", timeout); !errors.Is(err, ErrInvalidAdapter) {
			t.Errorf("NewVertexGoogleGenAIAdapterWithRequestTimeout(timeout=%s) error = %v, want ErrInvalidAdapter", timeout, err)
		}
	}
}

func TestVertexAnthropicMessagesAdapterReturnsCredentialErrors(t *testing.T) {
	t.Parallel()

	route := routedTestRoute(
		modelrouter.Selection{Provider: modelrouter.ProviderVertexAI, LogicalModel: "claude-sonnet-5"},
		modelrouter.ProtocolAnthropicMessages,
		"publishers/anthropic/models/claude-sonnet-5@20260801",
	)
	plan, err := mustRouteRegistry(t, route).Resolve(route.Selection)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	want := errors.New("ADC unavailable")
	adapter, err := newVertexAnthropicMessagesAdapter("test-project", "us-central1", func(context.Context, string, string) (anthropic.MessageService, error) {
		return anthropic.MessageService{}, want
	})
	if err != nil {
		t.Fatalf("newVertexAnthropicMessagesAdapter: %v", err)
	}
	if _, err := adapter(t.Context(), plan); !errors.Is(err, want) {
		t.Fatalf("adapter error = %v, want errors.Is(_, %v)", err, want)
	}
}

func TestVertexAnthropicMessageServiceConvertsSDKConstructorPanic(t *testing.T) {
	t.Parallel()

	want := errors.New("Google transport setup failed")
	_, err := newVertexAnthropicMessageService(
		t.Context(),
		"test-project",
		"us-central1",
		&google.Credentials{TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"})},
		func(context.Context, string, string, *google.Credentials) sdkoption.RequestOption {
			panic(want)
		},
	)
	if !errors.Is(err, want) {
		t.Fatalf("newVertexAnthropicMessageService() error = %v, want errors.Is(_, %v)", err, want)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = newVertexAnthropicMessageService(
		ctx,
		"test-project",
		"us-central1",
		&google.Credentials{TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"})},
		func(context.Context, string, string, *google.Credentials) sdkoption.RequestOption {
			panic(want)
		},
	)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("newVertexAnthropicMessageService() error = %v, want context.Canceled", err)
	}
}

func TestVertexGoogleGenAIRequestTimeoutEnablesDeadlineRetries(t *testing.T) {
	t.Parallel()

	route := routedTestRoute(
		modelrouter.Selection{Provider: modelrouter.ProviderVertexAI, LogicalModel: "gemini-3-flash-preview"},
		modelrouter.ProtocolGoogleGenAI,
		"publishers/google/models/gemini-3-flash-preview",
	)
	plan, err := mustRouteRegistry(t, route).Resolve(route.Selection)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	adapter, err := newVertexGoogleGenAIAdapterWithRequestTimeout("test-project", "us-central1", 2*time.Minute, func(context.Context, *genai.ClientConfig) (*genai.Client, error) {
		return &genai.Client{}, nil
	}, nil)
	if err != nil {
		t.Fatalf("newVertexGoogleGenAIAdapterWithRequestTimeout: %v", err)
	}
	binding, err := adapter(t.Context(), plan)
	if err != nil {
		t.Fatalf("adapter: %v", err)
	}
	if !binding.retryRequestTimeouts {
		t.Error("binding retryRequestTimeouts = false, want true for timeout-configured adapter")
	}
}

// TestVertexGoogleGenAIAdapterBoundsLongDecodeRequests checks that a
// long-decode route gets a per-request timeout and deadline retries when the
// adapter sets none, and that an explicit timeout or another route keeps its
// own behavior.
func TestVertexGoogleGenAIAdapterBoundsLongDecodeRequests(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		logicalModel   string
		requestTimeout time.Duration
		want           time.Duration
	}{
		{name: "long-decode route without a timeout", logicalModel: "gemini-4-argon", want: longDecodeRequestTimeout},
		{name: "long-decode route with an explicit timeout", logicalModel: "gemini-4-argon", requestTimeout: 2 * time.Minute, want: 2 * time.Minute},
		{name: "other route without a timeout", logicalModel: "gemini-3-flash-preview"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			route := routedTestRoute(
				modelrouter.Selection{Provider: modelrouter.ProviderVertexAI, LogicalModel: tc.logicalModel},
				modelrouter.ProtocolGoogleGenAI,
				"publishers/google/models/"+tc.logicalModel,
			)
			plan, err := mustRouteRegistry(t, route).Resolve(route.Selection)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			var got *genai.ClientConfig
			adapter, err := newVertexGoogleGenAIAdapterWithRequestTimeout("test-project", "us-central1", tc.requestTimeout, func(_ context.Context, config *genai.ClientConfig) (*genai.Client, error) {
				got = config
				return &genai.Client{}, nil
			}, nil)
			if err != nil {
				t.Fatalf("newVertexGoogleGenAIAdapterWithRequestTimeout: %v", err)
			}
			binding, err := adapter(t.Context(), plan)
			if err != nil {
				t.Fatalf("adapter: %v", err)
			}
			var timeout time.Duration
			if got.HTTPOptions.Timeout != nil {
				timeout = *got.HTTPOptions.Timeout
			}
			if timeout != tc.want {
				t.Errorf("request timeout: got = %s, want = %s", timeout, tc.want)
			}
			if got, want := binding.retryRequestTimeouts, tc.want > 0; got != want {
				t.Errorf("retryRequestTimeouts: got = %v, want = %v", got, want)
			}
		})
	}
}

func TestValidateVertexPlanRejectsMisattributionBeforeClientConstruction(t *testing.T) {
	t.Parallel()

	protocols := []struct {
		protocol modelrouter.Protocol
		logical  string
	}{
		{modelrouter.ProtocolGoogleGenAI, "gemini-3-flash-preview"},
		{modelrouter.ProtocolAnthropicMessages, "claude-sonnet-5"},
		{modelrouter.ProtocolOpenAIChatCompletions, "google/gemini-3-flash-preview"},
	}
	for _, tc := range protocols {
		t.Run(string(tc.protocol), func(t *testing.T) {
			t.Parallel()
			route := routedTestRoute(
				modelrouter.Selection{Provider: modelrouter.ProviderVertexAI, LogicalModel: tc.logical},
				tc.protocol,
				"provider-model",
			)
			route.Attribution = modelrouter.Attribution{ProviderName: "anthropic", LegacySystem: "anthropic"}
			registry := mustRouteRegistry(t, route)
			plan, err := registry.Resolve(route.Selection)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			err = validateVertexPlan(plan, tc.protocol)
			if !errors.Is(err, ErrInvalidBinding) {
				t.Fatalf("validateVertexPlan error = %v, want ErrInvalidBinding", err)
			}
			if !strings.Contains(err.Error(), "gcp.vertex_ai") {
				t.Errorf("validateVertexPlan error = %q, want canonical attribution detail", err)
			}
		})
	}
}

func TestVertexAdapterConfiguration(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		projectID string
		region    string
		wantURL   string
		wantErr   bool
	}{
		{
			name:      "regional endpoint",
			projectID: "test-project",
			region:    "us-central1",
			wantURL:   "https://us-central1-aiplatform.googleapis.com/v1beta1/projects/test-project/locations/us-central1/endpoints/openapi",
		},
		{
			name:      "global endpoint",
			projectID: "test-project",
			region:    "global",
			wantURL:   "https://aiplatform.googleapis.com/v1beta1/projects/test-project/locations/global/endpoints/openapi",
		},
		{name: "empty project", region: "global", wantErr: true},
		{name: "empty region", projectID: "test-project", wantErr: true},
		{name: "project whitespace", projectID: " test-project", region: "global", wantErr: true},
		{name: "region whitespace", projectID: "test-project", region: "global ", wantErr: true},
		{name: "project path injection", projectID: "test-project/locations/other", region: "global", wantErr: true},
		{name: "project query injection", projectID: "test-project?alt=media", region: "global", wantErr: true},
		{name: "region fragment changes authority", projectID: "test-project", region: "attacker.example#", wantErr: true},
		{name: "region userinfo changes authority", projectID: "test-project", region: "us-central1@attacker.example", wantErr: true},
		{name: "region path injection", projectID: "test-project", region: "us-central1/path", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			config, err := newVertexConfig(tc.projectID, tc.region)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidAdapter) {
					t.Fatalf("newVertexConfig error = %v, want ErrInvalidAdapter", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("newVertexConfig: %v", err)
			}
			if got := config.openAIBaseURL(); got != tc.wantURL {
				t.Errorf("openAIBaseURL = %q, want %q", got, tc.wantURL)
			}
		})
	}
}

func TestRoutedAttributionComposesPlanIdentities(t *testing.T) {
	t.Parallel()

	route := routedTestRoute(
		modelrouter.Selection{Provider: modelrouter.ProviderVertexAI, LogicalModel: "claude-sonnet-5"},
		modelrouter.ProtocolAnthropicMessages,
		"opaque-provider-model",
	)
	registry := mustRouteRegistry(t, route)
	plan, err := registry.Resolve(route.Selection)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	want := agenttrace.Attribution{
		ProviderName: "gcp.vertex_ai",
		System:       agenttrace.SystemGoogleVertex,
		LogicalModel: "claude-sonnet-5",
		Protocol:     string(modelrouter.ProtocolAnthropicMessages),
	}
	if got := routedAttribution(plan); got != want {
		t.Errorf("routedAttribution = %+v, want %+v", got, want)
	}
}

func TestAdapterRegistriesRejectInvalidRegistrationsDeterministically(t *testing.T) {
	t.Parallel()

	adapter := OpenAIChatCompletionsAdapter(func(context.Context, modelrouter.Plan) (OpenAIChatCompletionsBinding, error) {
		return OpenAIChatCompletionsBinding{}, nil
	})
	_, err := NewOpenAIChatCompletionsAdapterRegistry(
		OpenAIChatCompletionsRegistration{Provider: "test-provider", Adapter: adapter},
		OpenAIChatCompletionsRegistration{Provider: "test-provider", Adapter: adapter},
	)
	if !errors.Is(err, ErrDuplicateAdapter) {
		t.Fatalf("duplicate registration error = %v, want ErrDuplicateAdapter", err)
	}
	want := `registration 1: duplicate model adapter for provider "test-provider" and protocol "openai-chat-completions" (first registered at registration 0)`
	if err.Error() != want {
		t.Errorf("duplicate registration error = %q, want %q", err, want)
	}

	_, err = NewGoogleGenAIAdapterRegistry(GoogleGenAIRegistration{Provider: "Bad Provider"})
	if !errors.Is(err, ErrInvalidAdapter) {
		t.Errorf("invalid provider error = %v, want ErrInvalidAdapter", err)
	}
	_, err = NewAnthropicMessagesAdapterRegistry(AnthropicMessagesRegistration{Provider: "test-provider"})
	if !errors.Is(err, ErrInvalidAdapter) {
		t.Errorf("nil adapter error = %v, want ErrInvalidAdapter", err)
	}
}

func routedTestConfig(t *testing.T) Config[*basetenTestResponse, toolcall.EmptyTools] {
	t.Helper()
	prompt, err := promptbuilder.NewPrompt("payload")
	if err != nil {
		t.Fatalf("NewPrompt: %v", err)
	}
	return Config[*basetenTestResponse, toolcall.EmptyTools]{
		UserPrompt: prompt,
		Tools:      toolcall.NewEmptyToolsProvider[*basetenTestResponse](),
	}
}

func routedTestRoute(selection modelrouter.Selection, protocol modelrouter.Protocol, providerModelID string) modelrouter.Route {
	attribution := modelrouter.Attribution{ProviderName: string(selection.Provider), LegacySystem: string(selection.Provider)}
	if selection.Provider == modelrouter.ProviderVertexAI {
		attribution = modelrouter.Attribution{ProviderName: "gcp.vertex_ai", LegacySystem: agenttrace.SystemGoogleVertex}
	}
	return modelrouter.Route{
		Selection:       selection,
		Protocol:        protocol,
		ProviderModelID: providerModelID,
		Attribution:     attribution,
		Capabilities: modelrouter.Capabilities{
			ExplicitThinkingBudget: true,
			SamplingParameters:     true,
			PromptCaching:          true,
			ToolCalling:            true,
			TerminalSubmission:     true,
			SuspendResume:          true,
			MaximumOutputTokens:    true,
			RefusalRecovery:        true,
		},
	}
}

func mustRouteRegistry(t *testing.T, routes ...modelrouter.Route) *modelrouter.Registry {
	t.Helper()
	registry, err := modelrouter.NewRegistry(routes...)
	if err != nil {
		t.Fatalf("modelrouter.NewRegistry: %v", err)
	}
	return registry
}

func mustRouter(t *testing.T, routes *modelrouter.Registry, adapters AdapterRegistries) *Router {
	t.Helper()
	router, err := NewRouter(routes, adapters)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	return router
}
