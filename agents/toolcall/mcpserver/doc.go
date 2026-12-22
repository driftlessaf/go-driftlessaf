/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package mcpserver serves unified [toolcall.Tool] definitions as a Model
// Context Protocol server ([mcp.Server]) on any transport.
//
// [NewServer] lists a [toolcall.ToolProvider]'s tools once and converts
// them; [FromTools] converts a tool map directly. Each tool's parameters
// become its input schema, its annotations become MCP hints, and a response
// carrying an "error" key is reported as an MCP tool error.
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
// # Tracing
//
// Each tools/call gets an OpenTelemetry server span from the global tracer
// provider. The span follows the semantic conventions for MCP: it is named
// "tools/call <tool>" and carries mcp.method.name, gen_ai.tool.name and
// gen_ai.operation.name. A failed call adds error.type and an error status.
//
// The span's parent is the W3C trace context (traceparent, tracestate) that
// the client sent in the request's _meta, so the call joins the caller's
// trace. The span already on the handler's context, such as an HTTP server
// span, becomes a link. Without trace context in _meta, that span, if any,
// is the parent. Baggage in _meta is ignored.
//
// The tool's handler runs under the span, with an [agenttrace.Trace] that no
// tracer records. Tool call spans the handler starts are children of the
// server span. The server writes no agent trace or log line per call.
//
// Each events/poll gets a server span with a parent chosen in the same way,
// named "events/poll <event>". A source's Authorize and Poll run under it. It
// carries mcp.method.name, driftlessaf.mcp.event.name, the number of events
// returned (driftlessaf.mcp.events.returned) and whether the result reports
// a gap (driftlessaf.mcp.events.truncated). A failed poll adds error.type
// and rpc.status_code with the JSON-RPC error code, and an error status. A
// poll for an event type the server does not offer leaves the name out. The
// span holds no arguments, cursors, payloads or error texts.
//
// Every subscriber polls at each interval, most often for no events, so set
// a sampler on the tracer provider of a server with many subscribers.
//
// # Events
//
// [WithEvents] adds event types that clients poll through the MCP events
// extension. Each is an [mcpevents.Source] with two functions: Authorize,
// which decides whether the caller may receive the event type, and Poll,
// which reads the events after a cursor:
//
//	server, err := mcpserver.NewServer(ctx, "catalog", provider, cb,
//		mcpserver.WithEvents(published))
//
// Clients can use it over [NewHTTPHandler], which serves the protocol
// revision that events need.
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
