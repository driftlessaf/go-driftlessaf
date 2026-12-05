/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package chatcompletionexecutor_test

import (
	"encoding/json"
	"testing"
)

// TestDefaultModel pins the model a caller that omits WithModel sends.
func TestDefaultModel(t *testing.T) {
	t.Parallel()

	srv, bodies := submittingServer(t)
	exec, err := newSystemExecutor(t, srv)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := exec.Execute(t.Context(), errCapRequest{}, nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	seen := bodies()
	if len(seen) == 0 {
		t.Fatal("requests: got none, want one")
	}
	var req struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(seen[0], &req); err != nil {
		t.Fatalf("decoding request: %v", err)
	}
	if got, want := req.Model, "google/gemini-3.5-flash-lite"; got != want {
		t.Errorf("model: got = %q, want = %q", got, want)
	}
}
