/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metaagent

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"chainguard.dev/driftlessaf/agents/executor/openai/chatcompletionexecutor"
	"chainguard.dev/driftlessaf/agents/executor/retry"
	"chainguard.dev/driftlessaf/agents/modelrouter"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/openai/openai-go/v3"
	openaioption "github.com/openai/openai-go/v3/option"
	"google.golang.org/genai"
)

func TestClaudeRetryConfig(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		retry     *retry.RetryConfig
		wantCalls int
	}{
		{name: "nil keeps the default", wantCalls: retry.DefaultRetryConfig().MaxRetries + 1},
		{name: "custom", retry: &retry.RetryConfig{MaxRetries: 2}, wantCalls: 3},
		{name: "no retries", retry: &retry.RetryConfig{}, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				client := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					calls++
					return &http.Response{
						StatusCode: http.StatusTooManyRequests,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)),
						Request:    r,
					}, nil
				})}
				cfg := routedTestConfig(t)
				cfg.Retry = tc.retry
				agent, err := newClaudeAgentWithMessages[*testRequest](claudeAgentConstruction{
					messages:        anthropic.NewMessageService(option.WithoutEnvironmentDefaults(), option.WithBaseURL("https://claude.invalid"), option.WithAPIKey("test"), option.WithMaxRetries(0), option.WithHTTPClient(client)),
					providerModelID: "claude-sonnet-4-6",
				}, cfg)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := agent.Execute(t.Context(), &testRequest{}, toolcall.EmptyTools{}); err == nil {
					t.Fatal("Execute: got = nil, want a 429 error")
				}
				if calls != tc.wantCalls {
					t.Errorf("requests: got = %d, want = %d", calls, tc.wantCalls)
				}
			})
		})
	}
}

func TestGoogleRetryConfig(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		retry     *retry.RetryConfig
		wantCalls int
	}{
		{name: "nil keeps the default", wantCalls: retry.DefaultRetryConfig().MaxRetries + 1},
		{name: "custom", retry: &retry.RetryConfig{MaxRetries: 2}, wantCalls: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				client := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					if r.Body != nil {
						defer r.Body.Close()
					}
					// The executor's explicit-cache attempt is not a model
					// call; count only the generations the retry policy repeats.
					if strings.HasSuffix(r.URL.Path, ":generateContent") {
						calls++
					}
					return &http.Response{
						StatusCode: http.StatusTooManyRequests,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"error":{"code":429,"message":"Resource exhausted.","status":"RESOURCE_EXHAUSTED"}}`)),
						Request:    r,
					}, nil
				})}
				gc, err := genai.NewClient(context.Background(), &genai.ClientConfig{Backend: genai.BackendGeminiAPI, APIKey: "test", HTTPClient: client})
				if err != nil {
					t.Fatal(err)
				}
				cfg := routedTestConfig(t)
				cfg.Retry = tc.retry
				agent, err := newGoogleAgentWithClient[*testRequest](googleAgentConstruction{
					client:          gc,
					providerModelID: "gemini-2.5-flash",
					maxOutputTokens: 1024,
				}, cfg)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := agent.Execute(t.Context(), &testRequest{}, toolcall.EmptyTools{}); err == nil {
					t.Fatal("Execute: got = nil, want a 429 error")
				}
				if calls != tc.wantCalls {
					t.Errorf("requests: got = %d, want = %d", calls, tc.wantCalls)
				}
			})
		})
	}
}

func TestOpenAIRetryConfig(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		retry     *retry.RetryConfig
		wantCalls int
	}{
		{name: "nil keeps the default", wantCalls: retry.DefaultRetryConfig().MaxRetries + 1},
		{name: "custom", retry: &retry.RetryConfig{MaxRetries: 2}, wantCalls: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				client := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					calls++
					return &http.Response{
						StatusCode: http.StatusTooManyRequests,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"slow down","type":"rate_limit_error"}}`)),
						Request:    r,
					}, nil
				})}
				cfg := routedTestConfig(t)
				cfg.Retry = tc.retry
				agent, err := newOpenAIAgentWithClient[*testRequest](openAIAgentConstruction{
					client:              openai.NewClient(openaioption.WithBaseURL("https://openai.invalid"), openaioption.WithAPIKey("test"), openaioption.WithMaxRetries(0), openaioption.WithHTTPClient(client)),
					providerModelID:     "vendor/model",
					tokenLimitParameter: chatcompletionexecutor.TokenLimitMaxCompletionTokens,
					maxTokens:           1024,
				}, cfg)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := agent.Execute(t.Context(), &testRequest{}, toolcall.EmptyTools{}); err == nil {
					t.Fatal("Execute: got = nil, want a 429 error")
				}
				if calls != tc.wantCalls {
					t.Errorf("requests: got = %d, want = %d", calls, tc.wantCalls)
				}
			})
		})
	}
}

// TestRetryRejectedOnResponses pins that a policy the Responses executor could
// not apply fails construction rather than being dropped.
func TestRetryRejectedOnResponses(t *testing.T) {
	t.Parallel()
	cfg := routedTestConfig(t)
	cfg.Retry = &retry.RetryConfig{MaxRetries: 2}
	for _, tc := range []struct {
		protocol modelrouter.Protocol
		wantErr  bool
	}{
		{protocol: modelrouter.ProtocolAnthropicMessages},
		{protocol: modelrouter.ProtocolGoogleGenAI},
		{protocol: modelrouter.ProtocolOpenAIChatCompletions},
		{protocol: modelrouter.ProtocolOpenAIResponses, wantErr: true},
	} {
		if err := validateRoutedConfigForProtocol(tc.protocol, "", cfg); (err != nil) != tc.wantErr {
			t.Errorf("validateRoutedConfigForProtocol(%s): got err = %v, want error = %v", tc.protocol, err, tc.wantErr)
		}
	}
}
