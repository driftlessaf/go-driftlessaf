/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metaagent

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"

	"chainguard.dev/driftlessaf/agents/anthropicauth"
	"chainguard.dev/driftlessaf/agents/awsauth"
	"chainguard.dev/driftlessaf/agents/internal/bedrockruntime"
	"chainguard.dev/driftlessaf/agents/modelrouter"
	"chainguard.dev/driftlessaf/agents/openaiauth"
)

// BackendOption extends a provider backend with an explicitly configured
// protocol adapter. The serving provider still owns credentials and transport.
type BackendOption func(*backendOptions)

type backendOptions struct {
	systemOne                  SystemOneAdapter
	serviceTier                ServiceTier
	vertexFlex                 bool
	vertexFlexStandardFallback bool
	err                        error

	openAIFlexStandardFallback bool
	openAICompletionWindow     OpenAICompletionWindow
}

// WithServiceTier makes a backend serve every target it resolves on tier.
// Resolving a target whose provider, protocol, and model the tier does not
// serve fails with ErrUnsupportedServiceTier, so a misconfigured target fails
// at startup rather than silently running on another tier. The router a tier
// backend returns resolves only the routes its tier serves. Standard serves
// every route. Flex serves Vertex AI on the Google Gen AI protocol for the
// provider model IDs Google lists as supporting Flex PayGo, such as
// gemini-3.8-flash; it calls the global endpoint whatever region the target
// names, bills less than standard, and responds more slowly and throttles more
// often, so callers must tolerate latency of minutes. On Bedrock, Flex serves
// the OpenAI Chat Completions and Responses protocols for the models Bedrock
// lists as supporting it, such as amazon.ergo-1.0, and the request carries
// service_tier. Bedrock Flex matches those model IDs only, so a target that
// names an application inference profile ARN instead fails as unsupported.
// An OpenAI backend serves Flex for the models OpenAI lists, and
// ServiceTierDeferred as background requests (see
// WithOpenAICompletionWindow). No other tier serves a route. Register a
// backend for each tier under its own name, and select it with
// TargetConfig.Backend.
func WithServiceTier(tier ServiceTier) BackendOption {
	return func(options *backendOptions) {
		if err := tier.Validate(); err != nil {
			options.err = err
			return
		}
		options.serviceTier = tier
	}
}

// WithVertexFlex makes a Vertex backend request Vertex AI Flex PayGo for its
// Google Gen AI (Gemini) routes. Unlike WithServiceTier(ServiceTierFlex), the
// other protocols keep the target's region and run on standard. Flex serves
// only the global endpoint: Gemini routes use it whatever region the target
// names. Without this option every call is unchanged. Other backends reject
// it, as does combining it with WithServiceTier. Constructing an agent for a
// Gemini route whose provider model ID Flex does not serve, such as a Gemini 4
// model, fails with ErrInvalidBinding. Prefer WithServiceTier, which rejects
// such a target when it is resolved.
func WithVertexFlex() BackendOption {
	return func(options *backendOptions) { options.vertexFlex = true }
}

// WithVertexFlexStandardFallback makes a Flex backend's Gemini 1 through 3
// calls fall back to Standard PayGo once when Flex rejects them for capacity
// (HTTP 429, RESOURCE_EXHAUSTED) after the executor's retries, rather than
// requeueing the work. Calls to any other model never fall back. The Standard attempt carries the same conversation within the
// run's remaining deadline and bills at the Standard rate. Like Flex, it is
// sent as a shared request, so it never draws on Provisioned Throughput. The
// turn's errors record the Flex rejection. Other errors never fall back. It requires
// WithVertexFlex or WithServiceTier(ServiceTierFlex), and other backends
// reject it.
func WithVertexFlexStandardFallback() BackendOption {
	return func(options *backendOptions) { options.vertexFlexStandardFallback = true }
}

// WithSystemOneAdapter adds typed-question serving to a Vertex or Bedrock
// backend when that provider offers a System One model.
func WithSystemOneAdapter(adapter SystemOneAdapter) BackendOption {
	return func(options *backendOptions) {
		if adapter == nil {
			options.err = errors.New("system one adapter is nil")
			return
		}
		options.systemOne = adapter
	}
}

func configuredBackendOptions(options []BackendOption) backendOptions {
	var configured backendOptions
	for _, option := range options {
		if option == nil {
			configured.err = errors.New("backend option is nil")
			continue
		}
		option(&configured)
	}
	if configured.vertexFlex && configured.serviceTier != "" {
		configured.err = errors.New("vertex flex and a service tier are exclusive")
	}
	if configured.err == nil {
		switch {
		case (configured.serviceTier == ServiceTierDeferred) != (configured.openAICompletionWindow != ""):
			configured.err = errors.New("the deferred service tier and WithOpenAICompletionWindow require each other")
		case configured.openAIFlexStandardFallback && configured.serviceTier != ServiceTierFlex:
			configured.err = errors.New("WithOpenAIFlexStandardFallback requires WithServiceTier(ServiceTierFlex)")
		}
	}
	return configured
}

// Backend is an immutable registration for one provider account. Create
// it with VertexBackend, BedrockBackend, AnthropicBackend, OpenAIBackend, or
// NewAdapterBackend.
// Its zero value is invalid. Names default to the provider name; distinct names
// isolate accounts. Factories capture configuration, never route selection.
type Backend struct {
	name        string
	provider    modelrouter.Provider
	serviceTier ServiceTier
	region      func(string) string
	build       func(string, []modelrouter.Route) (*Router, error)
}

// VertexBackend captures one Vertex project. Every target must supply a region.
// Construction and target resolution do not discover credentials.
func VertexBackend(name string, cfg VertexConfig, options ...BackendOption) Backend {
	configured := configuredBackendOptions(options)
	return Backend{
		name: name, provider: modelrouter.ProviderVertexAI, serviceTier: configured.serviceTier,
		region: func(region string) string { return region },
		build: func(region string, routes []modelrouter.Route) (*Router, error) {
			if configured.err != nil {
				return nil, configured.err
			}
			if err := configured.rejectOpenAIOptions(); err != nil {
				return nil, err
			}
			flex := configured.vertexFlex || configured.serviceTier == ServiceTierFlex
			if configured.vertexFlexStandardFallback && !flex {
				return nil, errors.New("vertex flex standard fallback requires WithVertexFlex or WithServiceTier(ServiceTierFlex)")
			}
			return newVertexRouter(cfg.ProjectID, region, configured.systemOne, vertexFlexMode{
				enabled:          flex,
				standardFallback: configured.vertexFlexStandardFallback,
			}, routes...)
		},
	}
}

// BedrockBackend captures one AWS credential configuration and default region.
// A target's region overrides cfg.Region. Credentials remain lazy.
func BedrockBackend(name string, cfg awsauth.Config, options ...BackendOption) Backend {
	return bedrockBackend(name, cfg, bedrockruntime.New, options...)
}

func bedrockBackend(name string, cfg awsauth.Config, newTransport bedrockRuntimeFactory, options ...BackendOption) Backend {
	configured := configuredBackendOptions(options)
	return Backend{
		name: name, provider: modelrouter.ProviderAWSBedrock, serviceTier: configured.serviceTier,
		region: func(region string) string { return cmp.Or(region, cfg.Region) },
		build: func(region string, routes []modelrouter.Route) (*Router, error) {
			if configured.err != nil {
				return nil, configured.err
			}
			if configured.vertexFlex || configured.vertexFlexStandardFallback {
				return nil, errors.New("vertex flex requires a Vertex backend")
			}
			if err := configured.rejectOpenAIOptions(); err != nil {
				return nil, err
			}
			selected := cfg
			selected.Region = region
			return newBedrockRuntimeRouter(selected, configured.systemOne, configured.serviceTier, newTransport, routes...)
		},
	}
}

// AnthropicBackend captures direct Anthropic authentication configuration.
// Target regions are ignored, and credentials are discovered only on binding.
func AnthropicBackend(name string, cfg anthropicauth.Config) Backend {
	backend := NewAdapterBackend(name, modelrouter.ProviderAnthropic, func(string) (AdapterRegistrations, error) {
		adapter, err := NewAnthropicDirectMessagesAdapter(cfg)
		if err != nil {
			return AdapterRegistrations{}, err
		}
		return AdapterRegistrations{AnthropicMessages: []AnthropicMessagesRegistration{{Provider: modelrouter.ProviderAnthropic, Adapter: adapter}}}, nil
	})
	backend.region = func(string) string { return "" }
	return backend
}

// OpenAIBackend captures OpenAI first-party workload identity configuration
// for the Responses protocol. Target regions are ignored, and credentials are
// discovered only on the first request. WithServiceTier selects Flex or
// ServiceTierDeferred, the latter with WithOpenAICompletionWindow.
func OpenAIBackend(name string, cfg openaiauth.Config, options ...BackendOption) Backend {
	return openAIBackend(name, cfg, http.DefaultTransport, options...)
}

// openAIBackend is OpenAIBackend over transport, so tests can serve the API.
func openAIBackend(name string, cfg openaiauth.Config, transport http.RoundTripper, options ...BackendOption) Backend {
	configured := configuredBackendOptions(options)
	backend := NewAdapterBackend(name, modelrouter.ProviderOpenAI, func(string) (AdapterRegistrations, error) {
		serving, err := configured.openAIServing()
		if err != nil {
			return AdapterRegistrations{}, err
		}
		adapter, err := newOpenAIDirectResponsesAdapter(cfg, transport, serving)
		if err != nil {
			return AdapterRegistrations{}, err
		}
		return AdapterRegistrations{OpenAIResponses: []OpenAIResponsesRegistration{{Provider: modelrouter.ProviderOpenAI, Adapter: adapter}}}, nil
	})
	backend.region = func(string) string { return "" }
	backend.serviceTier = configured.serviceTier
	return backend
}

// NewAdapterBackend captures a factory for typed provider adapters. It does not
// invoke the factory until a declared target is resolved. The target region is
// passed unchanged and forms part of the router cache key, including when empty.
//
// The factory must return configuration-only adapters without loading credentials
// or making requests; credentials belong in adapter binding after validation.
// It must capture immutable configuration and return only the specified provider's
// registrations. Adapters must be safe for concurrent binding. Failed factory
// calls are not cached. Each Runtime serializes factory calls; a registration
// reused across runtimes must also support concurrent factory calls.
func NewAdapterBackend(name string, provider modelrouter.Provider, factory func(string) (AdapterRegistrations, error)) Backend {
	backend := Backend{name: name, provider: provider, region: func(region string) string { return region }}
	if factory == nil {
		return backend
	}
	backend.build = func(region string, routes []modelrouter.Route) (*Router, error) {
		registrations, err := factory(region)
		if err != nil {
			return nil, err
		}
		// Reject cross-provider registrations before constructing a router. A named
		// backend must not supply another provider's credentials.
		for _, r := range registrations.GoogleGenAI {
			if r.Provider != provider {
				return nil, fmt.Errorf("%w: backend provider mismatch", ErrInvalidRouter)
			}
		}
		for _, r := range registrations.AnthropicMessages {
			if r.Provider != provider {
				return nil, fmt.Errorf("%w: backend provider mismatch", ErrInvalidRouter)
			}
		}
		for _, r := range registrations.OpenAIChatCompletions {
			if r.Provider != provider {
				return nil, fmt.Errorf("%w: backend provider mismatch", ErrInvalidRouter)
			}
		}
		for _, r := range registrations.OpenAIResponses {
			if r.Provider != provider {
				return nil, fmt.Errorf("%w: backend provider mismatch", ErrInvalidRouter)
			}
		}
		for _, r := range registrations.SystemOne {
			if r.Provider != provider {
				return nil, fmt.Errorf("%w: backend provider mismatch", ErrInvalidRouter)
			}
		}
		registry, err := modelrouter.NewRegistry(routes...)
		if err != nil {
			return nil, err
		}
		return NewRouterWithAdapters(registry, registrations)
	}
	return backend
}
