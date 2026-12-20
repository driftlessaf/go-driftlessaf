/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package evalcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/google/go-cmp/cmp"
	"github.com/openai/openai-go/v3"
	openaioption "github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"
	"google.golang.org/genai"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/evals"
	"chainguard.dev/driftlessaf/agents/executor/openai/chatcompletionexecutor"
	"chainguard.dev/driftlessaf/agents/judge"
	"chainguard.dev/driftlessaf/agents/metaagent"
	"chainguard.dev/driftlessaf/agents/modelrouter"
)

// routedJudgeTestRoute builds a minimal route for NewRoutedJudge tests.
func routedJudgeTestRoute(selection modelrouter.Selection, protocol modelrouter.Protocol, providerModelID string) modelrouter.Route {
	attribution := modelrouter.Attribution{
		ProviderName: "example." + string(selection.Provider),
		LegacySystem: "example." + string(selection.Provider),
	}
	if selection.Provider == modelrouter.ProviderVertexAI {
		attribution = modelrouter.Attribution{ProviderName: "gcp.vertex_ai", LegacySystem: "google.vertex"}
	}
	if selection.Provider == modelrouter.ProviderAnthropic {
		attribution = modelrouter.Attribution{ProviderName: "anthropic", LegacySystem: "anthropic"}
	}
	return modelrouter.Route{
		Selection:       selection,
		Protocol:        protocol,
		ProviderModelID: providerModelID,
		Attribution:     attribution,
		Capabilities: modelrouter.Capabilities{
			SamplingParameters:  true,
			PromptCaching:       true,
			ToolCalling:         true,
			TerminalSubmission:  true,
			MaximumOutputTokens: true,
		},
	}
}

// mustRoutedJudgeRouter constructs a Router for NewRoutedJudge tests.
func mustRoutedJudgeRouter(t *testing.T, routes []modelrouter.Route, adapters metaagent.AdapterRegistries) *metaagent.Router {
	t.Helper()
	registry, err := modelrouter.NewRegistry(routes...)
	if err != nil {
		t.Fatalf("modelrouter.NewRegistry: %v", err)
	}
	router, err := metaagent.NewRouter(registry, adapters)
	if err != nil {
		t.Fatalf("metaagent.NewRouter: %v", err)
	}
	return router
}

func mustAnthropicAdapters(t *testing.T, registrations ...metaagent.AnthropicMessagesRegistration) *metaagent.AnthropicMessagesAdapterRegistry {
	t.Helper()
	registry, err := metaagent.NewAnthropicMessagesAdapterRegistry(registrations...)
	if err != nil {
		t.Fatalf("metaagent.NewAnthropicMessagesAdapterRegistry: %v", err)
	}
	return registry
}

func mustGoogleAdapters(t *testing.T, registrations ...metaagent.GoogleGenAIRegistration) *metaagent.GoogleGenAIAdapterRegistry {
	t.Helper()
	registry, err := metaagent.NewGoogleGenAIAdapterRegistry(registrations...)
	if err != nil {
		t.Fatalf("metaagent.NewGoogleGenAIAdapterRegistry: %v", err)
	}
	return registry
}

func mustOpenAIAdapters(t *testing.T, registrations ...metaagent.OpenAIChatCompletionsRegistration) *metaagent.OpenAIChatCompletionsAdapterRegistry {
	t.Helper()
	registry, err := metaagent.NewOpenAIChatCompletionsAdapterRegistry(registrations...)
	if err != nil {
		t.Fatalf("metaagent.NewOpenAIChatCompletionsAdapterRegistry: %v", err)
	}
	return registry
}

// writeAnthropicJudgementSSE writes a minimal Anthropic SSE response for a judge judgement.
func writeAnthropicJudgementSSE(w http.ResponseWriter, model string, mode judge.JudgmentMode) {
	body := fmt.Sprintf(`{"mode":%q,"score":0.9,"reasoning":"route verified","suggestions":[]}`, mode)
	events := []string{
		fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant","content":[],"model":%q,"stop_reason":null,"usage":{"input_tokens":3,"output_tokens":1}}}`, model),
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":%q}}`, body),
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`,
		`{"type":"message_stop"}`,
	}
	w.Header().Set("Content-Type", "text/event-stream")
	for _, event := range events {
		var typed struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal([]byte(event), &typed)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typed.Type, event)
	}
}

func TestNewRoutedJudgeRejectsNilRouterAndUnknownSelection(t *testing.T) {
	t.Parallel()

	selection := modelrouter.Selection{Provider: modelrouter.ProviderAnthropic, LogicalModel: "claude-sonnet-4-6"}
	if _, err := NewRoutedJudge(t.Context(), nil, selection); !errors.Is(err, metaagent.ErrInvalidRouter) {
		t.Fatalf("NewRoutedJudge with nil router error = %v, want ErrInvalidRouter", err)
	}
	router := mustRoutedJudgeRouter(t, nil, metaagent.AdapterRegistries{})
	if _, err := NewRoutedJudge(t.Context(), router, selection); !errors.Is(err, modelrouter.ErrRouteNotFound) {
		t.Fatalf("NewRoutedJudge with unknown selection error = %v, want ErrRouteNotFound", err)
	}
}

// gradeRecorder is an evals.Observer that keeps what an eval reports.
type gradeRecorder struct {
	grades   []recordedGrade
	failures []string
}

type recordedGrade struct {
	Score     float64
	Reasoning string
}

var _ evals.Observer = (*gradeRecorder)(nil)

func (r *gradeRecorder) Grade(score float64, reasoning string) {
	r.grades = append(r.grades, recordedGrade{Score: score, Reasoning: reasoning})
}
func (r *gradeRecorder) Fail(message string) { r.failures = append(r.failures, message) }
func (r *gradeRecorder) Log(string)          {}
func (r *gradeRecorder) Increment()          {}
func (r *gradeRecorder) Total() int64        { return 0 }

func TestNewRoutedJudgeOpenAIGradesATrace(t *testing.T) {
	t.Parallel()

	const (
		providerModelID = "openai-deployment-test"
		logicalModelID  = "gpt-6.1-terra"
	)
	selection := modelrouter.Selection{Provider: modelrouter.ProviderOpenAI, LogicalModel: logicalModelID}
	arguments := fmt.Sprintf(`{"mode":%q,"score":0.9,"reasoning":"route verified","suggestions":[]}`, judge.StandaloneMode)
	for _, tc := range []struct {
		protocol modelrouter.Protocol
		// reply writes the provider's submit_result call.
		reply func(http.ResponseWriter)
		// adapters binds a client of server on the protocol.
		adapters func(t *testing.T, server *httptest.Server) metaagent.AdapterRegistries
	}{{
		protocol: modelrouter.ProtocolOpenAIChatCompletions,
		reply: func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"id":"chatcmpl-test","object":"chat.completion","created":1,"model":%q,"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call_test","type":"function","function":{"name":"submit_result","arguments":%q}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`, providerModelID, arguments)
		},
		adapters: func(t *testing.T, server *httptest.Server) metaagent.AdapterRegistries {
			client := openai.NewClient(
				openaioption.WithAPIKey("test-token"),
				openaioption.WithBaseURL(server.URL),
				openaioption.WithHTTPClient(server.Client()),
				openaioption.WithMaxRetries(0),
			)
			return metaagent.AdapterRegistries{OpenAIChatCompletions: mustOpenAIAdapters(t, metaagent.OpenAIChatCompletionsRegistration{
				Provider: selection.Provider,
				Adapter: func(_ context.Context, plan modelrouter.Plan) (metaagent.OpenAIChatCompletionsBinding, error) {
					return metaagent.NewOpenAIChatCompletionsBinding(plan, client, chatcompletionexecutor.TokenLimitMaxCompletionTokens, nil)
				},
			})}
		},
	}, {
		protocol: modelrouter.ProtocolOpenAIResponses,
		reply: func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "event: response.completed\ndata: %s\n\n", fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp-test","object":"response","status":"completed","model":%q,"output":[{"type":"function_call","id":"fc-test","call_id":"call_test","name":"submit_result","arguments":%q,"status":"completed"}],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}}`, providerModelID, arguments))
		},
		adapters: func(t *testing.T, server *httptest.Server) metaagent.AdapterRegistries {
			service := responses.NewResponseService(
				openaioption.WithBaseURL(server.URL),
				openaioption.WithHTTPClient(server.Client()),
				openaioption.WithMaxRetries(0),
			)
			registry, err := metaagent.NewOpenAIResponsesAdapterRegistry(metaagent.OpenAIResponsesRegistration{
				Provider: selection.Provider,
				Adapter: func(_ context.Context, plan modelrouter.Plan) (metaagent.OpenAIResponsesBinding, error) {
					return metaagent.NewOpenAIResponsesBinding(plan, service, nil)
				},
			})
			if err != nil {
				t.Fatalf("metaagent.NewOpenAIResponsesAdapterRegistry: %v", err)
			}
			return metaagent.AdapterRegistries{OpenAIResponses: registry}
		},
	}} {
		t.Run(string(tc.protocol), func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var models []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Model string `json:"model"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Errorf("decoding request body: %v", err)
				}
				mu.Lock()
				models = append(models, request.Model)
				mu.Unlock()
				tc.reply(w)
			}))
			t.Cleanup(server.Close)

			router := mustRoutedJudgeRouter(t, []modelrouter.Route{
				routedJudgeTestRoute(selection, tc.protocol, providerModelID),
			}, tc.adapters(t, server))
			judgeInstance, err := NewRoutedJudge(t.Context(), router, selection)
			if err != nil {
				t.Fatalf("NewRoutedJudge: %v", err)
			}
			recorder := &gradeRecorder{}
			judge.NewStandaloneEval[string](judgeInstance, "correctness")(recorder, &agenttrace.Trace[string]{Result: "test answer"})

			if diff := cmp.Diff([]recordedGrade{{Score: 0.9, Reasoning: "route verified"}}, recorder.grades); diff != "" {
				t.Errorf("grades (-want, +got):\n%s", diff)
			}
			if len(recorder.failures) != 0 {
				t.Errorf("failures: got = %v, want none", recorder.failures)
			}
			mu.Lock()
			defer mu.Unlock()
			if diff := cmp.Diff([]string{providerModelID}, models); diff != "" {
				t.Errorf("provider request models (-want, +got):\n%s", diff)
			}
		})
	}
}

func TestNewRoutedJudgeRejectsUnsupportedProtocolBeforeAdapter(t *testing.T) {
	t.Parallel()

	selection := modelrouter.Selection{Provider: "system-one-provider", LogicalModel: "hopper"}
	adapterCalls := 0
	adapters, err := metaagent.NewSystemOneAdapterRegistry(metaagent.SystemOneRegistration{
		Provider: selection.Provider,
		Adapter: func(context.Context, modelrouter.Plan) (metaagent.SystemOneBinding, error) {
			adapterCalls++
			return metaagent.SystemOneBinding{}, errors.New("must not be called")
		},
	})
	if err != nil {
		t.Fatalf("metaagent.NewSystemOneAdapterRegistry: %v", err)
	}
	router := mustRoutedJudgeRouter(t, []modelrouter.Route{
		routedJudgeTestRoute(selection, modelrouter.ProtocolSystemOne, "system-one-deployment"),
	}, metaagent.AdapterRegistries{SystemOne: adapters})

	_, err = NewRoutedJudge(t.Context(), router, selection)
	if err == nil || !strings.Contains(err.Error(), `protocol "typesafe-system-one" is not supported`) {
		t.Fatalf("NewRoutedJudge error = %v, want unsupported protocol", err)
	}
	if adapterCalls != 0 {
		t.Fatalf("adapter calls = %d, want 0", adapterCalls)
	}
}

func TestNewRoutedJudgeRejectsMissingCapabilityBeforeAdapter(t *testing.T) {
	t.Parallel()

	selection := modelrouter.Selection{Provider: modelrouter.ProviderAnthropic, LogicalModel: "claude-sonnet-4-6"}
	route := routedJudgeTestRoute(selection, modelrouter.ProtocolAnthropicMessages, "anthropic-deployment")
	route.Capabilities.MaximumOutputTokens = false
	adapterCalls := 0
	router := mustRoutedJudgeRouter(t, []modelrouter.Route{route}, metaagent.AdapterRegistries{
		AnthropicMessages: mustAnthropicAdapters(t, metaagent.AnthropicMessagesRegistration{
			Provider: selection.Provider,
			Adapter: func(context.Context, modelrouter.Plan) (metaagent.AnthropicMessagesBinding, error) {
				adapterCalls++
				return metaagent.AnthropicMessagesBinding{}, errors.New("must not be called")
			},
		}),
	})

	_, err := NewRoutedJudge(t.Context(), router, selection)
	if !errors.Is(err, modelrouter.ErrUnsupportedCapability) {
		t.Fatalf("NewRoutedJudge error = %v, want ErrUnsupportedCapability", err)
	}
	if adapterCalls != 0 {
		t.Fatalf("adapter calls = %d, want 0", adapterCalls)
	}
}

func TestNewRoutedJudgeDoesNotFallBackAfterSelectedAdapterFails(t *testing.T) {
	t.Parallel()

	const (
		selectedProvider modelrouter.Provider = "selected-provider"
		fallbackProvider modelrouter.Provider = "fallback-provider"
	)
	selection := modelrouter.Selection{Provider: selectedProvider, LogicalModel: "claude-sonnet-4-6"}
	wantErr := errors.New("selected provider authentication failed")
	selectedCalls, fallbackCalls := 0, 0
	router := mustRoutedJudgeRouter(t, []modelrouter.Route{
		routedJudgeTestRoute(selection, modelrouter.ProtocolAnthropicMessages, "selected-deployment"),
	}, metaagent.AdapterRegistries{
		AnthropicMessages: mustAnthropicAdapters(t,
			metaagent.AnthropicMessagesRegistration{
				Provider: selectedProvider,
				Adapter: func(context.Context, modelrouter.Plan) (metaagent.AnthropicMessagesBinding, error) {
					selectedCalls++
					return metaagent.AnthropicMessagesBinding{}, wantErr
				},
			},
			metaagent.AnthropicMessagesRegistration{
				Provider: fallbackProvider,
				Adapter: func(context.Context, modelrouter.Plan) (metaagent.AnthropicMessagesBinding, error) {
					fallbackCalls++
					return metaagent.AnthropicMessagesBinding{}, nil
				},
			},
		),
	})

	_, err := NewRoutedJudge(t.Context(), router, selection)
	if !errors.Is(err, wantErr) {
		t.Fatalf("NewRoutedJudge error = %v, want selected adapter error", err)
	}
	if selectedCalls != 1 || fallbackCalls != 0 {
		t.Fatalf("adapter calls = selected:%d fallback:%d, want 1,0", selectedCalls, fallbackCalls)
	}
}

func TestNewRoutedJudgeClaudeSucceeds(t *testing.T) {
	t.Parallel()

	const (
		providerModelID = "anthropic-deployment-test"
		logicalModelID  = "claude-sonnet-4-6"
	)
	selection := modelrouter.Selection{Provider: modelrouter.ProviderAnthropic, LogicalModel: logicalModelID}
	requestCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requestCount++
		writeAnthropicJudgementSSE(w, providerModelID, judge.StandaloneMode)
	}))
	t.Cleanup(server.Close)

	messages := anthropic.NewClient(
		option.WithoutEnvironmentDefaults(),
		option.WithAPIKey("test-token"),
		option.WithBaseURL(server.URL),
		option.WithMaxRetries(0),
	).Messages
	router := mustRoutedJudgeRouter(t, []modelrouter.Route{
		routedJudgeTestRoute(selection, modelrouter.ProtocolAnthropicMessages, providerModelID),
	}, metaagent.AdapterRegistries{
		AnthropicMessages: mustAnthropicAdapters(t, metaagent.AnthropicMessagesRegistration{
			Provider: selection.Provider,
			Adapter: func(_ context.Context, plan modelrouter.Plan) (metaagent.AnthropicMessagesBinding, error) {
				return metaagent.NewAnthropicMessagesBinding(plan, messages, nil)
			},
		}),
	})

	judgeInstance, err := NewRoutedJudge(t.Context(), router, selection)
	if err != nil {
		t.Fatalf("NewRoutedJudge: %v", err)
	}
	judgement, err := judgeInstance.Judge(t.Context(), &judge.Request{
		Mode:         judge.StandaloneMode,
		ActualAnswer: "test answer",
		Criterion:    "correctness",
	})
	if err != nil {
		t.Fatalf("Judge: %v", err)
	}
	if judgement.Mode != judge.StandaloneMode {
		t.Errorf("judgement mode = %q, want %q", judgement.Mode, judge.StandaloneMode)
	}
	if requestCount != 1 {
		t.Errorf("provider requests = %d, want 1", requestCount)
	}
}

func TestNewRoutedJudgeGoogleSucceeds(t *testing.T) {
	t.Parallel()

	const (
		providerModelID = "vertex-deployment-test"
		logicalModelID  = "gemini-4-hydrogen"
	)
	selection := modelrouter.Selection{Provider: modelrouter.ProviderVertexAI, LogicalModel: logicalModelID}
	requestCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if !strings.Contains(r.URL.Path, providerModelID+":generateContent") {
			t.Errorf("request path = %q, want exact provider model ID", r.URL.Path)
		}
		_ = body
		requestCount++
		judgementBody := fmt.Sprintf(`{"mode":%q,"score":0.9,"reasoning":"route verified","suggestions":[]}`, judge.StandaloneMode)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":%q}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}}`, judgementBody)
	}))
	t.Cleanup(server.Close)

	client, err := genai.NewClient(t.Context(), &genai.ClientConfig{
		Backend:    genai.BackendVertexAI,
		Project:    "routing-test-project",
		Location:   "us-central1",
		HTTPClient: server.Client(),
		HTTPOptions: genai.HTTPOptions{
			BaseURL: server.URL,
		},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	router := mustRoutedJudgeRouter(t, []modelrouter.Route{
		routedJudgeTestRoute(selection, modelrouter.ProtocolGoogleGenAI, providerModelID),
	}, metaagent.AdapterRegistries{
		GoogleGenAI: mustGoogleAdapters(t, metaagent.GoogleGenAIRegistration{
			Provider: selection.Provider,
			Adapter: func(_ context.Context, plan modelrouter.Plan) (metaagent.GoogleGenAIBinding, error) {
				return metaagent.NewGoogleGenAIBinding(plan, client, map[string]string{"workload": "judge"})
			},
		}),
	})

	judgeInstance, err := NewRoutedJudge(t.Context(), router, selection)
	if err != nil {
		t.Fatalf("NewRoutedJudge: %v", err)
	}
	judgement, err := judgeInstance.Judge(t.Context(), &judge.Request{
		Mode:         judge.StandaloneMode,
		ActualAnswer: "test answer",
		Criterion:    "correctness",
	})
	if err != nil {
		t.Fatalf("Judge: %v", err)
	}
	if judgement.Mode != judge.StandaloneMode {
		t.Errorf("judgement mode = %q, want %q", judgement.Mode, judge.StandaloneMode)
	}
	if requestCount != 1 {
		t.Errorf("provider requests = %d, want 1", requestCount)
	}
}
