/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package modelrouter_test

import (
	"errors"
	"slices"
	"testing"

	"chainguard.dev/driftlessaf/agents/effort"
	"chainguard.dev/driftlessaf/agents/modelrouter"
)

// TestErgoBedrockRoutes checks that Amazon's Ergo 1.0 on Bedrock plans on
// both OpenAI-compatible protocols and keeps the efforts its route declares.
func TestErgoBedrockRoutes(t *testing.T) {
	t.Parallel()
	for _, protocol := range []modelrouter.Protocol{modelrouter.ProtocolOpenAIResponses, modelrouter.ProtocolOpenAIChatCompletions} {
		t.Run(string(protocol), func(t *testing.T) {
			t.Parallel()
			route := newRoute(modelrouter.ProviderAWSBedrock, "ergo-1.0", protocol, "us.amazon.ergo-1.0")
			route.Capabilities = modelrouter.Capabilities{Efforts: []effort.Level{effort.Medium}, ToolCalling: true, TerminalSubmission: true, MaximumOutputTokens: true}
			r, err := modelrouter.NewRegistry(route)
			if err != nil {
				t.Fatalf("NewRegistry() = %v", err)
			}
			plan, err := r.Resolve(route.Selection)
			if err != nil {
				t.Fatalf("Resolve() = %v", err)
			}
			if got, want := plan.Capabilities().Efforts, []effort.Level{effort.Medium}; !slices.Equal(got, want) {
				t.Errorf("efforts: got = %v, want = %v", got, want)
			}
		})
	}
	route := newRoute(modelrouter.ProviderAWSBedrock, "ergo-1.0", modelrouter.ProtocolAnthropicMessages, "us.amazon.ergo-1.0")
	if _, err := modelrouter.NewRegistry(route); !errors.Is(err, modelrouter.ErrInvalidRoute) {
		t.Errorf("NewRegistry() of an Anthropic Messages route: got = %v, want ErrInvalidRoute", err)
	}
}

func TestNativeResponsesRouteCapabilities(t *testing.T) {
	t.Parallel()
	route := newRoute(modelrouter.ProviderAWSBedrock, "gpt-5.6-sol", modelrouter.ProtocolOpenAIResponses, "us.openai.gpt-5.6-sol")
	route.Capabilities = modelrouter.Capabilities{ToolCalling: true, TerminalSubmission: true, MaximumOutputTokens: true, SamplingParameters: true, PromptCaching: true, SuspendResume: true, RefusalRecovery: true, ExplicitThinkingBudget: true}
	r, err := modelrouter.NewRegistry(route)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := r.Resolve(route.Selection)
	if err != nil {
		t.Fatal(err)
	}
	c := plan.Capabilities()
	if !c.ToolCalling || !c.TerminalSubmission || !c.MaximumOutputTokens || !c.SuspendResume || c.SamplingParameters || c.PromptCaching || c.RefusalRecovery || c.ExplicitThinkingBudget {
		t.Fatalf("capabilities=%+v", c)
	}
	for _, model := range []string{"claude-sonnet-5", "gemini-3.5-flash"} {
		route.Selection.LogicalModel = model
		if _, err := modelrouter.NewRegistry(route); !errors.Is(err, modelrouter.ErrInvalidRoute) {
			t.Errorf("%s: %v", model, err)
		}
	}
}
