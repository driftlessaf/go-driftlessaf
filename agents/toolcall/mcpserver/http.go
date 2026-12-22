/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpserver

import (
	"net/http"
	"slices"

	"chainguard.dev/driftlessaf/agents/toolcall/mcpevents"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// HTTPOption configures the handler NewHTTPHandler returns.
type HTTPOption func(*httpConfig)

type httpConfig struct {
	tokenVerifier auth.TokenVerifier
	tokenOpts     *auth.RequireBearerTokenOptions
	middleware    []func(http.Handler) http.Handler
	// localhostProtection pins go-sdk's DNS-rebinding guard on or off; nil
	// derives it from whether the handler authenticates requests.
	localhostProtection *bool
}

// authenticated reports whether a token verifier or auth middleware guards
// the handler.
func (c httpConfig) authenticated() bool {
	return c.tokenVerifier != nil || len(c.middleware) > 0
}

// localhostProtected reports whether go-sdk's DNS-rebinding guard stays on:
// requests that arrive on a loopback address with a non-loopback Host header
// are rejected. The guard is on unless the handler authenticates requests
// (sidecar proxies forward the original Host over localhost, and a verified
// token already rules out a rebinding caller) or an option pinned it.
func (c httpConfig) localhostProtected() bool {
	if c.localhostProtection != nil {
		return *c.localhostProtection
	}
	return !c.authenticated()
}

// WithTokenVerifier requires a valid Bearer token on every request, checked
// by verifier through the MCP SDK's auth.RequireBearerToken middleware with
// opts. A request without one gets a 401 whose WWW-Authenticate header
// directs the client to the OAuth discovery flow (set
// opts.ResourceMetadataURL to advertise the Protected Resource Metadata).
// Handlers read the verified token with auth.TokenInfoFromContext. A later
// WithTokenVerifier replaces an earlier one.
//
// The verifier runs before any WithAuthMiddleware middleware, so that
// middleware can authorize the verified token.
//
// Configuring a verifier also turns off go-sdk's localhost DNS-rebinding
// guard: sidecar proxies (e.g. Knative queue-proxy) reach the container over
// localhost but forward the original non-loopback Host, and the token already
// rules out a rebinding caller. Use WithLocalhostProtection to keep the guard
// on regardless.
//
// WithTokenVerifier panics if verifier is nil, rather than serve requests
// without authentication.
func WithTokenVerifier(verifier auth.TokenVerifier, opts *auth.RequireBearerTokenOptions) HTTPOption {
	if verifier == nil {
		panic("mcpserver: WithTokenVerifier requires a verifier")
	}
	return func(c *httpConfig) {
		c.tokenVerifier = verifier
		c.tokenOpts = opts
	}
}

// WithAuthMiddleware wraps the handler in mw, middleware that authenticates
// or authorizes each request and rejects the ones it refuses. Use it for
// checks a single fixed verifier cannot express, such as a token audience
// derived from the request path. Middleware from several WithAuthMiddleware
// options runs in the order the options are given, after any
// WithTokenVerifier.
//
// Like WithTokenVerifier, it turns off go-sdk's localhost DNS-rebinding guard
// unless WithLocalhostProtection is also given, so mw must reject requests it
// has not authenticated.
//
// WithAuthMiddleware panics if mw is nil, rather than serve requests without
// authentication.
func WithAuthMiddleware(mw func(http.Handler) http.Handler) HTTPOption {
	if mw == nil {
		panic("mcpserver: WithAuthMiddleware requires a middleware")
	}
	return func(c *httpConfig) {
		c.middleware = append(c.middleware, mw)
	}
}

// WithLocalhostProtection keeps go-sdk's DNS-rebinding guard on even when the
// handler authenticates requests: a request arriving on a loopback address
// with a non-loopback Host header is rejected with 403. This is the default
// for handlers without WithTokenVerifier or WithAuthMiddleware.
func WithLocalhostProtection() HTTPOption {
	return func(c *httpConfig) {
		c.localhostProtection = new(true)
	}
}

// WithoutLocalhostProtection turns go-sdk's DNS-rebinding guard off for a
// handler without WithTokenVerifier or WithAuthMiddleware, for servers behind
// a sidecar proxy that authenticate by other means (their own middleware
// around the handler, or a getServer that refuses the request). Only use it
// when every caller has been authenticated before the request reaches this
// handler.
func WithoutLocalhostProtection() HTTPOption {
	return func(c *httpConfig) {
		c.localhostProtection = new(false)
	}
}

// NewHTTPHandler serves MCP over the Streamable HTTP transport, statelessly:
// each request is served by the *mcp.Server getServer returns for it, such as
// one from NewServer or FromTools. getServer can authenticate or scope the
// server to the caller from the request; when it returns nil, the request
// gets a 400. The MCP SDK may call getServer more than once for a request.
//
// The handler keeps go-sdk's localhost DNS-rebinding guard unless it
// authenticates requests (see WithTokenVerifier and WithAuthMiddleware), and
// WithLocalhostProtection and WithoutLocalhostProtection pin the guard either
// way.
func NewHTTPHandler(getServer func(*http.Request) *mcp.Server, opts ...HTTPOption) http.Handler {
	if getServer == nil {
		panic("mcpserver: NewHTTPHandler requires getServer")
	}
	var cfg httpConfig
	for _, opt := range opts {
		opt(&cfg)
	}

	handler := mcpevents.NewHandler(mcp.NewStreamableHTTPHandler(getServer, &mcp.StreamableHTTPOptions{
		Stateless:                  true,
		DisableLocalhostProtection: !cfg.localhostProtected(),
	}))
	// Wrap from the inside out, so the first middleware given runs first.
	for _, mw := range slices.Backward(cfg.middleware) {
		handler = mw(handler)
	}
	if cfg.tokenVerifier != nil {
		handler = auth.RequireBearerToken(cfg.tokenVerifier, cfg.tokenOpts)(handler)
	}
	return handler
}
