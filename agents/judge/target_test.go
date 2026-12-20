/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package judge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"chainguard.dev/driftlessaf/agents/executor/openai/chatcompletionexecutor"
	"chainguard.dev/driftlessaf/agents/metaagent"
	"chainguard.dev/driftlessaf/agents/modelrouter"
	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/openai/openai-go/v3"
	openaioption "github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"
	"google.golang.org/genai"
)

// TestNewWithTargetSendsTargetMaxTokens checks that a judge built from a
// target sends the target's output cap, and 8,192 when the target sets none.
func TestNewWithTargetSendsTargetMaxTokens(t *testing.T) {
	t.Parallel()
	for protocol, model := range map[modelrouter.Protocol]string{
		modelrouter.ProtocolAnthropicMessages:     "claude-sonnet-4-6",
		modelrouter.ProtocolGoogleGenAI:           "gemini-2.5-flash",
		modelrouter.ProtocolOpenAIChatCompletions: "gpt-6.1-terra",
		modelrouter.ProtocolOpenAIResponses:       "gpt-6.1-terra",
	} {
		for _, tc := range []struct {
			name      string
			targetCap int64
			want      int64
		}{
			{name: "no target cap", want: 8192},
			{name: "target cap", targetCap: 16000, want: 16000},
		} {
			t.Run(string(protocol)+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				const providerModelID = "judge-deployment"
				selection := modelrouter.Selection{Provider: "example-provider", LogicalModel: model}
				var got []int64
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
					var payload struct {
						MaxTokens           int64 `json:"max_tokens"`
						MaxCompletionTokens int64 `json:"max_completion_tokens"`
						MaxOutputTokens     int64 `json:"max_output_tokens"`
						GenerationConfig    struct {
							MaxOutputTokens int64 `json:"maxOutputTokens"`
						} `json:"generationConfig"`
					}
					if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
						t.Errorf("decoding request body: %v", err)
					}
					if protocol == modelrouter.ProtocolOpenAIChatCompletions {
						got = append(got, payload.MaxCompletionTokens)
						openAIToolCallReply(judgementArguments(StandaloneMode, 0.9))(w, len(got))
						return
					}
					if protocol == modelrouter.ProtocolOpenAIResponses {
						got = append(got, payload.MaxOutputTokens)
						responsesToolCallReply(judgementArguments(StandaloneMode, 0.9))(w, len(got))
						return
					}
					if protocol == modelrouter.ProtocolGoogleGenAI {
						got = append(got, payload.GenerationConfig.MaxOutputTokens)
						w.Header().Set("Content-Type", "application/json")
						_, _ = fmt.Fprintf(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":%q}]},"finishReason":"STOP"}]}`, judgementJSON(StandaloneMode))
						return
					}
					got = append(got, payload.MaxTokens)
					writeAnthropicJudgement(w, providerModelID, StandaloneMode)
				}))
				t.Cleanup(server.Close)

				registrations := targetTestRegistrations(t, selection.Provider, server)
				runtime, err := metaagent.NewRuntime(
					[]modelrouter.Route{judgeTestRoute(selection, protocol, providerModelID)},
					metaagent.NewAdapterBackend("", selection.Provider, func(string) (metaagent.AdapterRegistrations, error) {
						return registrations, nil
					}),
				)
				if err != nil {
					t.Fatal(err)
				}
				judgeInstance, err := NewWithTarget(t.Context(), runtime.Target(metaagent.TargetConfig{
					Provider: selection.Provider, Model: selection.LogicalModel, MaxTokens: tc.targetCap,
				}))
				if err != nil {
					t.Fatalf("NewWithTarget: %v", err)
				}
				if _, err := judgeInstance.Judge(t.Context(), judgeModeRequests()[2]); err != nil {
					t.Fatalf("Judge: %v", err)
				}
				if len(got) != 1 || got[0] != tc.want {
					t.Errorf("output caps sent: got = %v, want = [%d]", got, tc.want)
				}
			})
		}
	}
}

func TestNewWithTargetRejectsNegativeMaxTokens(t *testing.T) {
	t.Parallel()
	selection := modelrouter.Selection{Provider: "example-provider", LogicalModel: "claude-sonnet-4-6"}
	runtime, err := metaagent.NewRuntime(
		[]modelrouter.Route{judgeTestRoute(selection, modelrouter.ProtocolAnthropicMessages, "judge-deployment")},
		metaagent.NewAdapterBackend("", selection.Provider, func(string) (metaagent.AdapterRegistrations, error) {
			t.Error("adapter factory invoked for an invalid target")
			return metaagent.AdapterRegistrations{}, nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	_, err = NewWithTarget(t.Context(), runtime.Target(metaagent.TargetConfig{Provider: selection.Provider, Model: selection.LogicalModel, MaxTokens: -1}))
	if err == nil {
		t.Fatal("NewWithTarget succeeded with a negative cap")
	}
}

// targetTestRegistrations binds every judge protocol to server without
// credentials.
func targetTestRegistrations(t *testing.T, provider modelrouter.Provider, server *httptest.Server) metaagent.AdapterRegistrations {
	t.Helper()
	messages := anthropic.NewClient(
		option.WithoutEnvironmentDefaults(),
		option.WithAPIKey("explicit-route-token"),
		option.WithBaseURL(server.URL),
		option.WithMaxRetries(0),
	).Messages
	client, err := genai.NewClient(t.Context(), &genai.ClientConfig{
		Backend:     genai.BackendVertexAI,
		Project:     "routing-test-project",
		Location:    "us-central1",
		HTTPClient:  server.Client(),
		HTTPOptions: genai.HTTPOptions{BaseURL: server.URL},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	chat := openai.NewClient(
		openaioption.WithAPIKey("explicit-route-token"),
		openaioption.WithBaseURL(server.URL),
		openaioption.WithHTTPClient(server.Client()),
		openaioption.WithMaxRetries(0),
	)
	service := responses.NewResponseService(
		openaioption.WithBaseURL(server.URL),
		openaioption.WithHTTPClient(server.Client()),
		openaioption.WithMaxRetries(0),
	)
	return metaagent.AdapterRegistrations{
		AnthropicMessages: []metaagent.AnthropicMessagesRegistration{{
			Provider: provider,
			Adapter: func(_ context.Context, plan modelrouter.Plan) (metaagent.AnthropicMessagesBinding, error) {
				return metaagent.NewAnthropicMessagesBinding(plan, messages, nil)
			},
		}},
		GoogleGenAI: []metaagent.GoogleGenAIRegistration{{
			Provider: provider,
			Adapter: func(_ context.Context, plan modelrouter.Plan) (metaagent.GoogleGenAIBinding, error) {
				return metaagent.NewGoogleGenAIBinding(plan, client, nil)
			},
		}},
		OpenAIChatCompletions: []metaagent.OpenAIChatCompletionsRegistration{{
			Provider: provider,
			Adapter: func(_ context.Context, plan modelrouter.Plan) (metaagent.OpenAIChatCompletionsBinding, error) {
				return metaagent.NewOpenAIChatCompletionsBinding(plan, chat, chatcompletionexecutor.TokenLimitMaxCompletionTokens, nil)
			},
		}},
		OpenAIResponses: []metaagent.OpenAIResponsesRegistration{{
			Provider: provider,
			Adapter: func(_ context.Context, plan modelrouter.Plan) (metaagent.OpenAIResponsesBinding, error) {
				return metaagent.NewOpenAIResponsesBinding(plan, service, nil)
			},
		}},
	}
}
