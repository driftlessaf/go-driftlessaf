/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package githubreconciler

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// hungFirstMint never answers its first request, and answers each later one
// with a token.
type hungFirstMint struct{ requests atomic.Int64 }

func (h *hungFirstMint) RoundTrip(r *http.Request) (*http.Response, error) {
	if h.requests.Add(1) == 1 {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	body := `{"token":"minted","expires_at":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`
	return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

// TestInstallationTokenSource_HungMint checks that a mint GitHub never answers
// ends after tokenMintTimeout, and that the next caller gets a token.
func TestInstallationTokenSource_HungMint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := newTestApp(t, &hungFirstMint{}, "https://github.invalid")
		ts := app.InstallationTokenSource(context.WithoutCancel(t.Context()), 42, "widgets")

		start := time.Now()
		if _, err := ts.Token(); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("hung mint: got = %v, want = %v", err, context.DeadlineExceeded)
		}
		if got := time.Since(start); got != tokenMintTimeout {
			t.Errorf("hung mint: took %v, want %v", got, tokenMintTimeout)
		}
		tok, err := ts.Token()
		if err != nil {
			t.Fatalf("next mint: %v", err)
		}
		if tok.AccessToken != "minted" {
			t.Errorf("AccessToken: got = %q, want = %q", tok.AccessToken, "minted")
		}
	})
}
