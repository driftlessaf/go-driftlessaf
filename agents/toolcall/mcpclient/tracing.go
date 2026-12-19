/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpclient

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// The MCP methods that the spans of a session's setup record.
const (
	methodInitialize = "initialize"
	methodDiscover   = "server/discover"
	methodListTools  = "tools/list"
)

// discoverProtocolVersion is the first MCP protocol version whose sessions
// the MCP SDK opens with server/discover instead of initialize.
const discoverProtocolVersion = "2026-07-28"

// serverNameKey is the span attribute that names the configured server a
// request went to: its key in Config.MCPServers, which also prefixes its tool
// names. The MCP conventions define no attribute for it.
const serverNameKey = "driftlessaf.mcp.server.name"

// maxTracedToolNames caps each list of tool names a tools/list span records,
// and maxTracedToolNameBytes each name in it. A server chooses how many tools
// it lists and how long their names are, and a ServerConfig.Tools list can
// leave out all but a few of them. MCP asks for tool names of at most 128
// characters.
const (
	maxTracedToolNames     = 50
	maxTracedToolNameBytes = 128
)

// tracer returns this package's tracer from the global provider. It looks the
// provider up on each call, so a provider installed after this package loads
// takes effect.
func tracer() oteltrace.Tracer {
	return otel.Tracer("chainguard.dev/driftlessaf/agents/toolcall/mcpclient")
}

// requestSpan is the client span of an MCP request to a configured server,
// with the HTTP status of the request's last response.
type requestSpan struct {
	oteltrace.Span
	status *responseStatus
}

// startRequestSpan starts the client span of an MCP request with method to
// the server configured as serverName at rawURL, as a child of ctx's span.
// The returned context carries the span, and the responseStatus that the
// request's HTTP responses record into. The caller ends the span.
func startRequestSpan(ctx context.Context, method, serverName, rawURL string) (context.Context, requestSpan) {
	attrs := append([]attribute.KeyValue{
		attribute.String("mcp.method.name", method),
		attribute.String(serverNameKey, serverName),
	}, serverAttributes(rawURL)...)
	ctx, span := tracer().Start(ctx, method,
		oteltrace.WithSpanKind(oteltrace.SpanKindClient),
		oteltrace.WithAttributes(attrs...))
	ctx, status := withResponseStatus(ctx)
	return ctx, requestSpan{Span: span, status: status}
}

// fail records that the span's request failed with err: error.type, the
// JSON-RPC code in rpc.status_code when the server sent one, and an error
// status whose description is errorDescription's.
func (s requestSpan) fail(err error) {
	code := s.status.get()
	errorType, rpcStatus := requestErrorType(err, code)
	s.SetAttributes(attribute.String("error.type", errorType))
	if rpcStatus != "" {
		s.SetAttributes(attribute.String("rpc.status_code", rpcStatus))
	}
	s.SetStatus(codes.Error, errorDescription(err, code))
}

// opened records on the span the request that completed session's
// handshake, as the span's name and mcp.method.name, and the negotiated
// protocol version.
func (s requestSpan) opened(session *mcp.ClientSession) {
	version := protocolVersion(session)
	method := handshakeMethod(version)
	s.SetName(method)
	s.SetAttributes(attribute.String("mcp.method.name", method))
	if version != "" {
		s.SetAttributes(attribute.String("mcp.protocol.version", version))
	}
}

// listed records on a tools/list span how many tools the server offered,
// and the tools it registered none of: those the ServerConfig.Tools list
// leaves out, the names in that list the server does not offer, and the
// prefixed names skipped because a base tool or another server's tool has
// them. Each list is sorted, names each tool once, and holds at most
// maxTracedToolNames names, each cut to maxTracedToolNameBytes.
func (s requestSpan) listed(offered int, excluded, missing, conflicting []string) {
	s.SetAttributes(attribute.Int("driftlessaf.mcp.tools.offered", offered))
	for _, list := range []struct {
		key   string
		names []string
	}{
		{"driftlessaf.mcp.tools.excluded", excluded},
		{"driftlessaf.mcp.tools.missing", missing},
		{"driftlessaf.mcp.tools.conflicting", conflicting},
	} {
		if len(list.names) == 0 {
			continue
		}
		cut := make([]string, 0, len(list.names))
		for _, name := range list.names {
			cut = append(cut, truncateText(name, maxTracedToolNameBytes))
		}
		sorted := slices.Compact(slices.Sorted(slices.Values(cut)))
		s.SetAttributes(attribute.StringSlice(list.key, sorted[:min(len(sorted), maxTracedToolNames)]))
	}
}

// handshakeMethod returns the request that completed the handshake of a
// session at protocol version. The MCP SDK opens a session with
// server/discover from protocol 2026-07-28 on, and falls back to initialize
// for a server that does not support it. Protocol versions are dates, so they
// compare as strings.
func handshakeMethod(version string) string {
	if version >= discoverProtocolVersion {
		return methodDiscover
	}
	return methodInitialize
}

// protocolVersion returns the MCP protocol version session negotiated, or ""
// when it has none.
func protocolVersion(session *mcp.ClientSession) string {
	if res := session.InitializeResult(); res != nil {
		return res.ProtocolVersion
	}
	return ""
}

// requestErrorType returns the error.type of an MCP request that failed with
// err, code being the status of its last HTTP response or 0 for none. In the
// order the MCP conventions give, it is the server's JSON-RPC error code, an
// HTTP status outside 2xx, or callErrorType's value for err. It also returns
// the JSON-RPC code for rpc.status_code.
func requestErrorType(err error, code int) (errorType, rpcStatus string) {
	errorType, rpcStatus = callErrorType(err)
	if rpcStatus == "" && failedStatus(code) {
		errorType = strconv.Itoa(code)
	}
	return errorType, rpcStatus
}

// errorDescription returns the span status description of an MCP request
// that failed with err, code being the status of its last HTTP response or 0
// for none: the server's JSON-RPC error message, the HTTP status, or the
// network error.
//
// Any other error gets an empty description, and its text stays in the log.
// An MCP SDK error can quote the session ID, which lets whoever holds it send
// requests in that session.
func errorDescription(err error, code int) string {
	if rpcErr := responseError(err); rpcErr != nil {
		return truncateText(rpcErr.Message, maxToolErrorBytes)
	}
	if failedStatus(code) {
		return strings.TrimSpace(strconv.Itoa(code) + " " + http.StatusText(code))
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		// Only the url.Error quotes the request URL, which can hold
		// credentials. The error it wraps comes from the network, TLS or
		// the Authenticator.
		return truncateText(urlErr.Err.Error(), maxToolErrorBytes)
	}
	return ""
}

// failedStatus reports whether code is the status of an HTTP response that
// did not succeed. 0 stands for no response.
func failedStatus(code int) bool {
	return code != 0 && (code < http.StatusOK || code >= http.StatusMultipleChoices)
}

// responseStatusKey is the context key of a request's *responseStatus.
type responseStatusKey struct{}

// responseStatus holds the status of the last HTTP response to a POST made
// under a context that carries it, or to a redirect that POST led to, or 0
// when that request got no response. It is safe for concurrent use. The MCP
// SDK reports an HTTP status only as text in its error, so a failed MCP
// request reads the status here.
//
// It records POSTs and the redirects they lead to only. The MCP SDK sends each
// JSON-RPC message in a POST under the context of the call that sends it. Its
// GET and DELETE requests run under the session's own context, which keeps
// the values of the context the session was opened with, so they would
// overwrite the status of the handshake. A same-origin 301, 302 or 303 turns
// the POST into a GET, and the SDK reads that GET's response.
type responseStatus struct {
	mu   sync.Mutex
	code int
}

// withResponseStatus returns a copy of ctx carrying a new responseStatus, and
// that responseStatus.
func withResponseStatus(ctx context.Context) (context.Context, *responseStatus) {
	rs := &responseStatus{}
	return context.WithValue(ctx, responseStatusKey{}, rs), rs
}

func (rs *responseStatus) set(code int) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.code = code
}

func (rs *responseStatus) get() int {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.code
}

// statusTransport is an http.RoundTripper that records the status of each
// POST response, and of each redirect a POST leads to, in the responseStatus
// its request's context carries, if any.
// It has to wrap authTransport: a request the Authenticator fails then
// records no response, which clears the status an earlier request left.
type statusTransport struct {
	base http.RoundTripper
}

var _ http.RoundTripper = (*statusTransport)(nil)

func (t *statusTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if rs, ok := req.Context().Value(responseStatusKey{}).(*responseStatus); ok && firstRequest(req).Method == http.MethodPost {
		var code int
		if err == nil {
			code = resp.StatusCode
		}
		rs.set(code)
	}
	return resp, err
}

// firstRequest returns the request that started the redirect chain req is
// part of, or req when it follows no redirect. net/http sets Response on each
// request it sends for a redirect, and that response's Request is the request
// before it.
func firstRequest(req *http.Request) *http.Request {
	for req.Response != nil && req.Response.Request != nil {
		req = req.Response.Request
	}
	return req
}
