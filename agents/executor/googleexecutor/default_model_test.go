/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package googleexecutor_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/executor/googleexecutor"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
)

// TestDefaultModel pins what a caller that omits WithModel gets: Gemini 4
// Hydrogen, with no explicit context cache even when system instructions
// are set, and no temperature in the generation config.
func TestDefaultModel(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var paths []string
	var first []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		paths = append(paths, r.URL.Path)
		if first == nil {
			first = body
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"answer\": \"42\"}"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":3,"totalTokenCount":13}}`)
	}))
	t.Cleanup(srv.Close)

	exec, err := googleexecutor.New[errCapRequest, errCapResponse](
		newTestClient(t, srv.URL),
		promptbuilder.MustNewPrompt("hello"),
		googleexecutor.WithSystemInstructions[errCapRequest, errCapResponse](promptbuilder.MustNewPrompt("system")),
		googleexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
		googleexecutor.WithMaxTurns[errCapRequest, errCapResponse](1),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	tracer := &recordingTracer{}
	ctx := agenttrace.WithTracer[errCapResponse](t.Context(), tracer)
	if _, err := exec.Execute(ctx, errCapRequest{}, nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(paths) == 0 {
		t.Fatal("requests: got none, want one generateContent")
	}
	for _, p := range paths {
		if strings.Contains(p, "cachedContents") {
			t.Errorf("request path %q: want no cachedContents request on the default model", p)
		}
	}
	if got, want := paths[0], "models/gemini-4-hydrogen:generateContent"; !strings.HasSuffix(got, want) {
		t.Errorf("first request path: got = %q, want suffix %q", got, want)
	}
	var body struct {
		GenerationConfig struct {
			Temperature *float32 `json:"temperature"`
		} `json:"generationConfig"`
	}
	if err := json.Unmarshal(first, &body); err != nil {
		t.Fatalf("decoding request: %v", err)
	}
	if got := body.GenerationConfig.Temperature; got != nil {
		t.Errorf("temperature: got = %v, want unset", *got)
	}

	if len(tracer.traces) != 1 || len(tracer.traces[0].Turns) == 0 {
		t.Fatalf("recorded turns: got %d traces, want one trace with a turn", len(tracer.traces))
	}
	if got, want := tracer.traces[0].Turns[0].Model, "gemini-4-hydrogen"; got != want {
		t.Errorf("recorded turn model: got = %q, want = %q", got, want)
	}
}
