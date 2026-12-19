/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Command agent asks the glossary agent a question and prints its answer as
// JSON. The agent calls the glossary server's tools over MCP:
//
//	agent "What does a reconciler do?"
//
// Configuration (env): GLOSSARY_TOKEN (required), GLOSSARY_URL (default
// http://127.0.0.1:8080/mcp), AGENT_PROVIDER (vertex, anthropic, bedrock or
// openai; default vertex), AGENT_MODEL (default gemini-4-hydrogen on Vertex
// AI, required on the other providers) and AGENT_PROVIDER_MODEL_ID.
//
// Each provider reads its own settings: Vertex AI reads GCP_PROJECT_ID and
// GCP_REGION (default global); Amazon Bedrock reads the AWS_* variables that
// awsauth.ConfigFromEnv reads; Anthropic reads ANTHROPIC_PROFILE through
// anthropicauth.ConfigFromEnv; OpenAI reads OPENAI_IDENTITY_PROVIDER_ID and
// OPENAI_SERVICE_ACCOUNT_ID.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"chainguard.dev/driftlessaf/agents/anthropicauth"
	"chainguard.dev/driftlessaf/agents/awsauth"
	"chainguard.dev/driftlessaf/agents/metaagent"
	"chainguard.dev/driftlessaf/agents/modelrouter"
	"chainguard.dev/driftlessaf/agents/openaiauth"
	mcptools "chainguard.dev/driftlessaf/examples/mcp-tools"
	"github.com/chainguard-dev/clog"
	"github.com/sethvargo/go-envconfig"
	"golang.org/x/oauth2"
)

// GLOSSARY_TOKEN is required; enforced in main(). No required tag is used
// here: a package-level MustProcess runs during package init, before
// TestMain, so a required tag panics a same-package test binary before any
// test runs. backendFromEnv reads the model backend's settings.
var env = envconfig.MustProcess(context.Background(), &struct {
	URL   string `env:"GLOSSARY_URL,default=http://127.0.0.1:8080/mcp"`
	Token string `env:"GLOSSARY_TOKEN"` // required; enforced in main()
}{})

// backendFromEnv returns the model backend that the environment selects.
// mcptools.NewTarget checks it.
//
// It reads the Anthropic settings only for the Anthropic API, and the AWS
// settings only for Amazon Bedrock. Reading them for another provider could
// fail a run that never uses them. awsauth.ConfigFromEnv fails without
// AWS_REGION. anthropicauth.ConfigFromEnv fails when ANTHROPIC_PROFILE names
// a profile it cannot load.
func backendFromEnv(ctx context.Context) (mcptools.BackendConfig, error) {
	var e struct {
		Provider        modelrouter.Provider `env:"AGENT_PROVIDER"`
		Model           string               `env:"AGENT_MODEL"`
		ProviderModelID string               `env:"AGENT_PROVIDER_MODEL_ID"`

		Project                string `env:"GCP_PROJECT_ID"`
		Region                 string `env:"GCP_REGION"`
		OpenAIIdentityProvider string `env:"OPENAI_IDENTITY_PROVIDER_ID"`
		OpenAIServiceAccount   string `env:"OPENAI_SERVICE_ACCOUNT_ID"`
	}
	if err := envconfig.Process(ctx, &e); err != nil {
		return mcptools.BackendConfig{}, err
	}
	cfg := mcptools.BackendConfig{
		Provider:        e.Provider,
		Model:           e.Model,
		ProviderModelID: e.ProviderModelID,
		Vertex:          metaagent.VertexConfig{ProjectID: e.Project},
		VertexRegion:    e.Region,
		OpenAI:          openaiauth.Config{IdentityProviderID: e.OpenAIIdentityProvider, ServiceAccountID: e.OpenAIServiceAccount},
	}
	var err error
	switch e.Provider {
	case modelrouter.ProviderAnthropic:
		cfg.Anthropic, err = anthropicauth.ConfigFromEnv()
	case modelrouter.ProviderAWSBedrock:
		cfg.AWS, err = awsauth.ConfigFromEnv(ctx)
	}
	if err != nil {
		return mcptools.BackendConfig{}, fmt.Errorf("provider %q: %w", e.Provider, err)
	}
	return cfg, nil
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if env.Token == "" {
		clog.FatalContextf(ctx, "GLOSSARY_TOKEN is required")
	}
	if len(os.Args) != 2 {
		clog.FatalContextf(ctx, "usage: agent <question>")
	}

	backend, err := backendFromEnv(ctx)
	if err != nil {
		clog.FatalContextf(ctx, "reading the model backend settings: %v", err)
	}
	target, err := mcptools.NewTarget(backend)
	if err != nil {
		clog.FatalContextf(ctx, "choosing the model backend: %v", err)
	}

	callbacks, err := mcptools.NewCallbacks(env.URL, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: env.Token}))
	if err != nil {
		clog.FatalContextf(ctx, "GLOSSARY_URL: %v", err)
	}
	if err := mcptools.CheckTools(ctx, callbacks); err != nil {
		clog.FatalContextf(ctx, "%v; check GLOSSARY_URL, GLOSSARY_TOKEN and the server's log", err)
	}
	agent, err := mcptools.NewAgentWithTarget(ctx, target)
	if err != nil {
		clog.FatalContextf(ctx, "creating the agent: %v", err)
	}
	answer, err := agent.Execute(ctx, &mcptools.Question{Text: os.Args[1]}, callbacks)
	if err != nil {
		clog.FatalContextf(ctx, "asking the agent: %v", err)
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(answer); err != nil {
		clog.FatalContextf(ctx, "printing the answer: %v", err)
	}
}
