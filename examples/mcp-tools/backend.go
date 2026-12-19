/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcptools

import (
	"cmp"
	"fmt"
	"strings"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/anthropicauth"
	"chainguard.dev/driftlessaf/agents/awsauth"
	"chainguard.dev/driftlessaf/agents/metaagent"
	"chainguard.dev/driftlessaf/agents/model"
	"chainguard.dev/driftlessaf/agents/modelrouter"
	"chainguard.dev/driftlessaf/agents/openaiauth"
)

// BackendConfig selects the provider and model the agent runs on. Each
// provider reads only its own fields. None of them is an API key: each
// provider gets its credentials from its own credential chain, such as
// Application Default Credentials or an AWS SSO profile.
//
// The zero value with a Vertex project runs gemini-4-hydrogen on Vertex AI in
// region global.
type BackendConfig struct {
	// Provider is vertex (the default), anthropic, bedrock or openai.
	Provider modelrouter.Provider
	// Model is the model ID. Its family, Gemini, Claude or OpenAI-compatible,
	// selects the protocol. It defaults to gemini-4-hydrogen on Vertex AI, and
	// is required on the other providers. Vertex AI takes an OpenAI-compatible
	// model only by publisher/model ID, such as google/gemini-3.5-flash-lite.
	// Amazon Bedrock and the OpenAI API take a publisher/model ID only with
	// ProviderModelID.
	Model string
	// ProviderModelID, when set, is the ID sent to the provider in place of
	// Model, such as an Amazon Bedrock inference profile.
	ProviderModelID string

	// Vertex names the Google Cloud project. Application Default Credentials
	// authenticate.
	Vertex metaagent.VertexConfig
	// VertexRegion is the Vertex AI location. It defaults to global.
	VertexRegion string
	// Anthropic configures workload identity federation for the Anthropic API.
	Anthropic anthropicauth.Config
	// AWS selects the AWS region and credentials for Amazon Bedrock.
	AWS awsauth.Config
	// OpenAI configures workload identity federation for the OpenAI API.
	OpenAI openaiauth.Config
}

// providers describes each provider the agent runs on: the attribution its
// adapters require on a route, the protocol it serves each model family on,
// and the model it runs when BackendConfig names none.
var providers = map[modelrouter.Provider]struct {
	attribution  modelrouter.Attribution
	protocols    map[model.Backend]modelrouter.Protocol
	defaultModel string
}{
	modelrouter.ProviderVertexAI: {
		attribution: modelrouter.Attribution{ProviderName: "gcp.vertex_ai", LegacySystem: agenttrace.SystemGoogleVertex},
		protocols: map[model.Backend]modelrouter.Protocol{
			model.BackendGemini: modelrouter.ProtocolGoogleGenAI,
			model.BackendClaude: modelrouter.ProtocolAnthropicMessages,
			// Vertex AI serves publisher/model IDs on its OpenAI-compatible
			// Chat Completions endpoint.
			model.BackendOpenAICompat: modelrouter.ProtocolOpenAIChatCompletions,
		},
		defaultModel: "gemini-4-hydrogen",
	},
	modelrouter.ProviderAnthropic: {
		attribution: modelrouter.Attribution{ProviderName: agenttrace.SystemAnthropic, LegacySystem: agenttrace.SystemAnthropic},
		protocols: map[model.Backend]modelrouter.Protocol{
			model.BackendClaude: modelrouter.ProtocolAnthropicMessages,
		},
	},
	modelrouter.ProviderAWSBedrock: {
		attribution: modelrouter.Attribution{ProviderName: agenttrace.SystemBedrock, LegacySystem: agenttrace.SystemBedrock},
		protocols: map[model.Backend]modelrouter.Protocol{
			model.BackendClaude:       modelrouter.ProtocolAnthropicMessages,
			model.BackendOpenAICompat: modelrouter.ProtocolOpenAIResponses,
		},
	},
	modelrouter.ProviderOpenAI: {
		attribution: modelrouter.Attribution{ProviderName: agenttrace.SystemOpenAI, LegacySystem: agenttrace.SystemOpenAI},
		protocols: map[model.Backend]modelrouter.Protocol{
			model.BackendOpenAICompat: modelrouter.ProtocolOpenAIResponses,
		},
	},
}

// NewTarget returns the target that NewAgentWithTarget runs the agent on.
//
// It declares one route, for cfg's model on cfg's provider. It checks the
// provider's settings, such as the Vertex project, without loading
// credentials.
func NewTarget(cfg BackendConfig) (metaagent.Target, error) {
	provider := cmp.Or(cfg.Provider, modelrouter.ProviderVertexAI)
	p, ok := providers[provider]
	if !ok {
		return metaagent.Target{}, fmt.Errorf("unknown provider %q: want vertex, anthropic, bedrock or openai", provider)
	}
	logicalModel := cmp.Or(cfg.Model, p.defaultModel)
	if logicalModel == "" {
		return metaagent.Target{}, fmt.Errorf("provider %q needs a model", provider)
	}
	info := model.Resolve(logicalModel)
	protocol, ok := p.protocols[info.Backend]
	if !ok {
		return metaagent.Target{}, fmt.Errorf("provider %q does not serve model %q", provider, logicalModel)
	}
	if info.Backend == model.BackendOpenAICompat {
		if err := checkOpenAICompatID(provider, cfg.ProviderModelID, logicalModel, info); err != nil {
			return metaagent.Target{}, err
		}
	}

	// The runtime registers every provider's backend. A backend checks its
	// settings only when a target selects it.
	runtime, err := metaagent.NewRuntime([]modelrouter.Route{{
		Selection:       modelrouter.Selection{Provider: provider, LogicalModel: logicalModel},
		Protocol:        protocol,
		ProviderModelID: cmp.Or(cfg.ProviderModelID, logicalModel),
		Attribution:     p.attribution,
		// The agent calls tools and submits its answer with a tool. Route
		// resolution keeps sampling parameters only for models that take them.
		Capabilities: modelrouter.Capabilities{SamplingParameters: true, ToolCalling: true, TerminalSubmission: true},
	}},
		metaagent.VertexBackend("", cfg.Vertex),
		metaagent.AnthropicBackend("", cfg.Anthropic),
		metaagent.BedrockBackend("", cfg.AWS),
		metaagent.OpenAIBackend("", cfg.OpenAI),
	)
	if err != nil {
		return metaagent.Target{}, err
	}
	// Vertex AI needs a region on the target. Bedrock takes its region from
	// cfg.AWS, and the other providers have none.
	var region string
	if provider == modelrouter.ProviderVertexAI {
		region = cmp.Or(cfg.VertexRegion, "global")
	}
	target := runtime.Target(metaagent.TargetConfig{Provider: provider, Model: logicalModel, Region: region})
	if _, _, err := target.Resolve(); err != nil {
		return metaagent.Target{}, err
	}
	return target, nil
}

// checkOpenAICompatID returns an error when provider cannot take the ID that
// NewTarget would send for the OpenAI-compatible model logicalModel.
//
// The Vertex AI Chat Completions endpoint takes only publisher/model IDs. A
// model whose model.Info sets ExplicitRouteOnly must not run on the Chat
// Completions protocol that NewTarget infers from its ID. The OpenAI and
// Amazon Bedrock Responses APIs take the provider's own IDs, so a
// publisher/model ID needs providerModelID there. A providerModelID passes
// unchecked on those providers, because an Amazon Bedrock ARN holds a slash.
func checkOpenAICompatID(provider modelrouter.Provider, providerModelID, logicalModel string, info model.Info) error {
	if provider == modelrouter.ProviderVertexAI {
		if id := cmp.Or(providerModelID, logicalModel); !strings.Contains(id, "/") {
			return fmt.Errorf("provider %q serves OpenAI-compatible models only by publisher/model ID, not %q", provider, id)
		}
		if info.ExplicitRouteOnly {
			return fmt.Errorf("model %q requires an explicit route: provider %q would serve it on Chat Completions", logicalModel, provider)
		}
		return nil
	}
	if providerModelID == "" && strings.Contains(logicalModel, "/") {
		return fmt.Errorf("provider %q does not take publisher/model ID %q without a provider model ID", provider, logicalModel)
	}
	return nil
}
