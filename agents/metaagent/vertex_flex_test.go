/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metaagent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/awsauth"
	"chainguard.dev/driftlessaf/agents/executor"
	"chainguard.dev/driftlessaf/agents/modelrouter"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/genai"
)

func TestVertexTraceRecordsServedTierPerCall(t *testing.T) {
	t.Parallel()
	calls := []struct{ usage, tier, mode string }{
		{`,"usageMetadata":{"trafficType":"ON_DEMAND_FLEX"}`, "flex", "flex"},
		{`,"usageMetadata":{"trafficType":"FUTURE_TRAFFIC_TYPE"}`, "", ""},
		{"", "", ""},
		{`,"usageMetadata":{"trafficType":"ON_DEMAND"}`, "standard", "on_demand"},
	}
	next := 0
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		var body string
		switch {
		case strings.Contains(req.URL.Path, "/cachedContents"):
			body = `{"name":"projects/test-project/locations/global/cachedContents/c","expireTime":"2099-01-01T00:00:00Z"}`
		case strings.HasSuffix(req.URL.Path, ":generateContent") && next < len(calls):
			body = fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"lookup","args":{"reasoning":"check"}}}]}}]%s}`, calls[next].usage)
			next++
		default:
			return nil, fmt.Errorf("unexpected request to %s", req.URL.Path)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	adapter, err := newVertexFlexGoogleGenAIAdapter("test-project", false, func(ctx context.Context, config *genai.ClientConfig) (*genai.Client, error) {
		config.HTTPClient = &http.Client{Transport: transport}
		return genai.NewClient(ctx, config)
	})
	if err != nil {
		t.Fatal(err)
	}
	route := vertexRouterTestRoute(modelrouter.ProtocolGoogleGenAI, "gemini-3.8-flash")
	adapters, err := NewGoogleGenAIAdapterRegistry(GoogleGenAIRegistration{Provider: route.Selection.Provider, Adapter: adapter})
	if err != nil {
		t.Fatal(err)
	}
	router := mustRouter(t, mustRouteRegistry(t, route), AdapterRegistries{GoogleGenAI: adapters})
	config := routedTestConfig(t)
	config.Tools = new(bedrockChatTools)
	config.MaxTurns = len(calls) - 1 // The last response belongs to the turn-limit call.
	agent, err := NewRouted[*testRequest](t.Context(), router, route.Selection, config)
	if err != nil {
		t.Fatal(err)
	}
	tracer := new(basetenRecordingTracer)
	ctx := agenttrace.WithTracer[*basetenTestResponse](t.Context(), tracer)
	if _, err := agent.Execute(ctx, &testRequest{}, toolcall.EmptyTools{}); !errors.Is(err, executor.ErrMaxTurns) {
		t.Fatalf("Execute: got %v, want ErrMaxTurns", err)
	}
	if len(tracer.traces) != 1 {
		t.Fatalf("trace count: got %d, want 1", len(tracer.traces))
	}
	turns := tracer.traces[0].Turns
	if len(turns) != len(calls) {
		t.Fatalf("turn count: got %d, want %d", len(turns), len(calls))
	}
	for i, turn := range turns {
		if turn.ServiceTier != calls[i].tier || turn.InferenceMode != calls[i].mode {
			t.Errorf("turn %d tier/mode: got %q/%q, want %q/%q", i, turn.ServiceTier, turn.InferenceMode, calls[i].tier, calls[i].mode)
		}
		if turn.ServingLocation != "global" {
			t.Errorf("turn %d location: got %q, want global", i, turn.ServingLocation)
		}
		if diff := cmp.Diff(new(int64(1800)), turn.CacheTTLSeconds); diff != "" {
			t.Errorf("turn %d cache TTL (-want +got):\n%s", i, diff)
		}
	}
}

func TestVertexGoogleGenAIFlexAdapter(t *testing.T) {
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
		name         string
		flex         bool
		wantLocation string
		wantHeaders  map[string]string
	}{
		{
			name:         "flex off keeps the target region and sends no flex headers",
			wantLocation: "us-central1",
			wantHeaders:  map[string]string{"X-Vertex-AI-LLM-Request-Type": "", "X-Vertex-AI-LLM-Shared-Request-Type": ""},
		},
		{
			name:         "flex on uses the global location and sends the flex headers",
			flex:         true,
			wantLocation: "global",
			wantHeaders:  map[string]string{"X-Vertex-AI-LLM-Request-Type": "shared", "X-Vertex-AI-LLM-Shared-Request-Type": "flex"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got *genai.ClientConfig
			factory := func(_ context.Context, config *genai.ClientConfig) (*genai.Client, error) {
				got = config
				return &genai.Client{}, nil
			}
			var (
				adapter GoogleGenAIAdapter
				err     error
			)
			if tc.flex {
				adapter, err = newVertexFlexGoogleGenAIAdapter("test-project", false, factory)
			} else {
				adapter, err = newVertexGoogleGenAIAdapter("test-project", "us-central1", factory)
			}
			if err != nil {
				t.Fatalf("adapter constructor: %v", err)
			}
			binding, err := adapter(t.Context(), plan)
			if err != nil {
				t.Fatalf("adapter: %v", err)
			}
			if got == nil {
				t.Fatal("client factory was not called")
			}
			if got.Location != tc.wantLocation {
				t.Errorf("Location: got = %q, want = %q", got.Location, tc.wantLocation)
			}
			for name, want := range tc.wantHeaders {
				if h := got.HTTPOptions.Headers.Get(name); h != want {
					t.Errorf("header %s: got = %q, want = %q", name, h, want)
				}
			}
			if r := binding.ResourceLabels()["region"]; r != tc.wantLocation {
				t.Errorf("region label: got = %q, want = %q", r, tc.wantLocation)
			}
		})
	}
}

func TestWithVertexFlexRejectsBedrock(t *testing.T) {
	t.Parallel()

	route := modelrouter.Route{
		Selection: modelrouter.Selection{Provider: modelrouter.ProviderAWSBedrock, LogicalModel: "claude-sonnet-4-6"},
		Protocol:  modelrouter.ProtocolAnthropicMessages, ProviderModelID: "us.anthropic.claude-sonnet-4-6",
		Attribution: modelrouter.Attribution{ProviderName: "aws.bedrock", LegacySystem: "aws.bedrock"},
	}
	runtime, err := NewRuntime([]modelrouter.Route{route}, BedrockBackend("", awsauth.Config{Region: "us-east-1"}, WithVertexFlex()))
	if err != nil {
		t.Fatal(err)
	}
	target := runtime.Target(TargetConfig{Provider: route.Selection.Provider, Model: route.Selection.LogicalModel, Region: "us-east-1"})
	if _, _, err := target.Resolve(); err == nil {
		t.Error("Resolve: got = nil, want an error for flex on a Bedrock backend")
	}
}

// TestVertexBackendFlexSelectsGlobalBinding pins that the backend option
// reaches the router: only a flex backend binds Gemini to the global location
// when the target names a region.
func TestVertexBackendFlexSelectsGlobalBinding(t *testing.T) {
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", fakeGoogleCredentials(t))

	route := vertexRouterTestRoute(modelrouter.ProtocolGoogleGenAI, "gemini-3.8-flash")
	for _, tc := range []struct {
		name    string
		options []BackendOption
		want    string
	}{
		{name: "flex off keeps the target region", want: "us-central1"},
		{name: "flex on binds the global location", options: []BackendOption{WithVertexFlex()}, want: "global"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime, err := NewRuntime([]modelrouter.Route{route}, VertexBackend("", VertexConfig{ProjectID: "test-project"}, tc.options...))
			if err != nil {
				t.Fatal(err)
			}
			router, selection, err := runtime.Target(TargetConfig{Provider: route.Selection.Provider, Model: route.Selection.LogicalModel, Region: "us-central1"}).Resolve()
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			resolution, err := router.Resolve(selection)
			if err != nil {
				t.Fatalf("router Resolve: %v", err)
			}
			binding, err := resolution.BindGoogleGenAI(t.Context(), modelrouter.Requirements{})
			if err != nil {
				t.Fatalf("BindGoogleGenAI: %v", err)
			}
			if got := binding.ResourceLabels()["region"]; got != tc.want {
				t.Errorf("region label: got = %q, want = %q", got, tc.want)
			}
		})
	}
}

// TestVertexFlexAdapterRefusesGemini4 checks that the Flex adapter refuses a
// plan for a model Flex PayGo does not serve before it builds a client, still
// binds Gemini 3 with the Flex headers, and that the Standard adapter still
// binds Gemini 4.
func TestVertexFlexAdapterRefusesGemini4(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name            string
		flex            bool
		logicalModel    string
		providerModelID string
		wantErr         bool
		wantFlexHeader  string
	}{
		{name: "flex binds gemini 3", flex: true, logicalModel: "gemini-3.8-flash", providerModelID: "gemini-3.8-flash", wantFlexHeader: "flex"},
		{name: "flex binds an alias whose provider id it serves", flex: true, logicalModel: "gemini-fast", providerModelID: "publishers/google/models/gemini-3.8-flash", wantFlexHeader: "flex"},
		{name: "flex refuses a gemini 3 model it does not list", flex: true, logicalModel: "gemini-3.8-pro", providerModelID: "gemini-3.8-pro", wantErr: true},
		{name: "flex refuses gemini 2.5", flex: true, logicalModel: "gemini-2.5-flash", providerModelID: "gemini-2.5-flash", wantErr: true},
		{name: "flex refuses gemini 4 neon", flex: true, logicalModel: "gemini-4-neon", providerModelID: "gemini-4-neon", wantErr: true},
		{name: "flex refuses gemini 4 hydrogen", flex: true, logicalModel: "gemini-4-hydrogen", providerModelID: "gemini-4-hydrogen", wantErr: true},
		{name: "flex refuses gemini 4 argon", flex: true, logicalModel: "gemini-4-argon", providerModelID: "gemini-4-argon", wantErr: true},
		{name: "flex refuses a publisher-qualified gemini 4 id", flex: true, logicalModel: "gemini-4-neon", providerModelID: "publishers/google/models/gemini-4-neon", wantErr: true},
		{name: "flex refuses a gemini 4 provider id behind a gemini 3 logical model", flex: true, logicalModel: "gemini-3.8-flash", providerModelID: "publishers/google/models/gemini-4-neon", wantErr: true},
		{name: "standard binds gemini 4", logicalModel: "gemini-4-neon", providerModelID: "gemini-4-neon"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			route := routedTestRoute(
				modelrouter.Selection{Provider: modelrouter.ProviderVertexAI, LogicalModel: tc.logicalModel},
				modelrouter.ProtocolGoogleGenAI,
				tc.providerModelID,
			)
			plan, err := mustRouteRegistry(t, route).Resolve(route.Selection)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			var got *genai.ClientConfig
			factory := func(_ context.Context, config *genai.ClientConfig) (*genai.Client, error) {
				got = config
				return &genai.Client{}, nil
			}
			var adapter GoogleGenAIAdapter
			if tc.flex {
				adapter, err = newVertexFlexGoogleGenAIAdapter("test-project", false, factory)
			} else {
				adapter, err = newVertexGoogleGenAIAdapter("test-project", "us-central1", factory)
			}
			if err != nil {
				t.Fatalf("adapter constructor: %v", err)
			}
			_, err = adapter(t.Context(), plan)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidBinding) {
					t.Fatalf("adapter: got err = %v, want ErrInvalidBinding", err)
				}
				if got != nil {
					t.Error("client factory was called for a refused plan")
				}
				return
			}
			if err != nil {
				t.Fatalf("adapter: %v", err)
			}
			if got == nil {
				t.Fatal("client factory was not called")
			}
			if h := got.HTTPOptions.Headers.Get("X-Vertex-AI-LLM-Shared-Request-Type"); h != tc.wantFlexHeader {
				t.Errorf("header X-Vertex-AI-LLM-Shared-Request-Type: got = %q, want = %q", h, tc.wantFlexHeader)
			}
		})
	}
}

// TestVertexBackendFlexRefusesGemini4Target checks agent construction on a
// Flex backend whose catalog declares both Gemini generations: the router
// builds, the Gemini 3 target constructs, and the Gemini 4 target fails with
// ErrInvalidBinding. The same Gemini 4 target constructs on a Standard backend.
func TestVertexBackendFlexRefusesGemini4Target(t *testing.T) {
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", fakeGoogleCredentials(t))

	alias := routedTestRoute(
		modelrouter.Selection{Provider: modelrouter.ProviderVertexAI, LogicalModel: "gemini-fast"},
		modelrouter.ProtocolGoogleGenAI,
		"publishers/google/models/gemini-3.8-flash",
	)
	routes := []modelrouter.Route{
		vertexRouterTestRoute(modelrouter.ProtocolGoogleGenAI, "gemini-3.8-flash"),
		vertexRouterTestRoute(modelrouter.ProtocolGoogleGenAI, "gemini-4-neon"),
		alias,
	}
	for _, tc := range []struct {
		name    string
		model   string
		options []BackendOption
		wantErr bool
	}{
		{name: "flex constructs gemini 3", model: "gemini-3.8-flash", options: []BackendOption{WithVertexFlex()}},
		{name: "flex constructs an alias whose provider id it serves", model: "gemini-fast", options: []BackendOption{WithVertexFlex()}},
		{name: "flex refuses gemini 4", model: "gemini-4-neon", options: []BackendOption{WithVertexFlex()}, wantErr: true},
		{name: "standard constructs gemini 4", model: "gemini-4-neon"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime, err := NewRuntime(routes, VertexBackend("", VertexConfig{ProjectID: "test-project"}, tc.options...))
			if err != nil {
				t.Fatal(err)
			}
			target := runtime.Target(TargetConfig{Provider: modelrouter.ProviderVertexAI, Model: tc.model, Region: "us-central1"})
			_, err = NewWithTarget[*testRequest](t.Context(), target, routedTestConfig(t))
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidBinding) {
					t.Fatalf("NewWithTarget: got err = %v, want ErrInvalidBinding", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("NewWithTarget: %v", err)
			}
		})
	}
}
