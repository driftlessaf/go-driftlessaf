/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metaagent

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/awsauth"
	"chainguard.dev/driftlessaf/agents/modelrouter"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"google.golang.org/genai"
)

// TestVertexFlexStandardFallbackClient checks that the Flex adapter builds a
// second client only when the fallback is on, and that the second client
// still asks for a shared request but not for Flex.
func TestVertexFlexStandardFallbackClient(t *testing.T) {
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
	for _, tc := range []struct {
		name             string
		standardFallback bool
		wantClients      int
	}{
		{name: "fallback off builds only the flex client", wantClients: 1},
		{name: "fallback on also builds a standard client", standardFallback: true, wantClients: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var configs []*genai.ClientConfig
			clients := map[*genai.Client]*genai.ClientConfig{}
			adapter, err := newVertexFlexGoogleGenAIAdapter("test-project", tc.standardFallback, func(_ context.Context, config *genai.ClientConfig) (*genai.Client, error) {
				configs = append(configs, config)
				client := &genai.Client{}
				clients[client] = config
				return client, nil
			})
			if err != nil {
				t.Fatalf("newVertexFlexGoogleGenAIAdapter: %v", err)
			}
			binding, err := adapter(t.Context(), plan)
			if err != nil {
				t.Fatalf("adapter: %v", err)
			}
			if got := len(configs); got != tc.wantClients {
				t.Fatalf("clients built: got = %d, want = %d", got, tc.wantClients)
			}
			if got := clients[binding.client].HTTPOptions.Headers.Get("X-Vertex-AI-LLM-Shared-Request-Type"); got != "flex" {
				t.Errorf("primary client Shared-Request-Type header: got = %q, want = %q", got, "flex")
			}
			if !tc.standardFallback {
				if binding.capacityFallback != nil {
					t.Error("capacity fallback client: got one, want none")
				}
				return
			}
			fallback, ok := clients[binding.capacityFallback]
			if !ok || binding.capacityFallback == binding.client {
				t.Fatal("capacity fallback client: got none or the primary client, want a second client")
			}
			if got := fallback.Location; got != vertexFlexRegion {
				t.Errorf("fallback Location: got = %q, want = %q", got, vertexFlexRegion)
			}
			if got, want := fallback.HTTPOptions.Headers.Get("X-Vertex-AI-LLM-Request-Type"), "shared"; got != want {
				t.Errorf("fallback Request-Type header: got = %q, want = %q", got, want)
			}
			if got := fallback.HTTPOptions.Headers.Get("X-Vertex-AI-LLM-Shared-Request-Type"); got != "" {
				t.Errorf("fallback Shared-Request-Type header: got = %q, want it unset", got)
			}
		})
	}
}

// TestVertexFlexStandardFallbackConcurrentBindings binds through one adapter
// from many goroutines while the fallback client factory fails for some of
// them. Each binding must report its own outcome; run with -race, it also
// guards against bindings sharing state.
func TestVertexFlexStandardFallbackConcurrentBindings(t *testing.T) {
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
	errFallback := errors.New("fallback client failed")
	var fallbackCalls atomic.Int32
	adapter, err := newVertexFlexGoogleGenAIAdapter("test-project", true, func(_ context.Context, config *genai.ClientConfig) (*genai.Client, error) {
		// Every other fallback client fails; the Flex client always builds.
		if config.HTTPOptions.Headers.Get("X-Vertex-AI-LLM-Shared-Request-Type") == "" && fallbackCalls.Add(1)%2 == 0 {
			return nil, errFallback
		}
		return &genai.Client{}, nil
	})
	if err != nil {
		t.Fatalf("newVertexFlexGoogleGenAIAdapter: %v", err)
	}

	const bindings = 16
	errs := make([]error, bindings)
	results := make([]GoogleGenAIBinding, bindings)
	var wg sync.WaitGroup
	for i := range bindings {
		wg.Go(func() {
			results[i], errs[i] = adapter(t.Context(), plan)
		})
	}
	wg.Wait()

	var failed int
	for i, err := range errs {
		if err != nil {
			failed++
			if !errors.Is(err, errFallback) {
				t.Errorf("binding %d: got err = %v, want the fallback client error", i, err)
			}
			continue
		}
		if results[i].client == nil || results[i].capacityFallback == nil {
			t.Errorf("binding %d: got a binding without both clients", i)
		}
	}
	if got, want := failed, bindings/2; got != want {
		t.Errorf("failed bindings: got = %d, want = %d", got, want)
	}
}

// TestVertexFlexStandardFallbackRequiresFlex checks that the fallback option
// is refused without Flex, from WithVertexFlex or the flex service tier, and on a
// non-Vertex backend.
func TestVertexFlexStandardFallbackRequiresFlex(t *testing.T) {
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", fakeGoogleCredentials(t))

	vertexRoute := vertexRouterTestRoute(modelrouter.ProtocolGoogleGenAI, "gemini-3.8-flash")
	bedrockRoute := modelrouter.Route{
		Selection: modelrouter.Selection{Provider: modelrouter.ProviderAWSBedrock, LogicalModel: "claude-sonnet-4-6"},
		Protocol:  modelrouter.ProtocolAnthropicMessages, ProviderModelID: "us.anthropic.claude-sonnet-4-6",
		Attribution: modelrouter.Attribution{ProviderName: "aws.bedrock", LegacySystem: "aws.bedrock"},
	}
	for _, tc := range []struct {
		name    string
		route   modelrouter.Route
		backend Backend
		region  string
		wantErr bool
	}{
		{name: "vertex without flex", route: vertexRoute, backend: VertexBackend("", VertexConfig{ProjectID: "test-project"}, WithVertexFlexStandardFallback()), region: "us-central1", wantErr: true},
		{name: "vertex with flex", route: vertexRoute, backend: VertexBackend("", VertexConfig{ProjectID: "test-project"}, WithVertexFlex(), WithVertexFlexStandardFallback()), region: "us-central1"},
		{name: "vertex flex tier", route: vertexRoute, backend: VertexBackend("", VertexConfig{ProjectID: "test-project"}, WithServiceTier(ServiceTierFlex), WithVertexFlexStandardFallback()), region: "us-central1"},
		{name: "vertex standard tier", route: vertexRoute, backend: VertexBackend("", VertexConfig{ProjectID: "test-project"}, WithServiceTier(ServiceTierStandard), WithVertexFlexStandardFallback()), region: "us-central1", wantErr: true},
		{name: "bedrock", route: bedrockRoute, backend: BedrockBackend("", awsauth.Config{Region: "us-east-1"}, WithVertexFlexStandardFallback()), region: "us-east-1", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime, err := NewRuntime([]modelrouter.Route{tc.route}, tc.backend)
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = runtime.Target(TargetConfig{Provider: tc.route.Selection.Provider, Model: tc.route.Selection.LogicalModel, Region: tc.region}).Resolve()
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("Resolve: got err = %v, want error = %t", err, tc.wantErr)
			}
		})
	}
}

// TestVertexFlexStandardFallbackRunsAgent drives a routed Gemini agent on the
// Flex adapter with the fallback on: Flex rejects every call for capacity,
// the agent sends the call once without the Flex headers, and that answer
// completes the run with the Flex rejection on the turn.
func TestVertexFlexStandardFallbackRunsAgent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var flexCalls, standardCalls int
		transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			defer r.Body.Close()
			status, body := http.StatusOK, `{"candidates":[{"content":{"role":"model","parts":[
				{"functionCall":{"name":"submit_result","args":{"reasoning":"done","result":{"answer":"standard"}}}}
			]}}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}`
			switch {
			case strings.Contains(r.URL.Path, "cachedContents"):
				body = `{"name":"cachedContents/c","expireTime":"2099-01-01T00:00:00Z"}`
			case r.Header.Get("X-Vertex-AI-LLM-Shared-Request-Type") == "flex":
				flexCalls++
				status, body = http.StatusTooManyRequests, `{"error":{"code":429,"message":"Resource exhausted. Please try again later.","status":"RESOURCE_EXHAUSTED"}}`
			default:
				standardCalls++
				if got := r.Header.Get("X-Vertex-AI-LLM-Request-Type"); got != "shared" {
					t.Errorf("standard request Request-Type header: got = %q, want = %q", got, "shared")
				}
			}
			return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		})
		// The factory keeps the adapter's HTTP options, headers included, and
		// sends the requests to the fake transport. The Gemini API backend
		// needs no Google credentials.
		adapter, err := newVertexFlexGoogleGenAIAdapter("test-project", true, func(ctx context.Context, config *genai.ClientConfig) (*genai.Client, error) {
			opts := config.HTTPOptions
			opts.BaseURL = "https://genai.invalid"
			return genai.NewClient(ctx, &genai.ClientConfig{Backend: genai.BackendGeminiAPI, APIKey: "test", HTTPClient: &http.Client{Transport: transport}, HTTPOptions: opts})
		})
		if err != nil {
			t.Fatalf("newVertexFlexGoogleGenAIAdapter: %v", err)
		}
		selection := modelrouter.Selection{Provider: modelrouter.ProviderVertexAI, LogicalModel: "gemini-3.8-flash"}
		adapters, err := NewGoogleGenAIAdapterRegistry(GoogleGenAIRegistration{Provider: selection.Provider, Adapter: adapter})
		if err != nil {
			t.Fatal(err)
		}
		router := mustRouter(t, mustRouteRegistry(t, routedTestRoute(selection, modelrouter.ProtocolGoogleGenAI, "gemini-3.8-flash")),
			AdapterRegistries{GoogleGenAI: adapters})
		agent, err := NewRouted[*testRequest](t.Context(), router, selection, routedTestConfig(t))
		if err != nil {
			t.Fatalf("NewRouted: %v", err)
		}

		tracer := new(basetenRecordingTracer)
		resp, err := agent.Execute(agenttrace.WithTracer[*basetenTestResponse](t.Context(), tracer), &testRequest{}, toolcall.EmptyTools{})
		if err != nil {
			t.Fatalf("Execute: %v, want the Standard attempt to complete the run", err)
		}
		if resp == nil || resp.Answer != "standard" {
			t.Errorf("Execute: got %+v, want the Standard answer", resp)
		}
		if flexCalls < 2 {
			t.Errorf("flex calls: got = %d, want the executor's retries before the fallback", flexCalls)
		}
		if standardCalls != 1 {
			t.Errorf("standard calls: got = %d, want = 1", standardCalls)
		}
		if len(tracer.traces) != 1 || len(tracer.traces[0].Turns) != 1 {
			t.Fatalf("trace: got %d traces, want one with one turn", len(tracer.traces))
		}
		turn := tracer.traces[0].Turns[0]
		if turn.Failed || len(turn.Errors) == 0 || !strings.Contains(turn.Errors[len(turn.Errors)-1], "capacity fallback") {
			t.Errorf("turn: got Failed = %t, Errors = %q, want a successful turn whose last error names the fallback", turn.Failed, turn.Errors)
		}
	})
}
