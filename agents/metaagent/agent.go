/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metaagent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"chainguard.dev/driftlessaf/agents/model"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
)

// Agent is the interface for a configured meta-agent.
//   - Req must implement promptbuilder.Bindable.
//   - Resp is the structured response type.
//   - CB is the type providing all tool callbacks.
type Agent[Req promptbuilder.Bindable, Resp, CB any] interface {
	// Execute runs the agent with the given request and tool callbacks.
	Execute(ctx context.Context, request Req, callbacks CB) (Resp, error)
}

// New is the compatibility constructor. Prefer NewRouted for new agents and
// migrations that explicitly preserve provider and model configuration.
// The modelName parameter determines which provider implementation is used:
//   - Models starting with "gemini-" use Google's Generative AI SDK (native)
//   - Models starting with "claude-" use the configured legacy Claude backend
//   - Models in "publisher/model" format use Vertex AI's OpenAI-compatible
//     Chat Completions endpoint, except ids whose model.Info sets
//     ExplicitRouteOnly (such as "xai/*"), which New rejects; construct those
//     with NewWithTarget or NewRouted
func New[Req promptbuilder.Bindable, Resp, CB any](
	ctx context.Context,
	projectID, region, modelName string,
	config Config[Resp, CB],
) (Agent[Req, Resp, CB], error) {
	info := model.Resolve(modelName)
	if config.ClaudeRequestTimeout < 0 {
		return nil, fmt.Errorf("ClaudeRequestTimeout must not be negative, got %s", config.ClaudeRequestTimeout)
	}
	if config.ClaudeRequestTimeout != 0 && info.Backend != model.BackendClaude {
		return nil, fmt.Errorf("ClaudeRequestTimeout requires the Claude backend")
	}
	if config.RefusalFallbackModel != "" {
		return nil, errors.New("RefusalFallbackModel requires routed construction; use NewWithTarget or NewRouted")
	}
	switch info.Backend {
	case model.BackendGemini:
		return newGoogleAgent[Req, Resp, CB](ctx, projectID, region, modelName, config)
	case model.BackendClaude:
		return newClaudeAgent[Req, Resp, CB](ctx, projectID, region, modelName, config)
	case model.BackendOpenAICompat:
		// Bare GPT and Ergo logical IDs require an explicit route, not an
		// implicit Vertex AI endpoint in this compatibility constructor.
		if !strings.Contains(modelName, "/") {
			break
		}
		if info.ExplicitRouteOnly {
			return nil, fmt.Errorf("model %q requires an explicit route; construct it with NewWithTarget or NewRouted", modelName)
		}
		// publisher/model format routes to the Vertex AI OpenAI-compatible endpoint
		return newOpenAICompatAgent[Req, Resp, CB](ctx, projectID, region, modelName, config)
	}
	return nil, fmt.Errorf("unsupported model: %s (expected gemini-*, claude-*, or publisher/model format)", modelName)
}
