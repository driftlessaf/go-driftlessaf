/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpserver_test

import (
	"context"
	"net/http"
	"time"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func ExampleNewHTTPHandler() {
	server := mcpserver.FromTools("greeter", map[string]toolcall.Tool[any]{
		"greet": {
			Def: toolcall.Definition{
				Name:        "greet",
				Description: "Greet someone by name",
				Parameters: []toolcall.Parameter{{
					Name: "name", Type: "string", Description: "The name to greet", Required: true,
				}},
			},
			Handler: func(_ context.Context, call toolcall.ToolCall, trace *agenttrace.Trace[any], _ *any) map[string]any {
				name, errResp := toolcall.Param[string](call, trace, "name")
				if errResp != nil {
					return errResp
				}
				return map[string]any{"greeting": "Hello, " + name + "!"}
			},
		},
	}, mcpserver.WithVersion("1.0.0"))

	// Replace with a verifier that checks the token's signature, issuer and
	// audience.
	verifier := func(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		if token == "" {
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{Expiration: time.Now().Add(time.Hour)}, nil
	}

	http.Handle("/mcp", mcpserver.NewHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		mcpserver.WithTokenVerifier(verifier, &auth.RequireBearerTokenOptions{
			ResourceMetadataURL: "https://mcp.example.com/.well-known/oauth-protected-resource/mcp",
		}),
	))
	// http.ListenAndServe(":8080", nil)
}
