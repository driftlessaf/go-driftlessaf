/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metaagent

import (
	"errors"
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/awsauth"
	"chainguard.dev/driftlessaf/agents/modelrouter"
)

func TestServiceTierValidate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		tier    ServiceTier
		wantErr bool
	}{
		{tier: ServiceTierStandard},
		{tier: ServiceTierFlex},
		{tier: ServiceTierPriority},
		{tier: ServiceTierDeferred},
		{tier: ServiceTierBatch},
		{tier: "", wantErr: true},
		{tier: "Flex", wantErr: true},
		{tier: "provisioned", wantErr: true},
	} {
		t.Run(string(tc.tier), func(t *testing.T) {
			t.Parallel()
			if err := tc.tier.Validate(); (err != nil) != tc.wantErr {
				t.Errorf("Validate: got err = %v, want error = %t", err, tc.wantErr)
			}
		})
	}
}

func TestCheckServiceTier(t *testing.T) {
	t.Parallel()
	vertex := func(protocol modelrouter.Protocol, model, providerModelID string) modelrouter.Route {
		return routedTestRoute(modelrouter.Selection{Provider: modelrouter.ProviderVertexAI, LogicalModel: model}, protocol, providerModelID)
	}
	gemini3 := vertex(modelrouter.ProtocolGoogleGenAI, "gemini-3.8-flash", "gemini-3.8-flash")
	gemini3Qualified := vertex(modelrouter.ProtocolGoogleGenAI, "gemini-3.5-flash", "publishers/google/models/gemini-3.5-flash")
	gemini3Unlisted := vertex(modelrouter.ProtocolGoogleGenAI, "gemini-3.8-pro", "gemini-3.8-pro")
	gemini2 := vertex(modelrouter.ProtocolGoogleGenAI, "gemini-2.5-flash", "gemini-2.5-flash")
	otherPublisher := vertex(modelrouter.ProtocolGoogleGenAI, "gemini-3.4-flash", "publishers/other/models/gemini-3.8-flash")
	googleShort := vertex(modelrouter.ProtocolGoogleGenAI, "gemini-3.3-flash", "google/gemini-3.8-flash")
	fullName := vertex(modelrouter.ProtocolGoogleGenAI, "gemini-3.2-flash", "projects/p/locations/global/publishers/google/models/gemini-3.8-flash")
	regionalFullName := vertex(modelrouter.ProtocolGoogleGenAI, "gemini-3.0-flash", "projects/p/locations/us-central1/publishers/google/models/gemini-3.8-flash")
	fullShortName := vertex(modelrouter.ProtocolGoogleGenAI, "gemini-2.9-flash", "projects/p/locations/global/google/gemini-3.8-flash")
	registryModel := vertex(modelrouter.ProtocolGoogleGenAI, "gemini-3.1-flash", "models/gemini-3.8-flash")
	alias := vertex(modelrouter.ProtocolGoogleGenAI, "gemini-fast", "publishers/google/models/gemini-3.8-flash")
	unlistedBehindListed := vertex(modelrouter.ProtocolGoogleGenAI, "gemini-3.7-flash", "gemini-3.7-pro")
	gemini4 := vertex(modelrouter.ProtocolGoogleGenAI, "gemini-4-neon", "gemini-4-neon")
	gemini4Behind3 := vertex(modelrouter.ProtocolGoogleGenAI, "gemini-3.6-flash", "publishers/google/models/gemini-4-neon")
	embedding := vertex(modelrouter.ProtocolGoogleGenAI, "gemini-embedding-001", "gemini-embedding-001")
	claude := vertex(modelrouter.ProtocolAnthropicMessages, "claude-opus-5-5", "claude-opus-5-5")
	openAIGemini := vertex(modelrouter.ProtocolOpenAIChatCompletions, "google/gemini-3.5-flash", "google/gemini-3.5-flash")
	bedrock := routedTestRoute(modelrouter.Selection{Provider: modelrouter.ProviderAWSBedrock, LogicalModel: "claude-opus-5-5"},
		modelrouter.ProtocolAnthropicMessages, "us.anthropic.claude-opus-5-5")
	onBedrock := func(protocol modelrouter.Protocol, model, providerModelID string) modelrouter.Route {
		return routedTestRoute(modelrouter.Selection{Provider: modelrouter.ProviderAWSBedrock, LogicalModel: model}, protocol, providerModelID)
	}
	ergoChat := onBedrock(modelrouter.ProtocolOpenAIChatCompletions, "ergo-1.0", "us.amazon.ergo-1.0")
	ergoGlobal := onBedrock(modelrouter.ProtocolOpenAIChatCompletions, "ergo-1.0-global", "global.amazon.ergo-1.0")
	ergoBase := onBedrock(modelrouter.ProtocolOpenAIChatCompletions, "ergo-1.0-base", "amazon.ergo-1.0")
	ergoResponses := onBedrock(modelrouter.ProtocolOpenAIResponses, "ergo-1.0-responses", "us.amazon.ergo-1.0")
	ergoEU := onBedrock(modelrouter.ProtocolOpenAIChatCompletions, "ergo-1.0-eu", "eu.amazon.ergo-1.0")
	gptChat := onBedrock(modelrouter.ProtocolOpenAIChatCompletions, "gpt-6.1-terra", "us.openai.gpt-6.1-terra")
	registry := mustRouteRegistry(t, gemini3, gemini3Qualified, gemini3Unlisted, gemini2, otherPublisher, googleShort, fullName, regionalFullName, fullShortName, registryModel, alias, unlistedBehindListed, gemini4, gemini4Behind3, embedding, claude, openAIGemini, bedrock,
		ergoChat, ergoGlobal, ergoBase, ergoResponses, ergoEU, gptChat)

	for _, tc := range []struct {
		name    string
		tier    ServiceTier
		route   modelrouter.Route
		wantErr bool
	}{
		{name: "no tier serves Claude", route: claude},
		{name: "standard serves Claude", tier: ServiceTierStandard, route: claude},
		{name: "standard serves Bedrock", tier: ServiceTierStandard, route: bedrock},
		{name: "standard serves Gemini 4", tier: ServiceTierStandard, route: gemini4},
		{name: "flex serves Gemini 3", tier: ServiceTierFlex, route: gemini3},
		{name: "flex serves a publisher-qualified Gemini 3", tier: ServiceTierFlex, route: gemini3Qualified},
		{name: "flex refuses a listed model ID qualified with another publisher", tier: ServiceTierFlex, route: otherPublisher, wantErr: true},
		{name: "flex serves a listed model ID with the google/ prefix", tier: ServiceTierFlex, route: googleShort},
		{name: "flex serves a full Google publisher resource name", tier: ServiceTierFlex, route: fullName},
		{name: "flex refuses a full resource name outside the global location", tier: ServiceTierFlex, route: regionalFullName, wantErr: true},
		{name: "flex refuses a full resource name without the publisher path", tier: ServiceTierFlex, route: fullShortName, wantErr: true},
		{name: "flex refuses a project model registry name", tier: ServiceTierFlex, route: registryModel, wantErr: true},
		{name: "flex serves an alias whose provider ID it lists", tier: ServiceTierFlex, route: alias},
		{name: "flex refuses a Gemini 3 model it does not list", tier: ServiceTierFlex, route: gemini3Unlisted, wantErr: true},
		{name: "flex refuses an unlisted provider ID behind a listed model", tier: ServiceTierFlex, route: unlistedBehindListed, wantErr: true},
		{name: "flex refuses Gemini 2.5", tier: ServiceTierFlex, route: gemini2, wantErr: true},
		{name: "flex refuses Gemini 4", tier: ServiceTierFlex, route: gemini4, wantErr: true},
		{name: "flex refuses a Gemini 4 provider ID behind a Gemini 3 model", tier: ServiceTierFlex, route: gemini4Behind3, wantErr: true},
		{name: "flex refuses an embedding model", tier: ServiceTierFlex, route: embedding, wantErr: true},
		{name: "flex refuses Claude on Vertex AI", tier: ServiceTierFlex, route: claude, wantErr: true},
		{name: "flex refuses Gemini on OpenAI Chat Completions", tier: ServiceTierFlex, route: openAIGemini, wantErr: true},
		{name: "flex refuses Claude on Bedrock", tier: ServiceTierFlex, route: bedrock, wantErr: true},
		{name: "flex serves Ergo on Bedrock Chat Completions", tier: ServiceTierFlex, route: ergoChat},
		{name: "flex serves Ergo through the global profile", tier: ServiceTierFlex, route: ergoGlobal},
		{name: "flex serves the Ergo base model ID", tier: ServiceTierFlex, route: ergoBase},
		{name: "flex serves Ergo on Bedrock Responses", tier: ServiceTierFlex, route: ergoResponses},
		{name: "flex refuses an Ergo profile Bedrock does not list", tier: ServiceTierFlex, route: ergoEU, wantErr: true},
		{name: "flex refuses a Bedrock model that serves only standard", tier: ServiceTierFlex, route: gptChat, wantErr: true},
		{name: "priority refuses Ergo", tier: ServiceTierPriority, route: ergoChat, wantErr: true},
		{name: "standard serves a Bedrock model that serves only standard", tier: ServiceTierStandard, route: gptChat},
		{name: "priority refuses Gemini 3", tier: ServiceTierPriority, route: gemini3, wantErr: true},
		{name: "deferred refuses Gemini 3", tier: ServiceTierDeferred, route: gemini3, wantErr: true},
		{name: "batch refuses Gemini 3", tier: ServiceTierBatch, route: gemini3, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			plan, err := registry.Resolve(tc.route.Selection)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			err = checkServiceTier(tc.tier, plan)
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("checkServiceTier: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrUnsupportedServiceTier) {
				t.Fatalf("checkServiceTier: got err = %v, want ErrUnsupportedServiceTier", err)
			}
			for _, want := range []string{string(tc.tier), tc.route.Selection.LogicalModel} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %q", err, want)
				}
			}
		})
	}
}

// TestWithServiceTierResolve checks that a tier backend rejects, when a
// target is resolved, a route the tier does not serve, and binds Flex Gemini
// to the global location.
func TestWithServiceTierResolve(t *testing.T) {
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", fakeGoogleCredentials(t))

	routes := []modelrouter.Route{
		vertexRouterTestRoute(modelrouter.ProtocolGoogleGenAI, "gemini-3.8-flash"),
		vertexRouterTestRoute(modelrouter.ProtocolGoogleGenAI, "gemini-4-neon"),
		vertexRouterTestRoute(modelrouter.ProtocolAnthropicMessages, "claude-sonnet-4-6"),
	}
	for _, tc := range []struct {
		name       string
		options    []BackendOption
		model      string
		wantRegion string
		wantIs     error
		wantErr    string
	}{
		{name: "standard keeps the target region", options: []BackendOption{WithServiceTier(ServiceTierStandard)}, model: "gemini-4-neon", wantRegion: "us-central1"},
		{name: "standard serves Claude", options: []BackendOption{WithServiceTier(ServiceTierStandard)}, model: "claude-sonnet-4-6", wantRegion: "us-central1"},
		{name: "flex binds Gemini 3 to the global location", options: []BackendOption{WithServiceTier(ServiceTierFlex)}, model: "gemini-3.8-flash", wantRegion: "global"},
		{name: "flex refuses Gemini 4", options: []BackendOption{WithServiceTier(ServiceTierFlex)}, model: "gemini-4-neon", wantIs: ErrUnsupportedServiceTier},
		{name: "flex refuses Claude", options: []BackendOption{WithServiceTier(ServiceTierFlex)}, model: "claude-sonnet-4-6", wantIs: ErrUnsupportedServiceTier},
		{name: "priority refuses Gemini 3", options: []BackendOption{WithServiceTier(ServiceTierPriority)}, model: "gemini-3.8-flash", wantIs: ErrUnsupportedServiceTier},
		{name: "an unknown tier", options: []BackendOption{WithServiceTier("provisioned")}, model: "gemini-3.8-flash", wantErr: `service tier "provisioned"`},
		{name: "a tier with vertex flex", options: []BackendOption{WithVertexFlex(), WithServiceTier(ServiceTierFlex)}, model: "gemini-3.8-flash", wantErr: "exclusive"},
		// WithVertexFlex keeps Claude on standard rather than refusing it.
		{name: "vertex flex keeps Claude on the target region", options: []BackendOption{WithVertexFlex()}, model: "claude-sonnet-4-6", wantRegion: "us-central1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime, err := NewRuntime(routes, VertexBackend("vertex-tier", VertexConfig{ProjectID: "test-project"}, tc.options...))
			if err != nil {
				t.Fatal(err)
			}
			target := runtime.Target(TargetConfig{Provider: modelrouter.ProviderVertexAI, Model: tc.model, Region: "us-central1", Backend: "vertex-tier"})
			router, selection, err := target.Resolve()
			if tc.wantIs != nil || tc.wantErr != "" {
				if err == nil {
					t.Fatal("Resolve: got = nil, want an error")
				}
				if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
					t.Errorf("Resolve: got err = %v, want errors.Is %v", err, tc.wantIs)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("Resolve: got err = %q, want it to contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			resolution, err := router.Resolve(selection)
			if err != nil {
				t.Fatalf("router Resolve: %v", err)
			}
			var labels map[string]string
			if resolution.Plan().Protocol() == modelrouter.ProtocolGoogleGenAI {
				binding, err := resolution.BindGoogleGenAI(t.Context(), modelrouter.Requirements{})
				if err != nil {
					t.Fatalf("BindGoogleGenAI: %v", err)
				}
				labels = binding.ResourceLabels()
			} else {
				binding, err := resolution.BindAnthropicMessages(t.Context(), modelrouter.Requirements{})
				if err != nil {
					t.Fatalf("BindAnthropicMessages: %v", err)
				}
				labels = binding.ResourceLabels()
			}
			if got := labels["region"]; got != tc.wantRegion {
				t.Errorf("region label: got = %q, want = %q", got, tc.wantRegion)
			}
		})
	}
}

func TestWithServiceTierRefusesBedrock(t *testing.T) {
	t.Parallel()

	route := modelrouter.Route{
		Selection: modelrouter.Selection{Provider: modelrouter.ProviderAWSBedrock, LogicalModel: "claude-sonnet-4-6"},
		Protocol:  modelrouter.ProtocolAnthropicMessages, ProviderModelID: "us.anthropic.claude-sonnet-4-6",
		Attribution: modelrouter.Attribution{ProviderName: "aws.bedrock", LegacySystem: "aws.bedrock"},
	}
	runtime, err := NewRuntime([]modelrouter.Route{route}, BedrockBackend("bedrock-flex", awsauth.Config{Region: "us-east-1"}, WithServiceTier(ServiceTierFlex)))
	if err != nil {
		t.Fatal(err)
	}
	target := runtime.Target(TargetConfig{Provider: route.Selection.Provider, Model: route.Selection.LogicalModel, Region: "us-east-1", Backend: "bedrock-flex"})
	if _, _, err := target.Resolve(); !errors.Is(err, ErrUnsupportedServiceTier) {
		t.Errorf("Resolve: got err = %v, want ErrUnsupportedServiceTier", err)
	}
}

// TestWithServiceTierRouterResolvesOnlyServedRoutes checks that the router a
// Flex backend returns, for a catalog that mixes served and unserved routes,
// resolves the served Gemini selection and refuses the Claude one, so Claude
// can't bind on the ordinary adapter through the tier backend.
func TestWithServiceTierRouterResolvesOnlyServedRoutes(t *testing.T) {
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", fakeGoogleCredentials(t))

	gemini := vertexRouterTestRoute(modelrouter.ProtocolGoogleGenAI, "gemini-3.8-flash")
	claude := vertexRouterTestRoute(modelrouter.ProtocolAnthropicMessages, "claude-sonnet-4-6")
	runtime, err := NewRuntime([]modelrouter.Route{gemini, claude},
		VertexBackend("", VertexConfig{ProjectID: "test-project"}),
		VertexBackend("vertex-flex", VertexConfig{ProjectID: "test-project"}, WithServiceTier(ServiceTierFlex)))
	if err != nil {
		t.Fatal(err)
	}
	router, selection, err := runtime.Target(TargetConfig{
		Provider: modelrouter.ProviderVertexAI, Model: gemini.Selection.LogicalModel, Region: "us-central1", Backend: "vertex-flex",
	}).Resolve()
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	resolution, err := router.Resolve(selection)
	if err != nil {
		t.Fatalf("router Resolve Gemini: %v", err)
	}
	binding, err := resolution.BindGoogleGenAI(t.Context(), modelrouter.Requirements{})
	if err != nil {
		t.Fatalf("BindGoogleGenAI: %v", err)
	}
	if got := binding.ResourceLabels()["region"]; got != "global" {
		t.Errorf("Gemini region label: got = %q, want = %q", got, "global")
	}

	if _, err := router.Resolve(claude.Selection); !errors.Is(err, modelrouter.ErrRouteNotFound) {
		t.Errorf("router Resolve Claude: got err = %v, want ErrRouteNotFound", err)
	}

	// The ordinary backend's router still serves Claude.
	standard, _, err := runtime.Target(TargetConfig{
		Provider: modelrouter.ProviderVertexAI, Model: gemini.Selection.LogicalModel, Region: "us-central1",
	}).Resolve()
	if err != nil {
		t.Fatalf("Resolve standard: %v", err)
	}
	if _, err := standard.Resolve(claude.Selection); err != nil {
		t.Errorf("standard router Resolve Claude: %v", err)
	}
}
