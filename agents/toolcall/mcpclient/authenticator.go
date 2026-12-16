/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpclient

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/oauth2"
)

// Authenticator adds credentials to an outgoing HTTP request. The client
// calls it only for requests to the configured server's scheme, host and
// port. An implementation shared by several servers still checks the
// request URL, and no-ops for a server it holds no credentials for.
type Authenticator interface {
	AddAuth(ctx context.Context, req *http.Request) error
}

// Anonymous is an Authenticator that performs no authentication.
var Anonymous Authenticator = anonymous{}

type anonymous struct{}

func (anonymous) AddAuth(context.Context, *http.Request) error { return nil }

// MultiAuthenticator returns an Authenticator that tries each of the given
// authenticators in order. It stops once any authenticator sets an
// Authorization header on the request.
//
// Authenticators after that one never run. Put an authenticator that sets a
// different header, such as X-Serverless-Authorization, before any that set
// Authorization.
func MultiAuthenticator(auths ...Authenticator) Authenticator {
	return multiAuthenticator(auths)
}

type multiAuthenticator []Authenticator

func (m multiAuthenticator) AddAuth(ctx context.Context, req *http.Request) error {
	for _, a := range m {
		if req.Header.Get("Authorization") != "" {
			return nil
		}
		if err := a.AddAuth(ctx, req); err != nil {
			return err
		}
	}
	return nil
}

// FromTokenSource returns an Authenticator that sets a Bearer token on every
// outgoing request by calling ts.Token(). The token source is responsible for
// caching and refreshing tokens.
func FromTokenSource(ts oauth2.TokenSource) Authenticator {
	return &tokenSourceAuth{ts: ts}
}

type tokenSourceAuth struct {
	ts oauth2.TokenSource
}

func (a *tokenSourceAuth) AddAuth(_ context.Context, req *http.Request) error {
	tok, err := a.ts.Token()
	if err != nil {
		return fmt.Errorf("obtaining token: %w", err)
	}
	tok.SetAuthHeader(req)
	return nil
}

// authTransport is an http.RoundTripper that delegates credential injection
// to an Authenticator on every request to origin, the configured server.
type authTransport struct {
	base   http.RoundTripper
	auth   Authenticator
	origin string
}

func (t *authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	switch {
	case originOf(req.URL) != t.origin:
		// Connect refuses a redirect away from the configured server, and
		// this covers a client without that policy. net/http copies the
		// Authorization header to a redirect on a subdomain, so remove it
		// here too.
		req.Header.Del("Authorization")
	case req.Header.Get("Authorization") != "":
		// The SDK's OAuthHandler has already authorized this request.
	default:
		if err := t.auth.AddAuth(req.Context(), req); err != nil {
			return nil, err
		}
	}
	return t.base.RoundTrip(req)
}

// originOf returns u's scheme, host and port in lower case, with the
// scheme's default port filled in, so equal origins compare equal.
func originOf(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}
