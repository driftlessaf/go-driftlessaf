/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Command agent asks the glossary agent a question and prints its answer as
// JSON. The agent calls the glossary server's tools over MCP:
//
//	agent "What does a reconciler do?"
//
// Configuration (env): GCP_PROJECT_ID and GLOSSARY_TOKEN (required),
// GCP_REGION (default global), AGENT_MODEL (default gemini-4-hydrogen),
// GLOSSARY_URL (default http://127.0.0.1:8080/mcp).
package main

import (
	"context"
	"encoding/json"
	"os"
	"os/signal"
	"syscall"

	mcptools "chainguard.dev/driftlessaf/examples/mcp-tools"
	"github.com/chainguard-dev/clog"
	"github.com/sethvargo/go-envconfig"
	"golang.org/x/oauth2"
)

// GCP_PROJECT_ID and GLOSSARY_TOKEN are required; enforced in main(). No
// required tag is used here: a package-level MustProcess runs during package
// init, before TestMain, so a required tag panics a same-package test binary
// before any test runs.
var env = envconfig.MustProcess(context.Background(), &struct {
	Project string `env:"GCP_PROJECT_ID"` // required; enforced in main()
	Region  string `env:"GCP_REGION,default=global"`
	Model   string `env:"AGENT_MODEL,default=gemini-4-hydrogen"`
	URL     string `env:"GLOSSARY_URL,default=http://127.0.0.1:8080/mcp"`
	Token   string `env:"GLOSSARY_TOKEN"` // required; enforced in main()
}{})

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if env.Project == "" {
		clog.FatalContextf(ctx, "GCP_PROJECT_ID is required")
	}
	if env.Token == "" {
		clog.FatalContextf(ctx, "GLOSSARY_TOKEN is required")
	}
	if len(os.Args) != 2 {
		clog.FatalContextf(ctx, "usage: agent <question>")
	}

	callbacks, err := mcptools.NewCallbacks(env.URL, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: env.Token}))
	if err != nil {
		clog.FatalContextf(ctx, "GLOSSARY_URL: %v", err)
	}
	if err := mcptools.CheckTools(ctx, callbacks); err != nil {
		clog.FatalContextf(ctx, "%v; check GLOSSARY_URL, GLOSSARY_TOKEN and the server's log", err)
	}
	agent, err := mcptools.NewAgent(ctx, env.Project, env.Region, env.Model)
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
