/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package mcpserver serves unified [toolcall.Tool] definitions as a Model
// Context Protocol server ([mcp.Server]) on any transport.
//
// [NewServer] lists a [toolcall.ToolProvider]'s tools once and converts
// them; [FromTools] converts a tool map directly. Each tool's parameters
// become its input schema, its annotations become MCP hints, and each call
// runs the tool's handler under its own [agenttrace] trace, with a response
// carrying an "error" key reported as an MCP tool error.
//
// A stdio server, as a CLI registers with an MCP client:
//
//	server, err := mcpserver.NewServer(ctx, "develop", provider, cb)
//	if err != nil {
//		return err
//	}
//	return server.Run(ctx, &mcp.StdioTransport{})
//
// The returned server is safe for concurrent use: the MCP SDK may run
// several tool calls at once, so tool handlers must be too.
//
// # Streamable HTTP
//
// [NewHTTPHandler] serves any *mcp.Server over the Streamable HTTP
// transport, picking the server per request. [WithTokenVerifier] requires a
// Bearer token checked by an [auth.TokenVerifier], and [WithAuthMiddleware]
// adds middleware for checks a fixed verifier cannot express, such as an
// audience derived from the request path or a per-tenant authorization:
//
//	handler := mcpserver.NewHTTPHandler(
//		func(*http.Request) *mcp.Server { return server },
//		mcpserver.WithTokenVerifier(verifier, &auth.RequireBearerTokenOptions{
//			ResourceMetadataURL: "https://mcp.example.com/.well-known/oauth-protected-resource/mcp",
//		}),
//	)
//	http.Handle("/mcp", handler)
//
// The handler keeps go-sdk's localhost DNS-rebinding guard unless it
// authenticates requests; [WithLocalhostProtection] and
// [WithoutLocalhostProtection] pin the guard either way.
package mcpserver
