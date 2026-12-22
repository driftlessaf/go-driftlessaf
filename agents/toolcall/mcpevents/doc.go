/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package mcpevents implements poll delivery in the Model Context Protocol
// (MCP) events extension, io.modelcontextprotocol/events, for clients and
// servers.
//
// The extension lets a server tell a client that something happened
// upstream. A server lists its event types with events/list. A client then
// polls one event type, with arguments and a cursor, through events/poll,
// and gets back the events since the cursor and a new cursor. The extension
// is defined for protocol revision 2026-07-28 and later. Its specification is
// Beta, so its wire format can still change.
//
// # Off by default
//
// Nothing in this package runs unless the caller uses it. [NewClient]
// refuses a session whose server did not advertise the extension on a
// 2026-07-28 session, so a [Client] never sends an events/* request to a
// server that does not support it. The client does not declare the extension
// in its own capabilities, which the specification makes optional.
//
// # Sessions
//
// A [Client] works on an [mcp.ClientSession] that meets two conditions, and
// mcpclient.Connect opens such sessions:
//
//   - The session's client has the events methods registered with
//     [AddMethods].
//   - Its Streamable HTTP transport sends requests through [NewTransport].
//     Over that transport the specification requires two kinds of header
//     on events/poll: Mcp-Name with the event name, and an Mcp-Param-*
//     header for each argument that the event type's input schema marks
//     with x-mcp-header. The MCP SDK sets them only for tools, prompts and
//     resources. A server that follows the specification answers a poll
//     without them with HTTP 400 and [CodeHeaderMismatch].
//
// # Polling
//
// [Client.List] reads every page of events/list. [Client.Poll] sends one
// events/poll request. The caller owns the
// subscription state: the event name, the arguments and the cursor. A nil
// cursor starts from now. The result's Cursor replaces the caller's.
// [PollEventsResult.Wait] gives the time to wait before the next poll, with
// a floor, because a server can ask for no wait at all. It is zero while
// HasMore is true, so limit how many polls run back to back. Truncated
// reports a gap, not an error: the caller keeps the new cursor and goes on.
//
// # Limits
//
// Each request has a timeout of 30 seconds, which [WithRequestTimeout]
// changes. [NewTransport] refuses a response body larger than 10 MiB, and
// List refuses pages that are larger than that together. A poll response
// that is too large is refused again on the next poll from the same cursor:
// lower MaxEvents or MaxAgeMs to get past it.
//
// # Errors
//
// A Client keeps the x-mcp-header annotations of the event types that List
// returns, and Poll calls List first for an event type it does not know.
// List drops an event type whose annotations break the specification, so
// Poll refuses it with [ErrUnknownEventType]. When a server answers
// [CodeHeaderMismatch], Poll lists again and retries once if the event
// type's annotations changed. Polls share these lists and limit how often
// they send them, so use one Client for all the polls of a session. A poll
// whose list failed returns [ErrListFailed]: retry it like a timeout.
//
// Errors from the server reach the caller as the MCP SDK's *jsonrpc.Error
// values. The server ends a poll subscription by answering the next poll with
// one of these codes, so stop polling:
//
//   - [CodeForbidden]: the principal has no access, or lost it.
//   - [CodeNotFound]: the event type was removed. List again to see what
//     replaced it.
//   - [CodeUnsupported]: the server does not offer the event type in this
//     way. When the reason in its data is "schema_changed", list again and
//     start over with a nil cursor.
//   - -32602 (invalid params): the arguments do not match the input schema.
//
// Any other error leaves the subscription as it was: [CodeResourceExhausted],
// an internal error, a timeout, or an HTTP status such as 429 or 503. Keep
// the cursor and poll again after a delay that grows with each failure.
//
// # Servers
//
// A [Source] is one event type to serve. [AddSources] makes an [mcp.Server]
// answer events/list and events/poll for a set of them; the option
// mcpserver.WithEvents does that and lists the extension in the server's
// capabilities. Without sources, a server does not offer the extension.
//
// For each poll, the server checks the routing headers and the arguments,
// then calls the source's Authorize and, if that allows the caller, its
// Poll. Both share 20 seconds. The server keeps nothing between polls, so any
// replica can answer the next one: the cursor holds the position.
//
// A result holds at most 32 events, with payloads of at most 256 KiB and IDs
// of at most 1 KiB. The server drops an event that is larger, or has no ID or
// time, sets Truncated and logs a warning. A cursor over 16 KiB fails the poll.
// The server logs no arguments, cursors or payloads.
//
// # Untrusted data
//
// Event types and occurrences come from the server. Treat event data the way
// a tool result is treated before it reaches a model: it may carry prompt
// injection, malformed values or personal data.
//
// To a server, the arguments and the cursor are input from the client. The
// server checks the arguments against the input schema, and nothing about
// the cursor.
package mcpevents
