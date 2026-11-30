/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metaagent

import (
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/modelrouter"
)

// TestEnforceInputBudgetBackends pins that EnforceInputBudget and
// InputBudgetNoReduction reach their claudeexecutor options on the Claude
// backend and are a construction error on the others, never silently
// dropped. The Claude rows observe the options through the executor's own
// construction checks: an unknown model with no window, a window that
// max_tokens fills, a negative window and no-reduction without a budget all
// fail only when the option is applied.
func TestEnforceInputBudgetBackends(t *testing.T) {
	for _, tc := range []struct {
		name    string
		model   string
		mutate  func(*Config[*testResponse, testCallbacks])
		wantErr string
	}{{
		name:  "claude registry window",
		model: "claude-opus-5-5",
		mutate: func(c *Config[*testResponse, testCallbacks]) {
			c.EnforceInputBudget = true
		},
	}, {
		name:  "claude explicit window on an unknown model",
		model: "claude-test-model",
		mutate: func(c *Config[*testResponse, testCallbacks]) {
			c.EnforceInputBudget = true
			c.InputContextWindow = 200_000
		},
	}, {
		name:  "claude unknown model without a window",
		model: "claude-test-model",
		mutate: func(c *Config[*testResponse, testCallbacks]) {
			c.EnforceInputBudget = true
		},
		wantErr: "no context window is known",
	}, {
		name:  "claude window filled by max_tokens",
		model: "claude-test-model",
		mutate: func(c *Config[*testResponse, testCallbacks]) {
			c.EnforceInputBudget = true
			c.InputContextWindow = 32_000
		},
		wantErr: "leaves no input budget",
	}, {
		name:  "claude negative window",
		model: "claude-test-model",
		mutate: func(c *Config[*testResponse, testCallbacks]) {
			c.EnforceInputBudget = true
			c.InputContextWindow = -1
		},
		wantErr: "must not be negative",
	}, {
		name:  "claude no reduction on the budget",
		model: "claude-opus-5-5",
		mutate: func(c *Config[*testResponse, testCallbacks]) {
			c.EnforceInputBudget = true
			c.InputBudgetNoReduction = true
		},
	}, {
		name:  "claude no reduction without a budget",
		model: "claude-opus-5-5",
		mutate: func(c *Config[*testResponse, testCallbacks]) {
			c.InputBudgetNoReduction = true
		},
		wantErr: "WithInputBudgetNoReduction requires WithInputBudget",
	}, {
		name:  "claude off ignores the window",
		model: "claude-test-model",
		mutate: func(c *Config[*testResponse, testCallbacks]) {
			c.InputContextWindow = -1
		},
	}, {
		name:  "claude off on an unknown model",
		model: "claude-test-model",
	}, {
		name:  "gemini rejects",
		model: "gemini-2.5-flash",
		mutate: func(c *Config[*testResponse, testCallbacks]) {
			c.EnforceInputBudget = true
		},
		wantErr: "EnforceInputBudget is not supported on the Gemini backend",
	}, {
		name:  "openai-compatible rejects",
		model: "google/gemini-2.5-pro",
		mutate: func(c *Config[*testResponse, testCallbacks]) {
			c.EnforceInputBudget = true
		},
		wantErr: "EnforceInputBudget is not supported on the OpenAI-compatible backend",
	}, {
		name:  "gemini rejects no reduction",
		model: "gemini-2.5-flash",
		mutate: func(c *Config[*testResponse, testCallbacks]) {
			c.InputBudgetNoReduction = true
		},
		wantErr: "InputBudgetNoReduction is not supported on the Gemini backend",
	}, {
		name:  "openai-compatible rejects no reduction",
		model: "google/gemini-2.5-pro",
		mutate: func(c *Config[*testResponse, testCallbacks]) {
			c.InputBudgetNoReduction = true
		},
		wantErr: "InputBudgetNoReduction is not supported on the OpenAI-compatible backend",
	}, {
		name:  "gemini off ignores the window",
		model: "gemini-2.5-flash",
		mutate: func(c *Config[*testResponse, testCallbacks]) {
			c.InputContextWindow = 200_000
		},
	}, {
		name:  "openai-compatible off ignores the window",
		model: "google/gemini-2.5-pro",
		mutate: func(c *Config[*testResponse, testCallbacks]) {
			c.InputContextWindow = 200_000
		},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", fakeGoogleCredentials(t))
			cfg := finalizeConfig(t, 0)
			if tc.mutate != nil {
				tc.mutate(&cfg)
			}
			_, err := New[*testRequest](t.Context(), "test-project", "us-central1", tc.model, cfg)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("New() error = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("New() error = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

// TestRoutedInputBudgetProtocolGate pins the routed twin: only the Anthropic
// Messages protocol accepts EnforceInputBudget and InputBudgetNoReduction,
// every protocol still accepts a config with the budget off, and a negative
// window is refused before any protocol is considered.
func TestRoutedInputBudgetProtocolGate(t *testing.T) {
	const enforceErr = "EnforceInputBudget is supported only on the Anthropic Messages protocol"
	const noReductionErr = "InputBudgetNoReduction is supported only on the Anthropic Messages protocol"

	for _, tc := range []struct {
		name        string
		protocol    modelrouter.Protocol
		enforce     bool
		noReduction bool
		wantErr     string
	}{
		{name: "anthropic enforce", protocol: modelrouter.ProtocolAnthropicMessages, enforce: true},
		{name: "genai enforce rejects", protocol: modelrouter.ProtocolGoogleGenAI, enforce: true, wantErr: enforceErr},
		{name: "openai chat completions enforce rejects", protocol: modelrouter.ProtocolOpenAIChatCompletions, enforce: true, wantErr: enforceErr},
		{name: "openai responses enforce rejects", protocol: modelrouter.ProtocolOpenAIResponses, enforce: true, wantErr: enforceErr},
		{name: "system one enforce rejects", protocol: modelrouter.ProtocolSystemOne, enforce: true, wantErr: enforceErr},
		{name: "anthropic enforce with no reduction", protocol: modelrouter.ProtocolAnthropicMessages, enforce: true, noReduction: true},
		{name: "genai no reduction rejects", protocol: modelrouter.ProtocolGoogleGenAI, noReduction: true, wantErr: noReductionErr},
		{name: "openai chat completions no reduction rejects", protocol: modelrouter.ProtocolOpenAIChatCompletions, noReduction: true, wantErr: noReductionErr},
		{name: "openai responses no reduction rejects", protocol: modelrouter.ProtocolOpenAIResponses, noReduction: true, wantErr: noReductionErr},
		{name: "system one no reduction rejects", protocol: modelrouter.ProtocolSystemOne, noReduction: true, wantErr: noReductionErr},
		{name: "anthropic budget off", protocol: modelrouter.ProtocolAnthropicMessages},
		{name: "genai budget off", protocol: modelrouter.ProtocolGoogleGenAI},
		{name: "openai chat completions budget off", protocol: modelrouter.ProtocolOpenAIChatCompletions},
		{name: "openai responses budget off", protocol: modelrouter.ProtocolOpenAIResponses},
		{name: "system one budget off", protocol: modelrouter.ProtocolSystemOne},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := finalizeConfig(t, 0)
			cfg.EnforceInputBudget = tc.enforce
			cfg.InputBudgetNoReduction = tc.noReduction
			err := validateRoutedConfigForProtocol(tc.protocol, "", cfg)
			if tc.wantErr == "" {
				if err != nil {
					t.Errorf("validateRoutedConfigForProtocol(%s, enforce=%v, noReduction=%v): got err = %v, want nil", tc.protocol, tc.enforce, tc.noReduction, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("validateRoutedConfigForProtocol(%s, enforce=%v, noReduction=%v): got err = %v, want containing %q", tc.protocol, tc.enforce, tc.noReduction, err, tc.wantErr)
			}
		})
	}
}

// TestRoutedInputBudgetNegativeWindow pins that a negative window is refused
// whether or not the budget is enforced.
func TestRoutedInputBudgetNegativeWindow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		window  int64
		enforce bool
		wantErr bool
	}{
		{name: "negative window with enforce", window: -1, enforce: true, wantErr: true},
		{name: "negative window without enforce", window: -1, wantErr: true},
		{name: "zero window with enforce", window: 0, enforce: true},
		{name: "explicit window with enforce", window: 200_000, enforce: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := finalizeConfig(t, 0)
			cfg.EnforceInputBudget = tc.enforce
			cfg.InputContextWindow = tc.window
			err := validateRoutedConfig(cfg)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("validateRoutedConfig(window=%d, enforce=%v): got err = %v, want error = %v", tc.window, tc.enforce, err, tc.wantErr)
			}
			if tc.wantErr && err != nil && !strings.Contains(err.Error(), "input context window must not be negative") {
				t.Errorf("validateRoutedConfig(window=%d): got err = %v, want the negative-window error", tc.window, err)
			}
		})
	}
}
