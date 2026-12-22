/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcptools

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// glossary holds the terms the server defines, keyed in lower case.
var glossary = map[string]string{
	"allowlist":       "The only items a check permits. An agent's tool allowlist keeps the tools a server adds later away from the model.",
	"mcp":             "The Model Context Protocol: an open protocol through which a model calls the tools a server exposes.",
	"reconciler":      "A loop that compares the desired state of a resource with its actual state, and acts to close the gap.",
	"streamable http": "The MCP transport that sends each message as an HTTP POST, and receives the server's replies as JSON or as server-sent events.",
	"tool":            "A function that a model calls by name with JSON arguments. The agent runs it and returns the result to the model.",
}

// serverTools returns the tools the server exposes: list_terms and define.
// define reports each term it cannot find to missing.
func serverTools(missing *missingTerms) map[string]toolcall.Tool[any] {
	readOnly := &toolcall.ToolAnnotations{ReadOnly: true, Idempotent: true, OpenWorld: new(false)}
	return map[string]toolcall.Tool[any]{
		"list_terms": {
			Def: toolcall.Definition{
				Name:        "list_terms",
				Description: "List the terms the glossary defines.",
				Annotations: readOnly,
			},
			Handler: func(context.Context, toolcall.ToolCall, *agenttrace.Trace[any], *any) map[string]any {
				return map[string]any{"terms": slices.Sorted(maps.Keys(glossary))}
			},
		},
		"define": {
			Def: toolcall.Definition{
				Name:        "define",
				Description: "Return the glossary's definition of a term.",
				Parameters: []toolcall.Parameter{{
					Name: "term", Type: "string", Description: "The term to define, as list_terms lists it", Required: true,
				}},
				Annotations: readOnly,
			},
			Handler: func(_ context.Context, call toolcall.ToolCall, trace *agenttrace.Trace[any], _ *any) map[string]any {
				term, errResp := toolcall.Param[string](call, trace, "term")
				if errResp != nil {
					return errResp
				}
				key := strings.ToLower(strings.TrimSpace(term))
				definition, ok := glossary[key]
				if !ok {
					missing.add(key)
					return map[string]any{"error": fmt.Sprintf("the glossary does not define %q; list_terms lists the terms it defines", term)}
				}
				return map[string]any{"term": term, "definition": definition}
			},
		},
	}
}

// NewHandler serves the glossary's tools over the MCP Streamable HTTP
// transport, and the term.missing event type to clients that poll for events.
// A request must carry a Bearer token that verifier accepts; any other
// request gets a 401 before it reaches a tool or an event type.
func NewHandler(verifier auth.TokenVerifier) http.Handler {
	missing := newMissingTerms()
	server := mcpserver.FromTools(serverName, serverTools(missing),
		mcpserver.WithVersion("1.0.0"),
		mcpserver.WithEvents(missing.source()),
	)
	return mcpserver.NewHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		mcpserver.WithTokenVerifier(verifier, nil),
	)
}

// StaticTokenVerifier returns a verifier that accepts only token. It keeps the
// example self-contained. A production verifier checks a signed token's
// issuer, audience and expiry instead: a shared token does not identify its
// caller, and revoking it means replacing it everywhere.
func StaticTokenVerifier(token string) (auth.TokenVerifier, error) {
	if token == "" {
		return nil, errors.New("the token must not be empty")
	}
	// Comparing digests keeps the comparison constant-time whatever the
	// length of the presented token.
	want := sha256.Sum256([]byte(token))
	return func(_ context.Context, presented string, _ *http.Request) (*auth.TokenInfo, error) {
		got := sha256.Sum256([]byte(presented))
		if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			return nil, auth.ErrInvalidToken
		}
		// auth.RequireBearerToken refuses a token without an expiry. A static
		// token has none, so the check holds for this request only.
		return &auth.TokenInfo{Expiration: time.Now().Add(time.Minute)}, nil
	}, nil
}
