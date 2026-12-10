/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metaagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"chainguard.dev/driftlessaf/agents/awsauth"
	"chainguard.dev/driftlessaf/agents/internal/bedrockruntime"
	"chainguard.dev/driftlessaf/agents/modelrouter"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/responses"
)

// TestBedrockServiceTierRequestField checks the service_tier field each Bedrock
// OpenAI-compatible adapter sends for its tier, and that it is absent when no
// tier is set.
func TestBedrockServiceTierRequestField(t *testing.T) {
	t.Parallel()
	for _, protocol := range []modelrouter.Protocol{modelrouter.ProtocolOpenAIChatCompletions, modelrouter.ProtocolOpenAIResponses} {
		for _, tc := range []struct {
			tier ServiceTier
			want any // nil means the field must be absent
		}{
			{tier: ""},
			{tier: ServiceTierStandard, want: "default"},
			{tier: ServiceTierFlex, want: "flex"},
		} {
			t.Run(fmt.Sprintf("%s/%q", protocol, tc.tier), func(t *testing.T) {
				t.Parallel()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					checkServiceTierField(t, r, tc.want)
					w.Header().Set("Content-Type", "application/json")
					if protocol == modelrouter.ProtocolOpenAIResponses {
						_, _ = io.WriteString(w, `{"id":"r","object":"response","status":"completed","output":[]}`)
						return
					}
					_, _ = io.WriteString(w, `{"id":"c","object":"chat.completion","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`)
				}))
				t.Cleanup(server.Close)
				factory := func(context.Context, awsauth.Config) (bedrockruntime.Client, error) {
					return &bedrockChatTestClient{Client: server.Client(), endpoint: server.URL}, nil
				}
				plan := bedrockErgoPlan(t, protocol)
				cfg := awsauth.Config{Region: "us-east-1"}
				if protocol == modelrouter.ProtocolOpenAIResponses {
					adapter, err := newBedrockOpenAIResponsesAdapter(cfg, tc.tier, factory)
					if err != nil {
						t.Fatal(err)
					}
					binding, err := adapter(t.Context(), plan)
					if err != nil {
						t.Fatalf("adapter: %v", err)
					}
					service := binding.Responses()
					if _, err := service.New(t.Context(), responses.ResponseNewParams{Model: plan.ProviderModelID()}); err != nil {
						t.Fatalf("response: %v", err)
					}
				} else {
					adapter, err := newBedrockOpenAIChatCompletionsAdapter(cfg, tc.tier, factory)
					if err != nil {
						t.Fatal(err)
					}
					binding, err := adapter(t.Context(), plan)
					if err != nil {
						t.Fatalf("adapter: %v", err)
					}
					client := binding.Client()
					if _, err := client.Chat.Completions.New(t.Context(), openai.ChatCompletionNewParams{
						Model: plan.ProviderModelID(), Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("hi")},
					}); err != nil {
						t.Fatalf("completion: %v", err)
					}
				}
			})
		}
	}
}

// TestBedrockServiceTierRefusedAtBinding checks that a Bedrock adapter
// configured for a tier refuses to bind a model the tier does not serve.
func TestBedrockServiceTierRefusedAtBinding(t *testing.T) {
	t.Parallel()
	factory := func(context.Context, awsauth.Config) (bedrockruntime.Client, error) {
		t.Error("the transport must not be built for a refused tier")
		return nil, errors.New("unreachable")
	}
	cfg := awsauth.Config{Region: "us-east-1"}
	chat, err := newBedrockOpenAIChatCompletionsAdapter(cfg, ServiceTierPriority, factory)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := chat(t.Context(), bedrockErgoPlan(t, modelrouter.ProtocolOpenAIChatCompletions)); !errors.Is(err, ErrInvalidBinding) || !errors.Is(err, ErrUnsupportedServiceTier) {
		t.Errorf("chat priority: got err = %v, want ErrInvalidBinding and ErrUnsupportedServiceTier", err)
	}
	resp, err := newBedrockOpenAIResponsesAdapter(cfg, ServiceTierFlex, factory)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resp(t.Context(), bedrockChatPlan(t, responsesRoute())); !errors.Is(err, ErrUnsupportedServiceTier) {
		t.Errorf("responses flex on a standard-only model: got err = %v, want ErrUnsupportedServiceTier", err)
	}
}

// TestBedrockBackendServiceTier checks that a Bedrock tier backend resolves a
// target its tier serves and refuses one it does not.
func TestBedrockBackendServiceTier(t *testing.T) {
	t.Parallel()
	ergo := bedrockErgoRoute(modelrouter.ProtocolOpenAIChatCompletions)
	gpt := bedrockChatRoute()
	runtime, err := NewRuntime([]modelrouter.Route{ergo, gpt}, BedrockBackend("bedrock-flex", awsauth.Config{Region: "us-east-1"}, WithServiceTier(ServiceTierFlex)))
	if err != nil {
		t.Fatal(err)
	}
	target := func(model string) Target {
		return runtime.Target(TargetConfig{Provider: modelrouter.ProviderAWSBedrock, Model: model, Region: "us-east-1", Backend: "bedrock-flex"})
	}
	router, selection, err := target(ergo.Selection.LogicalModel).Resolve()
	if err != nil {
		t.Fatalf("Resolve Ergo: %v", err)
	}
	if _, err := router.Resolve(selection); err != nil {
		t.Errorf("router Resolve Ergo: %v", err)
	}
	if _, err := router.Resolve(gpt.Selection); !errors.Is(err, modelrouter.ErrRouteNotFound) {
		t.Errorf("router Resolve standard-only model: got err = %v, want ErrRouteNotFound", err)
	}
	if _, _, err := target(gpt.Selection.LogicalModel).Resolve(); !errors.Is(err, ErrUnsupportedServiceTier) {
		t.Errorf("Resolve standard-only model: got err = %v, want ErrUnsupportedServiceTier", err)
	}
}

func bedrockErgoRoute(protocol modelrouter.Protocol) modelrouter.Route {
	route := bedrockChatRoute()
	route.Selection.LogicalModel = "ergo-1.0"
	route.Protocol = protocol
	route.ProviderModelID = "us.amazon.ergo-1.0"
	return route
}

func bedrockErgoPlan(t *testing.T, protocol modelrouter.Protocol) modelrouter.Plan {
	t.Helper()
	return bedrockChatPlan(t, bedrockErgoRoute(protocol))
}

// TestBedrockRouterSendsServiceTier checks that the Bedrock Runtime router
// hands its tier to each OpenAI-compatible adapter, so a resolved Flex route
// sends service_tier.
func TestBedrockRouterSendsServiceTier(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkServiceTierField(t, r, "flex")
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/openai/v1/responses" {
			_, _ = io.WriteString(w, `{"id":"r","object":"response","status":"completed","output":[]}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"c","object":"chat.completion","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`)
	}))
	t.Cleanup(server.Close)
	factory := func(context.Context, awsauth.Config) (bedrockruntime.Client, error) {
		return &bedrockChatTestClient{Client: server.Client(), endpoint: server.URL}, nil
	}
	chat := bedrockErgoRoute(modelrouter.ProtocolOpenAIChatCompletions)
	resp := bedrockErgoRoute(modelrouter.ProtocolOpenAIResponses)
	resp.Selection.LogicalModel = "ergo-1.0-responses"
	backend := bedrockBackend("bedrock-flex", awsauth.Config{Region: "us-east-1"}, factory, WithServiceTier(ServiceTierFlex))
	router, err := backend.build(backend.region(""), []modelrouter.Route{chat, resp})
	if err != nil {
		t.Fatal(err)
	}

	resolution, err := router.Resolve(chat.Selection)
	if err != nil {
		t.Fatalf("Resolve chat: %v", err)
	}
	chatBinding, err := resolution.bindOpenAIChatCompletions(t.Context(), modelrouter.Requirements{})
	if err != nil {
		t.Fatalf("bindOpenAIChatCompletions: %v", err)
	}
	client := chatBinding.Client()
	if _, err := client.Chat.Completions.New(t.Context(), openai.ChatCompletionNewParams{
		Model: chat.ProviderModelID, Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("hi")},
	}); err != nil {
		t.Fatalf("completion: %v", err)
	}

	resolution, err = router.Resolve(resp.Selection)
	if err != nil {
		t.Fatalf("Resolve responses: %v", err)
	}
	respBinding, err := resolution.bindOpenAIResponses(t.Context(), modelrouter.Requirements{})
	if err != nil {
		t.Fatalf("bindOpenAIResponses: %v", err)
	}
	service := respBinding.Responses()
	if _, err := service.New(t.Context(), responses.ResponseNewParams{Model: resp.ProviderModelID}); err != nil {
		t.Fatalf("response: %v", err)
	}
}

// checkServiceTierField reports an error unless r's JSON body carries want as
// service_tier, or omits the field when want is nil.
func checkServiceTierField(t *testing.T, r *http.Request, want any) {
	t.Helper()
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Errorf("decoding request: %v", err)
		return
	}
	got, present := body["service_tier"]
	if want == nil {
		if present {
			t.Errorf("service_tier: got = %v, want the field absent", got)
		}
		return
	}
	if got != want {
		t.Errorf("service_tier: got = %v, want = %v", got, want)
	}
}
