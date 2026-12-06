/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package bedrockruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"chainguard.dev/driftlessaf/agents/executor/claudeexecutor"
	"chainguard.dev/driftlessaf/agents/executor/retry"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/workqueue"
	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/aws/aws-sdk-go-v2/aws"
)

type signatureRequest struct{}

func (signatureRequest) Bind(p *promptbuilder.Prompt) (*promptbuilder.Prompt, error) {
	return p, nil
}

func TestExecutorRetriesExpiredSignatureWithFreshSigning(t *testing.T) {
	for _, tc := range []struct {
		name         string
		message      string
		alwaysReject bool
		countTokens  bool
		wantCalls    int
		wantError    bool
	}{
		{name: "expired signature recovers", message: "Signature expired: 20261204T221837Z is now earlier than 20261204T222211Z", wantCalls: 2},
		{name: "expired signature exhausts retries", message: "Signature expired: request is too old", alwaysReject: true, wantCalls: 3, wantError: true},
		{name: "token count exhaustion preserves attempts", message: "Signature expired: request is too old", alwaysReject: true, countTokens: true, wantCalls: 3, wantError: true},
		{name: "invalid credentials stop immediately", message: "The security token included in the request is invalid", wantCalls: 1, wantError: true},
		{name: "invalid signature stops immediately", message: "The request signature we calculated does not match the signature you provided", wantCalls: 1, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls, credentialReads int
				var bodies, dates []string
				credentials := testCredentials()
				rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					if tc.countTokens != strings.HasSuffix(r.URL.Path, "/count_tokens") {
						t.Errorf("token count endpoint: got = %q, want countTokens = %v", r.URL.Path, tc.countTokens)
					}
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Fatalf("ReadAll: %v", err)
					}
					bodies = append(bodies, string(body))
					dates = append(dates, r.Header.Get("X-Amz-Date"))
					if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
						t.Error("request has no SigV4 authorization")
					}
					response := okResponse(r)
					if calls == 1 || tc.alwaysReject {
						time.Sleep(6 * time.Minute)
						response.StatusCode = http.StatusUnauthorized
						response.Header.Set("Content-Type", "application/json")
						response.Body = io.NopCloser(strings.NewReader(fmt.Sprintf(`{"type":"error","error":{"type":"authentication_error","message":%q}}`, tc.message)))
						return response, nil
					}
					response.Header.Set("Content-Type", "text/event-stream")
					var stream strings.Builder
					for _, event := range []string{
						`{"type":"message_start","message":{"id":"msg_01","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","usage":{"input_tokens":10,"output_tokens":1}}}`,
						`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
						`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"{\"answer\":\"42\"}"}}`,
						`{"type":"content_block_stop","index":0}`,
						`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
						`{"type":"message_stop"}`,
					} {
						var envelope struct{ Type string }
						if err := json.Unmarshal([]byte(event), &envelope); err != nil {
							t.Fatal(err)
						}
						fmt.Fprintf(&stream, "event: %s\ndata: %s\n\n", envelope.Type, event)
					}
					response.Body = io.NopCloser(strings.NewReader(stream.String()))
					return response, nil
				})
				client, err := newClient(aws.Config{Region: "us-east-1", Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
					credentialReads++
					return credentials, nil
				})}, rt, time.Now)
				if err != nil {
					t.Fatal(err)
				}
				messages := anthropic.NewMessageService(option.WithoutEnvironmentDefaults(), option.WithBaseURL(client.Endpoint()+"/anthropic/"), option.WithHTTPClient(client), option.WithMaxRetries(0))
				prompt, err := promptbuilder.NewPrompt("Return a JSON object with answer 42")
				if err != nil {
					t.Fatal(err)
				}
				type result struct{ Answer string }
				opts := []claudeexecutor.Option[signatureRequest, result]{
					claudeexecutor.WithMaxTurns[signatureRequest, result](1),
					claudeexecutor.WithMaxTokens[signatureRequest, result](16),
					claudeexecutor.WithRetryConfig[signatureRequest, result](retry.RetryConfig{MaxRetries: 2, BaseBackoff: time.Second, MaxBackoff: time.Second}),
				}
				if tc.countTokens {
					opts = append(opts, claudeexecutor.WithInputBudget[signatureRequest, result](256))
				}
				executor, err := claudeexecutor.NewWithMessages[signatureRequest, result](messages, prompt, opts...)
				if err != nil {
					t.Fatal(err)
				}
				response, err := executor.Execute(t.Context(), signatureRequest{}, nil)
				if (err != nil) != tc.wantError {
					t.Errorf("Execute error: got = %v, wantError = %v", err, tc.wantError)
				}
				if tc.alwaysReject {
					if _, _, ok := workqueue.GetRequeueOptions(err); ok {
						t.Error("exhaustion returned a delayed requeue that resets queue attempts")
					}
					if !workqueue.HasInfrastructureMarker(err) {
						t.Error("exhaustion: got no infrastructure marker, want a counted infrastructure failure")
					}
				}
				if !tc.wantError && response.Answer != "42" {
					t.Errorf("answer: got = %q, want = 42", response.Answer)
				}
				if calls != tc.wantCalls || credentialReads != tc.wantCalls {
					t.Errorf("requests/credential reads: got = %d/%d, want = %d/%d", calls, credentialReads, tc.wantCalls, tc.wantCalls)
				}
				for i := 1; i < len(bodies); i++ {
					if bodies[i] != bodies[0] {
						t.Error("retry changed the request body")
					}
				}
				if len(slices.Compact(dates)) != calls {
					t.Error("retry reused an expired signing date")
				}
			})
		})
	}
}
