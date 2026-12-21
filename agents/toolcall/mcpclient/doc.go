/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package mcpclient lets an agent call the tools of remote Model Context
// Protocol (MCP) servers as [toolcall.Tool] values.
//
// [NewProvider] creates a [toolcall.ToolProvider] that connects to remote MCP
// servers and exposes their tools alongside a base provider's tools. MCP
// servers are described by a [Config], which maps server names to
// [ServerConfig] entries in the format of an .mcp.json file. Only servers
// with Type "http" (Streamable HTTP) are supported. [LoadConfig] reads an
// .mcp.json file, and a Config decodes from an environment variable through
// its EnvDecode method; both refuse a server URL that does not use https.
//
// A [ServerConfig] built in Go must use https too, unless its host is a
// loopback IP address, such as a local or test server. A server on a private
// network that serves plain http needs the ServerConfig's AllowPlainHTTP
// field, which a JSON config cannot set. [Connect] applies this rule before
// it sends any request. The provider connects through Connect, so the rule
// applies to [NewProvider] too.
//
// No network connections are made until the provider's Tools method is called.
// At that point, the provider connects to each configured MCP server, lists
// its tools, and converts them to [toolcall.Tool] definitions. Tool names are
// prefixed with the server name (e.g., "myserver__read_file"). [Connect]
// opens a single session for callers that drive the MCP SDK's session
// directly. Package mcpevents polls a server's events on such a session.
//
// # Limits on what a server can do
//
// A remote MCP server is outside the agent's control, and its tool listings
// and results go into the model context. Five limits bound that:
//
//   - A server cannot take another tool's calls. An MCP tool whose prefixed
//     name matches a base provider tool is skipped, and so is a prefixed
//     name that two servers both produce. Both are logged as warnings.
//   - A [ServerConfig] with Tools set registers only the named tools, so a
//     tool a server adds later stays off until someone lists it. Tools the
//     list leaves out are logged at info level, and listed tools the server
//     does not offer are logged as warnings. With Tools unset, every tool the
//     server lists is registered.
//   - A [ServerConfig] with MaxResultBytes set replaces any tool result whose
//     text is larger than the cap with an error response.
//   - The message of a JSON-RPC error that a server returns for a tool call
//     is cut to 1 KiB, or to MaxResultBytes when that is smaller, before it
//     reaches the model, the log or the trace.
//   - Each tool call forwards only the arguments the tool's input schema
//     declares, and is bounded by [WithToolTimeout].
//
// A server cannot send the client elsewhere either: the client follows a
// redirect only within the configured server's scheme, host and port, so no
// MCP request reaches a host the configuration does not name, such as a
// loopback or cloud metadata address.
//
// # Tracing
//
// Each tool call records an execute_tool span through
// [agenttrace.Trace.StartToolCall], with the attributes that the
// OpenTelemetry semantic conventions for MCP (semantic-conventions-genai
// v0.1.0) define: mcp.method.name, mcp.protocol.version, server.address,
// server.port, network.transport and network.protocol.name. A failed call
// also gets error.type: tool_error for a result with isError set, and the
// code for a JSON-RPC error, which rpc.status_code also carries. The span
// leaves out mcp.session.id, because a session ID can let whoever holds it
// send requests in that session.
//
// The call runs under that span and sends the span's W3C trace context
// (traceparent and tracestate) in the request's _meta, so that the server
// can parent its spans on the call's. It never sends baggage, even when the
// process registered a baggage propagator.
//
// Setting up a server's tools records a client span for each request, as a
// child of the span in the context passed to [Connect] or to the provider's
// Tools method. An agent builds its tools before it starts its invoke_agent
// span, so in the agent's trace these spans sit beside that span:
//
//   - [Connect] records the session handshake. Its span is named for the
//     request that completed it: server/discover, which the MCP SDK tries
//     first, or initialize, which the SDK falls back to.
//   - The provider records one tools/list span for all pages of a server's
//     tool list, and sends the span's trace context in each request's _meta.
//     The span records driftlessaf.mcp.tools.offered, the number of tools
//     the server listed, and lists the tools it registered none of:
//     driftlessaf.mcp.tools.excluded for those the Tools list leaves out,
//     driftlessaf.mcp.tools.missing for names in the Tools list the server
//     does not offer, and driftlessaf.mcp.tools.conflicting for prefixed
//     names that a base tool or another server's tool has.
//
// Both spans carry driftlessaf.mcp.server.name, the server's key in the
// [Config], beside mcp.method.name, server.address, server.port and, once
// negotiated, mcp.protocol.version. When a request fails and the provider
// skips the server, the request's span ends with an error status and
// error.type: the JSON-RPC error code, the HTTP status code (401 when the
// server refuses the credentials), timeout, or _OTHER. The status description
// is the server's JSON-RPC error message, the HTTP status or the network
// error, and is empty for any other error: an MCP SDK error can quote the
// session ID.
//
// # Authentication
//
// The [Authenticator] interface adds credentials to outgoing HTTP requests
// without putting secrets in the config. The client calls it only for
// requests to the configured server's scheme, host and port, and strips the
// Authorization header from any request to another origin:
//
//	auth := mcpclient.MultiAuthenticator(
//	    myOIDCAuth,            // mint tokens for matching domains
//	    mcpclient.Anonymous,   // fall through for unauthenticated servers
//	)
//	mcpclient.NewTools(base, cfg, mcpclient.WithAuth[T](auth))
//
// [FromTokenSource] adapts an [oauth2.TokenSource]. For servers that use the
// MCP authorization flow, set [ServerConfig] OAuthHandler, which is passed
// through to the MCP SDK's transport.
package mcpclient
