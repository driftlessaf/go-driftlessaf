/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metaagent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/awsauth"
	"chainguard.dev/driftlessaf/agents/modelrouter"
	"chainguard.dev/driftlessaf/agents/openaiauth"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"github.com/google/go-cmp/cmp"
)

func openAITierRoute(model string) modelrouter.Route {
	route := openAIDirectRoute()
	route.Selection.LogicalModel, route.ProviderModelID = model, model
	return route
}

func TestCheckServiceTierOpenAI(t *testing.T) {
	t.Parallel()
	models := []string{"gpt-6.1-terra", "gpt-6-luna", "gpt-6.2-astra", "gpt-6.2-sol", "gpt-5.5"}
	var routes []modelrouter.Route
	for _, model := range models {
		routes = append(routes, openAITierRoute(model))
	}
	chat := routedTestRoute(modelrouter.Selection{Provider: modelrouter.ProviderOpenAI, LogicalModel: "gpt-6.1-terra-chat"}, modelrouter.ProtocolOpenAIChatCompletions, "gpt-6.1-terra")
	bedrock := routedTestRoute(modelrouter.Selection{Provider: modelrouter.ProviderAWSBedrock, LogicalModel: "gpt-6.1-terra"}, modelrouter.ProtocolOpenAIResponses, "gpt-6.1-terra")
	registry := mustRouteRegistry(t, append(routes, chat, bedrock)...)

	for _, tc := range []struct {
		name    string
		tier    ServiceTier
		route   modelrouter.Route
		wantErr bool
	}{
		{name: "standard serves GPT-6.2 Astra", tier: ServiceTierStandard, route: openAITierRoute("gpt-6.2-astra")},
		{name: "flex serves GPT-6.1 Terra", tier: ServiceTierFlex, route: openAITierRoute("gpt-6.1-terra")},
		{name: "flex serves GPT-5.5", tier: ServiceTierFlex, route: openAITierRoute("gpt-5.5")},
		{name: "flex refuses GPT-6.2 Astra", tier: ServiceTierFlex, route: openAITierRoute("gpt-6.2-astra"), wantErr: true},
		{name: "flex refuses GPT-6.2 Sol", tier: ServiceTierFlex, route: openAITierRoute("gpt-6.2-sol"), wantErr: true},
		{name: "flex refuses OpenAI Chat Completions", tier: ServiceTierFlex, route: chat, wantErr: true},
		{name: "flex refuses a Bedrock-hosted model", tier: ServiceTierFlex, route: bedrock, wantErr: true},
		{name: "deferred serves GPT-6.2 Astra", tier: ServiceTierDeferred, route: openAITierRoute("gpt-6.2-astra")},
		{name: "deferred serves GPT-6.2 Sol", tier: ServiceTierDeferred, route: openAITierRoute("gpt-6.2-sol")},
		{name: "deferred serves GPT-6.1 Terra", tier: ServiceTierDeferred, route: openAITierRoute("gpt-6.1-terra")},
		{name: "deferred serves GPT-6 Luna", tier: ServiceTierDeferred, route: openAITierRoute("gpt-6-luna")},
		{name: "deferred refuses GPT-5.5", tier: ServiceTierDeferred, route: openAITierRoute("gpt-5.5"), wantErr: true},
		{name: "deferred refuses a Bedrock-hosted model", tier: ServiceTierDeferred, route: bedrock, wantErr: true},
		{name: "batch refuses OpenAI", tier: ServiceTierBatch, route: openAITierRoute("gpt-6.1-terra"), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			plan, err := registry.Resolve(tc.route.Selection)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			err = checkServiceTier(tc.tier, plan)
			if tc.wantErr != errors.Is(err, ErrUnsupportedServiceTier) || (!tc.wantErr && err != nil) {
				t.Errorf("checkServiceTier: got err = %v, want error = %t", err, tc.wantErr)
			}
		})
	}
}

func TestOpenAIBackendOptions(t *testing.T) {
	t.Parallel()
	cfg := openaiauth.Config{IdentityProviderID: "idp_x", ServiceAccountID: "sa"}
	routes := []modelrouter.Route{openAITierRoute("gpt-6.1-terra"), openAITierRoute("gpt-6.2-astra")}
	for _, tc := range []struct {
		name    string
		backend Backend
		model   string
		wantIs  error
		wantErr string
	}{
		{name: "flex serves a listed model", backend: OpenAIBackend("tier", cfg, WithServiceTier(ServiceTierFlex)), model: "gpt-6.1-terra"},
		{name: "flex refuses GPT-6.2 Astra", backend: OpenAIBackend("tier", cfg, WithServiceTier(ServiceTierFlex)), model: "gpt-6.2-astra", wantIs: ErrUnsupportedServiceTier},
		{name: "flex with fallback", backend: OpenAIBackend("tier", cfg, WithServiceTier(ServiceTierFlex), WithOpenAIFlexStandardFallback()), model: "gpt-6.1-terra"},
		{name: "deferred with a window", backend: OpenAIBackend("tier", cfg, WithServiceTier(ServiceTierDeferred), WithOpenAICompletionWindow(OpenAICompletionWindow8h)), model: "gpt-6.2-astra"},
		{name: "fallback needs flex", backend: OpenAIBackend("tier", cfg, WithOpenAIFlexStandardFallback()), model: "gpt-6.1-terra", wantErr: "requires WithServiceTier(ServiceTierFlex)"},
		{name: "fallback needs flex, not standard", backend: OpenAIBackend("tier", cfg, WithServiceTier(ServiceTierStandard), WithOpenAIFlexStandardFallback()), model: "gpt-6.1-terra", wantErr: "requires WithServiceTier(ServiceTierFlex)"},
		{name: "deferred needs a window", backend: OpenAIBackend("tier", cfg, WithServiceTier(ServiceTierDeferred)), model: "gpt-6.1-terra", wantErr: "require each other"},
		{name: "a window needs deferred", backend: OpenAIBackend("tier", cfg, WithServiceTier(ServiceTierFlex), WithOpenAICompletionWindow(OpenAICompletionWindow2h)), model: "gpt-6.1-terra", wantErr: "require each other"},
		{name: "unknown window", backend: OpenAIBackend("tier", cfg, WithServiceTier(ServiceTierDeferred), WithOpenAICompletionWindow("4h")), model: "gpt-6.1-terra", wantErr: `"4h"`},
		{name: "vertex flex", backend: OpenAIBackend("tier", cfg, WithVertexFlex()), model: "gpt-6.1-terra", wantErr: "accept only"},
		{name: "vertex flex fallback", backend: OpenAIBackend("tier", cfg, WithServiceTier(ServiceTierFlex), WithVertexFlexStandardFallback()), model: "gpt-6.1-terra", wantErr: "accept only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runtime, err := NewRuntime(routes, tc.backend)
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = runtime.Target(TargetConfig{Provider: modelrouter.ProviderOpenAI, Model: tc.model, Backend: "tier"}).Resolve()
			switch {
			case tc.wantIs == nil && tc.wantErr == "":
				if err != nil {
					t.Fatalf("Resolve: %v", err)
				}
			case err == nil:
				t.Fatal("Resolve: got = nil, want an error")
			case tc.wantIs != nil && !errors.Is(err, tc.wantIs):
				t.Errorf("Resolve: got err = %v, want errors.Is %v", err, tc.wantIs)
			case !strings.Contains(err.Error(), tc.wantErr):
				t.Errorf("Resolve: got err = %q, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

func TestOtherBackendsRefuseOpenAIOptions(t *testing.T) {
	t.Parallel()
	options := []BackendOption{WithServiceTier(ServiceTierFlex), WithOpenAIFlexStandardFallback()}
	for name, backend := range map[string]Backend{
		"bedrock": BedrockBackend("tier", awsauth.Config{Region: "us-east-1"}, options...),
		"vertex":  VertexBackend("tier", VertexConfig{ProjectID: "test-project"}, options...),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := backend.build("us-east-1", nil); err == nil || !strings.Contains(err.Error(), "require an OpenAI backend") {
				t.Errorf("build: got err = %v, want a refusal of the OpenAI option", err)
			}
		})
	}
}

// tierOpenAI answers Responses API requests with handle and everything else,
// the token exchange, with the wrapped fake.
type tierOpenAI struct {
	*fakeOpenAI
	handle http.HandlerFunc
}

// RoundTrip implements http.RoundTripper.
func (f *tierOpenAI) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "api.openai.com" {
		return f.fakeOpenAI.RoundTrip(r)
	}
	w := httptest.NewRecorder()
	f.handle(w, r.WithContext(r.Context()))
	resp := w.Result()
	resp.Request = r
	return resp, nil
}

// apiCall is one request the fake Responses API received.
type apiCall struct {
	method, path string
	body         map[string]any
	noBody       bool
}

type apiLog struct {
	mu    sync.Mutex
	calls []apiCall
}

func (l *apiLog) record(t *testing.T, r *http.Request) apiCall {
	t.Helper()
	call := apiCall{method: r.Method, path: strings.TrimPrefix(r.URL.Path, "/v1")}
	var raw []byte
	if r.Body != nil {
		raw, _ = io.ReadAll(r.Body)
	}
	call.noBody = len(raw) == 0
	if !call.noBody {
		if err := json.Unmarshal(raw, &call.body); err != nil {
			t.Errorf("decoding %s body: %v", r.URL.Path, err)
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, call)
	return call
}

func (l *apiLog) all() []apiCall {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]apiCall(nil), l.calls...)
}

const tierResponseID = "resp_00000000000000000000000000000002"

// tierResponse is a Responses object whose output submits a result.
func tierResponse(status string) map[string]any {
	return tierResponseAt(status, "default")
}

// tierResponseAt is tierResponse as served on tier.
func tierResponseAt(status, tier string) map[string]any {
	response := map[string]any{"id": tierResponseID, "status": status, "output": []any{}, "service_tier": tier}
	if status == "completed" {
		response["output"] = []any{map[string]any{"type": "function_call", "id": "fc-1", "call_id": "call-1", "name": "submit_result", "arguments": `{"reasoning":"complete","result":{"answer":"done"}}`, "status": "completed"}}
		response["usage"] = map[string]any{"input_tokens": 7, "output_tokens": 3}
	}
	return response
}

func writeTierJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeTierStream(w http.ResponseWriter, tier string) {
	w.Header().Set("Content-Type", "text/event-stream")
	b, _ := json.Marshal(map[string]any{"type": "response.completed", "response": tierResponseAt("completed", tier)})
	_, _ = w.Write([]byte("event: response.completed\ndata: " + string(b) + "\n\n"))
}

// runTierAgent builds one agent for model on an adapter serving serving
// against handle, and runs it under ctx.
func runTierAgent(t *testing.T, ctx context.Context, model string, serving openAIServing, handle http.HandlerFunc) (*basetenTestResponse, error) {
	t.Helper()
	fakeGoogleIDTokenADC(t)
	transport := &tierOpenAI{fakeOpenAI: newFakeOpenAI(t), handle: handle}
	adapter, err := newOpenAIDirectResponsesAdapter(openaiauth.Config{IdentityProviderID: "idp_" + rand.Text(), ServiceAccountID: "sa"}, transport, serving)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := NewOpenAIResponsesAdapterRegistry(OpenAIResponsesRegistration{Provider: modelrouter.ProviderOpenAI, Adapter: adapter})
	if err != nil {
		t.Fatal(err)
	}
	route := openAITierRoute(model)
	router := mustRouter(t, mustRouteRegistry(t, route), AdapterRegistries{OpenAIResponses: registry})
	agent, err := NewRouted[*testRequest](ctx, router, route.Selection, routedTestConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	return agent.Execute(ctx, &testRequest{}, toolcall.EmptyTools{})
}

func TestOpenAIFlexRequest(t *testing.T) {
	var log apiLog
	got, err := runTierAgent(t, t.Context(), "gpt-6.1-terra", openAIServing{tier: ServiceTierFlex}, func(w http.ResponseWriter, r *http.Request) {
		log.record(t, r)
		writeTierStream(w, "flex")
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Answer != "done" {
		t.Errorf("answer = %q, want done", got.Answer)
	}
	calls := log.all()
	if len(calls) != 1 || calls[0].body["service_tier"] != "flex" || calls[0].body["stream"] != true || calls[0].body["store"] != false {
		t.Fatalf("flex request = %+v", calls)
	}
}

func TestOpenAIFlexFallback(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fallback  bool
		wantTiers []any
		wantErr   bool
	}{
		{name: "opted in", fallback: true, wantTiers: []any{"flex", "flex", "flex", "default"}},
		{name: "not opted in", wantTiers: []any{"flex", "flex", "flex"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log apiLog
			serving := openAIServing{tier: ServiceTierFlex, flexFallback: tc.fallback}
			_, err := runTierAgent(t, t.Context(), "gpt-6.1-terra", serving, func(w http.ResponseWriter, r *http.Request) {
				if log.record(t, r).body["service_tier"] == "flex" {
					writeTierJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]any{"message": "Resource Unavailable", "type": "resource_unavailable", "code": "resource_unavailable"}})
					return
				}
				writeTierStream(w, "default")
			})
			if (err != nil) != tc.wantErr {
				t.Fatalf("Execute error = %v, want error = %t", err, tc.wantErr)
			}
			var tiers []any
			for _, call := range log.all() {
				tiers = append(tiers, call.body["service_tier"])
			}
			if diff := cmp.Diff(tc.wantTiers, tiers); diff != "" {
				t.Errorf("service tiers (-want, +got):\n%s", diff)
			}
		})
	}
}

func TestOpenAIBackgroundWindow(t *testing.T) {
	for _, window := range []OpenAICompletionWindow{OpenAICompletionWindow2h, OpenAICompletionWindow8h} {
		t.Run(string(window), func(t *testing.T) {
			var log apiLog
			polls := 0
			serving := openAIServing{tier: ServiceTierDeferred, window: window, pollInterval: time.Millisecond}
			got, err := runTierAgent(t, t.Context(), "gpt-6.2-astra", serving, func(w http.ResponseWriter, r *http.Request) {
				call := log.record(t, r)
				switch {
				case call.method == http.MethodPost && call.path == "/responses":
					writeTierJSON(w, http.StatusOK, tierResponse("queued"))
				case call.method == http.MethodGet && call.path == "/responses/"+tierResponseID:
					if polls++; polls < 3 {
						writeTierJSON(w, http.StatusOK, tierResponse("in_progress"))
						return
					}
					writeTierJSON(w, http.StatusOK, tierResponse("completed"))
				default:
					t.Errorf("unexpected %s %s", call.method, call.path)
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			if got.Answer != "done" {
				t.Errorf("answer = %q, want done", got.Answer)
			}
			calls := log.all()
			if len(calls) != 4 {
				t.Fatalf("calls = %d, want one create and three polls", len(calls))
			}
			for _, call := range calls[1:] {
				if !call.noBody {
					t.Errorf("%s %s sent a body: %v", call.method, call.path, call.body)
				}
			}
			body := calls[0].body
			if body["background"] != true || body["service_tier"] != "default" || body["store"] != false {
				t.Errorf("create body: background=%v service_tier=%v store=%v", body["background"], body["service_tier"], body["store"])
			}
			if _, ok := body["stream"]; ok {
				t.Error("create body set stream")
			}
			if diff := cmp.Diff(map[string]any{"completion_window": string(window)}, body["background_options"]); diff != "" {
				t.Errorf("background_options (-want, +got):\n%s", diff)
			}
		})
	}
}

// TestOpenAIBackendRunsTier sends public options through OpenAIBackend to the
// executor, and checks what reaches the wire and the trace.
func TestOpenAIBackendRunsTier(t *testing.T) {
	flexUnavailable := func(w http.ResponseWriter) {
		writeTierJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]any{"message": "Resource Unavailable", "type": "resource_unavailable", "code": "resource_unavailable"}})
	}
	for _, tc := range []struct {
		name         string
		model        string
		options      []BackendOption
		respond      func(w http.ResponseWriter, call apiCall)
		wantTiers    []any
		wantWindow   any
		wantTier     string
		wantMode     string
		wantNoStream bool
	}{
		{
			name:  "deferred 8h",
			model: "gpt-6.2-astra",
			options: []BackendOption{
				WithServiceTier(ServiceTierDeferred), WithOpenAICompletionWindow(OpenAICompletionWindow8h),
			},
			// A completed create response needs no poll.
			respond:      func(w http.ResponseWriter, _ apiCall) { writeTierJSON(w, http.StatusOK, tierResponse("completed")) },
			wantTiers:    []any{"default"},
			wantWindow:   map[string]any{"completion_window": "8h"},
			wantTier:     "default",
			wantMode:     "background_8h",
			wantNoStream: true,
		},
		{
			name:    "flex falls back",
			model:   "gpt-6.1-terra",
			options: []BackendOption{WithServiceTier(ServiceTierFlex), WithOpenAIFlexStandardFallback()},
			respond: func(w http.ResponseWriter, call apiCall) {
				if call.body["service_tier"] == "flex" {
					flexUnavailable(w)
					return
				}
				writeTierStream(w, "default")
			},
			wantTiers: []any{"flex", "flex", "flex", "default"},
			wantTier:  "default",
		},
		{
			name:      "flex served",
			model:     "gpt-6.1-terra",
			options:   []BackendOption{WithServiceTier(ServiceTierFlex), WithOpenAIFlexStandardFallback()},
			respond:   func(w http.ResponseWriter, _ apiCall) { writeTierStream(w, "flex") },
			wantTiers: []any{"flex"},
			wantTier:  "flex",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeGoogleIDTokenADC(t)
			var log apiLog
			transport := &tierOpenAI{fakeOpenAI: newFakeOpenAI(t), handle: func(w http.ResponseWriter, r *http.Request) {
				tc.respond(w, log.record(t, r))
			}}
			cfg := openaiauth.Config{IdentityProviderID: "idp_" + rand.Text(), ServiceAccountID: "sa"}
			routes := []modelrouter.Route{openAITierRoute(tc.model)}
			runtime, err := NewRuntime(routes, openAIBackend("tier", cfg, transport, tc.options...))
			if err != nil {
				t.Fatal(err)
			}
			router, selection, err := runtime.Target(TargetConfig{Provider: modelrouter.ProviderOpenAI, Model: tc.model, Backend: "tier"}).Resolve()
			if err != nil {
				t.Fatal(err)
			}
			agent, err := NewRouted[*testRequest](t.Context(), router, selection, routedTestConfig(t))
			if err != nil {
				t.Fatal(err)
			}
			tracer := &basetenRecordingTracer{}
			got, err := agent.Execute(agenttrace.WithTracer[*basetenTestResponse](t.Context(), tracer), &testRequest{}, toolcall.EmptyTools{})
			if err != nil {
				t.Fatal(err)
			}
			if got.Answer != "done" {
				t.Errorf("answer = %q, want done", got.Answer)
			}
			var tiers []any
			for _, call := range log.all() {
				tiers = append(tiers, call.body["service_tier"])
			}
			if diff := cmp.Diff(tc.wantTiers, tiers); diff != "" {
				t.Errorf("service tiers (-want, +got):\n%s", diff)
			}
			create := log.all()[0].body
			if (create["background"] == true) != (tc.wantWindow != nil) {
				t.Errorf("create background = %v, want it set = %t", create["background"], tc.wantWindow != nil)
			}
			if diff := cmp.Diff(tc.wantWindow, create["background_options"]); diff != "" {
				t.Errorf("background_options (-want, +got):\n%s", diff)
			}
			if _, streamed := create["stream"]; streamed == tc.wantNoStream {
				t.Errorf("create set stream = %t, want %t", streamed, !tc.wantNoStream)
			}
			if len(tracer.traces) != 1 || len(tracer.traces[0].Turns) != 1 {
				t.Fatalf("traces = %+v, want one trace with one turn", tracer.traces)
			}
			turn := tracer.traces[0].Turns[0]
			if turn.ServiceTier != tc.wantTier || turn.InferenceMode != tc.wantMode {
				t.Errorf("served tier and mode = %q, %q, want %q, %q", turn.ServiceTier, turn.InferenceMode, tc.wantTier, tc.wantMode)
			}
		})
	}
}

func TestOpenAIBackgroundAbandoned(t *testing.T) {
	var log apiLog
	// The run ends at its first poll, after the create call has returned an
	// ID, rather than on a timer that a slow create call could outlast.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	serving := openAIServing{tier: ServiceTierDeferred, window: OpenAICompletionWindow2h, pollInterval: time.Millisecond}
	_, err := runTierAgent(t, ctx, "gpt-6.2-astra", serving, func(w http.ResponseWriter, r *http.Request) {
		call := log.record(t, r)
		if call.method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/responses") {
			writeTierJSON(w, http.StatusOK, tierResponse("queued"))
			return
		}
		if call.method == http.MethodGet {
			cancel()
		}
		writeTierJSON(w, http.StatusOK, tierResponse("in_progress"))
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Execute error = %v, want context canceled", err)
	}
	var cancelled bool
	for _, call := range log.all() {
		if call.method == http.MethodPost && call.path == "/responses/"+tierResponseID+"/cancel" {
			cancelled = true
			if !call.noBody {
				t.Errorf("cancel sent a body: %v", call.body)
			}
		}
	}
	if !cancelled {
		t.Error("the pending response was not cancelled")
	}
}

func TestBodylessOperation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, method, path string
		wantBody           bool
	}{
		{name: "create", method: http.MethodPost, path: "/v1/responses", wantBody: true},
		{name: "compact", method: http.MethodPost, path: "/v1/responses/compact", wantBody: true},
		{name: "input token count", method: http.MethodPost, path: "/v1/responses/input_tokens", wantBody: true},
		{name: "poll", method: http.MethodGet, path: "/v1/responses/" + tierResponseID},
		{name: "cancel", method: http.MethodPost, path: "/v1/responses/" + tierResponseID + "/cancel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req, err := http.NewRequestWithContext(t.Context(), tc.method, "https://api.openai.com"+tc.path, strings.NewReader(`{"model":"m"}`))
			if err != nil {
				t.Fatal(err)
			}
			var got []byte
			resp, err := bodylessOperation(req, func(r *http.Request) (*http.Response, error) {
				got, _ = io.ReadAll(r.Body)
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if (len(got) > 0) != tc.wantBody {
				t.Errorf("body = %q, want a body = %t", got, tc.wantBody)
			}
		})
	}
}
