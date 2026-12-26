/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metareconciler

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

// TestMain answers the project ID lookup that each status manager makes with a
// 404, so the tests run without a project ID. An address that refuses the
// connection has the same result, but the metadata client retries it with
// backoff for a second or two on every lookup.
func TestMain(m *testing.M) {
	metadata := httptest.NewServer(http.NotFoundHandler())
	defer metadata.Close()
	if err := os.Setenv("GCE_METADATA_HOST", metadata.Listener.Addr().String()); err != nil {
		panic(err)
	}
	m.Run()
}
