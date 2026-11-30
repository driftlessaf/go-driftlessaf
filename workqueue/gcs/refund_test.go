/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package gcs

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/workqueue"
)

func TestRequeueRefundAttempt(t *testing.T) {
	for _, tt := range []struct {
		name      string
		attempts  string
		refund    bool
		retryCopy bool
		priority  int64
		delay     time.Duration
		want      string
	}{
		{name: "interrupted first attempt", attempts: "1", refund: true, delay: time.Minute, want: "0"},
		{name: "prior failures", attempts: "5", refund: true, delay: time.Minute, want: "4"},
		{name: "zero attempts", attempts: "0", refund: true, delay: time.Minute, want: "0"},
		{name: "ordinary retry", attempts: "5", delay: time.Minute, want: "5"},
		{name: "priority backoff uses refunded count", attempts: "1", refund: true, priority: 100, want: "0"},
		{name: "queued twin disappears during merge", attempts: "5", refund: true, retryCopy: true, delay: time.Minute, want: "4"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			copies := 0
			f := &fakeGCS{handler: func(call gcsCall) (int, string) {
				switch {
				case call.method == http.MethodPost && strings.Contains(call.path, "/rewriteTo/"):
					copies++
					if tt.retryCopy && copies == 1 {
						return http.StatusPreconditionFailed, errorJSON(http.StatusPreconditionFailed)
					}
					return http.StatusOK, rewriteJSON("queued/audit", 2)
				case call.method == http.MethodGet:
					return http.StatusNotFound, errorJSON(http.StatusNotFound)
				case call.method == http.MethodDelete:
					return http.StatusNoContent, ""
				default:
					return http.StatusBadRequest, errorJSON(http.StatusBadRequest)
				}
			}}
			key := newTestKey(t, newTestClient(t, f), "audit", 1, 1)
			key.attrs.Metadata[attemptsMetadataKey] = tt.attempts
			key.attrs.Metadata[priorityMetadataKey] = formatPriority(tt.priority)
			now := time.Now()
			if err := key.RequeueWithOptions(t.Context(), workqueue.Options{BackoffDelay: tt.delay, RefundAttempt: tt.refund}); err != nil {
				t.Fatal(err)
			}
			rewrites := 0
			for _, call := range f.recorded() {
				if call.method != http.MethodPost || !strings.Contains(call.path, "/rewriteTo/") {
					continue
				}
				rewrites++
				md := rewriteMetadata(t, call)
				if got := md[attemptsMetadataKey]; got != tt.want {
					t.Errorf("copied attempts: got = %q, want = %q", got, tt.want)
				}
				notBefore, err := time.Parse(time.RFC3339, md[notBeforeMetadataKey])
				if err != nil || notBefore.Before(now.Add(tt.delay).Truncate(time.Second)) || notBefore.After(time.Now().Add(tt.delay)) {
					t.Errorf("not-before: got = %q (%v), want delay %v", md[notBeforeMetadataKey], err, tt.delay)
				}
				if got := call.query.Get("sourceGeneration"); got != "1" {
					t.Errorf("source generation: got = %q, want = 1", got)
				}
			}
			wantCopies := 1
			if tt.retryCopy {
				wantCopies = 2
			}
			if rewrites != wantCopies {
				t.Errorf("rewrite calls: got = %d, want = %d", rewrites, wantCopies)
			}
			if got := key.attrs.Metadata[attemptsMetadataKey]; got != tt.attempts {
				t.Errorf("owned attempts: got = %q, want = %q", got, tt.attempts)
			}
		})
	}
}
