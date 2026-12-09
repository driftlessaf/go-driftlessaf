/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package githubreconciler

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/oauth2"
)

type expiringRequestTokens struct {
	expires map[string]time.Time
	calls   int
}

var _ oauth2.TokenSource = (*expiringRequestTokens)(nil)

func (s *expiringRequestTokens) Token() (*oauth2.Token, error) {
	s.calls++
	token := fmt.Sprintf("fixture-%d", s.calls)
	expires := time.Now().Add(time.Hour)
	if s.calls == 1 {
		expires = time.Now().Add(11 * time.Second)
	}
	s.expires["Bearer "+token] = expires
	return &oauth2.Token{AccessToken: token, Expiry: expires}, nil
}

type delayedRequestTransport struct {
	base     http.RoundTripper
	statuses []int
	matched  []string
}

var _ http.RoundTripper = (*delayedRequestTransport)(nil)

func (d *delayedRequestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if len(d.statuses) == 1 {
		// The token is valid when this wait begins, but expires before it ends.
		time.Sleep(12 * time.Second)
	}
	d.matched = append(d.matched, req.Header.Get("If-None-Match"))
	resp, err := d.base.RoundTrip(req)
	if resp != nil {
		d.statuses = append(d.statuses, resp.StatusCode)
	}
	return resp, err
}

func TestRequestTransportWaitsBeforeTokenAndSeesRevalidation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		conditional bool
		statuses    []int
		matched     []string
	}{
		{name: "unconditional", statuses: []int{http.StatusOK, http.StatusOK}, matched: []string{"", ""}},
		{name: "conditional", conditional: true, statuses: []int{http.StatusOK, http.StatusNotModified}, matched: []string{"", `"version-1"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				source := &expiringRequestTokens{expires: make(map[string]time.Time, 2)}
				origin := handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if !source.expires[r.Header.Get("Authorization")].After(time.Now()) {
						http.Error(w, "expired token", http.StatusUnauthorized)
						return
					}
					w.Header().Set("ETag", `"version-1"`)
					if r.Header.Get("If-None-Match") == `"version-1"` {
						w.WriteHeader(http.StatusNotModified)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					if _, err := w.Write([]byte(`{"number":7,"state":"open"}`)); err != nil {
						t.Errorf("writing response: %v", err)
					}
				})}
				ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{Transport: origin})
				options := mainOptions{tsff: func(string) TokenSourceFunc {
					return func(context.Context, string, string) (oauth2.TokenSource, error) { return source, nil }
				}}
				var probe *delayedRequestTransport
				WithClientCacheOptions(WithRequestTransport(func(base http.RoundTripper) http.RoundTripper {
					probe = &delayedRequestTransport{base: base}
					return probe
				}))(&options)
				if tc.conditional {
					WithConditionalRequests()(&options)
				}
				client, err := newClientCacheFor(options, "fixture").Get(ctx, "acme", "widgets")
				if err != nil {
					t.Fatal(err)
				}
				for range 2 {
					pr, _, err := client.PullRequests.Get(t.Context(), "acme", "widgets", 7)
					if err != nil {
						t.Fatalf("reading PR after permit wait: %v", err)
					}
					if pr.GetNumber() != 7 {
						t.Errorf("decoded PR number: got = %d, want = 7", pr.GetNumber())
					}
				}
				if source.calls != 2 {
					t.Errorf("token fetches: got = %d, want = 2", source.calls)
				}
				if probe == nil {
					t.Fatal("request transport option was not applied")
				}
				if !slices.Equal(probe.statuses, tc.statuses) {
					t.Errorf("statuses observed before cache replay: got = %v, want = %v", probe.statuses, tc.statuses)
				}
				if !slices.Equal(probe.matched, tc.matched) {
					t.Errorf("revalidation headers: got = %v, want = %v", probe.matched, tc.matched)
				}
			})
		})
	}
}
