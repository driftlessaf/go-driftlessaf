/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package googleexecutor_test

import (
	"crypto/rand"
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/googletool"
)

// recitationTurnJSON is a candidate Gemini blocked for recitation.
const recitationTurnJSON = `{
	"candidates":[{"content":{"parts":[]},"finishReason":"RECITATION","finishMessage":"recited"}],
	"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":0,"totalTokenCount":1}
}`

func TestRecitationIsRetriedOnceWithANudge(t *testing.T) {
	originalPrompt := rand.Text()
	retryRequest := make(chan []byte, 1)
	srv := newValidatingGenerateContentServer(t, nil, func(reqNum int, body []byte) string {
		switch reqNum {
		case 1:
			return recitationTurnJSON
		case 2:
			retryRequest <- append([]byte(nil), body...)
		}
		return submitTurnJSON
	})
	exec := newEmptyResponseExecutor(t, srv.URL, originalPrompt, 10)

	resp, err := exec.Execute(t.Context(), errCapRequest{}, map[string]googletool.Metadata[errCapResponse]{})
	if err != nil {
		t.Fatalf("Execute: got error %v, want the recitation block retried", err)
	}
	if got, want := resp.Answer, "42"; got != want {
		t.Errorf("resp.Answer: got = %q, want = %q", got, want)
	}
	joined := strings.Join(requestTexts(t, <-retryRequest), "\n")
	if !strings.Contains(joined, originalPrompt) {
		t.Errorf("retry request omitted the original input: got %q", joined)
	}
	if !strings.Contains(joined, "paraphrase") {
		t.Errorf("retry request omitted the paraphrase nudge: got %q", joined)
	}
}

// TestRecitationRetryIsPerTurn pins that a turn that got through earns the next
// block a retry of its own.
func TestRecitationRetryIsPerTurn(t *testing.T) {
	srv := newValidatingGenerateContentServer(t, nil, func(reqNum int, _ []byte) string {
		switch reqNum {
		case 1, 3:
			return recitationTurnJSON
		case 2:
			return functionCallTurnJSON(t, "call_look", "git_grep", map[string]any{"ref": "main", "pattern": "x", "reasoning": "r"})
		}
		return submitTurnJSON
	})
	exec := newEmptyResponseExecutor(t, srv.URL, rand.Text(), 10)

	resp, err := exec.Execute(t.Context(), errCapRequest{}, map[string]googletool.Metadata[errCapResponse]{
		"git_grep": gitGrepTool(toolcall.NewArgLogPolicy("ref")),
	})
	if err != nil {
		t.Fatalf("Execute: got error %v, want the second block retried too", err)
	}
	if got, want := resp.Answer, "42"; got != want {
		t.Errorf("resp.Answer: got = %q, want = %q", got, want)
	}
}

func TestRecitationTwiceInARowFails(t *testing.T) {
	var requests int
	srv := newValidatingGenerateContentServer(t, nil, func(reqNum int, _ []byte) string {
		requests = reqNum
		return recitationTurnJSON
	})
	exec := newEmptyResponseExecutor(t, srv.URL, rand.Text(), 100)

	_, err := exec.Execute(t.Context(), errCapRequest{}, map[string]googletool.Metadata[errCapResponse]{})
	if err == nil || !strings.Contains(err.Error(), "recitation") {
		t.Fatalf("Execute: got error %v, want a recitation failure", err)
	}
	if requests != 2 {
		t.Errorf("requests: got = %d, want = 2 (the first and its one retry)", requests)
	}
}
