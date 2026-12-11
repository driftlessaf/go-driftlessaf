/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package responsesexecutor

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/agents/toolcall"
	"github.com/google/go-cmp/cmp"
	"github.com/openai/openai-go/v3/responses"
)

const backgroundID = "resp_00000000000000000000000000000001"

// loggedCall is one request the fake API received.
type loggedCall struct {
	method, path, query string
	body                map[string]any
}

// callLog collects the requests a fake API receives.
type callLog struct {
	mu       sync.Mutex
	requests []loggedCall
}

func (r *callLog) add(t *testing.T, req *http.Request) loggedCall {
	t.Helper()
	got := loggedCall{method: req.Method, path: req.URL.Path, query: req.URL.RawQuery}
	if req.Method == http.MethodPost {
		if err := json.NewDecoder(req.Body).Decode(&got.body); err != nil && !errors.Is(err, io.EOF) {
			t.Errorf("decoding %s body: %v", req.URL.Path, err)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests = append(r.requests, got)
	return got
}

func (r *callLog) all() []loggedCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]loggedCall(nil), r.requests...)
}

// writeResponse writes a non-streaming response object.
func writeResponse(w http.ResponseWriter, status string, items ...map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	body := map[string]any{"id": backgroundID, "status": status, "output": items}
	if status == "completed" {
		body["usage"] = map[string]any{"input_tokens": 10, "output_tokens": 3, "total_tokens": 13}
	}
	_ = json.NewEncoder(w).Encode(body)
}

func writeAPIError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": message, "type": code, "code": code}})
}

func TestFlexRequestShape(t *testing.T) {
	t.Parallel()
	var rec callLog
	cfg := config(t)
	cfg.ServiceTier = responses.ResponseNewParamsServiceTierFlex
	e := serve(t, func(w http.ResponseWriter, r *http.Request) {
		rec.add(t, r)
		emit(w, submit("submit", "done"))
	}, cfg)
	if _, err := e.Execute(t.Context(), request{}, map[string]toolcall.Tool[answer]{}); err != nil {
		t.Fatal(err)
	}
	got := rec.all()
	if len(got) != 1 {
		t.Fatalf("requests = %d, want 1", len(got))
	}
	body := got[0].body
	if body["service_tier"] != "flex" || body["stream"] != true || body["store"] != false {
		t.Errorf("flex request: service_tier=%v stream=%v store=%v", body["service_tier"], body["stream"], body["store"])
	}
	if _, ok := body["background"]; ok {
		t.Error("flex request set background")
	}
}

func TestFlexStandardFallback(t *testing.T) {
	t.Parallel()
	unavailable := func(w http.ResponseWriter) {
		writeAPIError(w, http.StatusTooManyRequests, "resource_unavailable", "Resource Unavailable")
	}
	rateLimited := func(w http.ResponseWriter) {
		writeAPIError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "Rate limit reached")
	}
	tests := []struct {
		name       string
		fallback   bool
		reject     func(http.ResponseWriter)
		wantTiers  []any
		wantFailed bool
	}{
		{name: "opted in", fallback: true, reject: unavailable, wantTiers: []any{"flex", "flex", "flex", "default"}},
		{name: "not opted in", reject: unavailable, wantTiers: []any{"flex", "flex", "flex"}, wantFailed: true},
		{name: "ordinary rate limit", fallback: true, reject: rateLimited, wantTiers: []any{"flex", "flex", "flex"}, wantFailed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var rec callLog
			cfg := config(t)
			cfg.ServiceTier = responses.ResponseNewParamsServiceTierFlex
			cfg.FlexStandardFallback = tt.fallback
			e := serve(t, func(w http.ResponseWriter, r *http.Request) {
				got := rec.add(t, r)
				if got.body["service_tier"] == "flex" {
					tt.reject(w)
					return
				}
				emit(w, submit("submit", "done"))
			}, cfg)
			got, err := e.Execute(t.Context(), request{}, map[string]toolcall.Tool[answer]{})
			if (err != nil) != tt.wantFailed {
				t.Fatalf("Execute error = %v, want failure = %t", err, tt.wantFailed)
			}
			if err == nil && got.Text != "done" {
				t.Errorf("answer = %q, want done", got.Text)
			}
			var tiers []any
			for _, r := range rec.all() {
				tiers = append(tiers, r.body["service_tier"])
			}
			if diff := cmp.Diff(tt.wantTiers, tiers); diff != "" {
				t.Errorf("service tiers (-want, +got):\n%s", diff)
			}
		})
	}
}

func TestBackgroundWindowPolling(t *testing.T) {
	t.Parallel()
	for _, window := range []string{"2h", "8h"} {
		t.Run(window, func(t *testing.T) {
			t.Parallel()
			var rec callLog
			cfg := config(t)
			cfg.BackgroundWindow = window
			cfg.BackgroundPollInterval = time.Millisecond
			polls := 0
			e := serve(t, func(w http.ResponseWriter, r *http.Request) {
				rec.add(t, r)
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/responses":
					writeResponse(w, "queued")
				case r.Method == http.MethodGet && r.URL.Path == "/responses/"+backgroundID:
					polls++
					if polls < 3 {
						writeResponse(w, "in_progress")
						return
					}
					writeResponse(w, "completed", submit("submit", "done"))
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
			}, cfg)
			got, err := e.Execute(t.Context(), request{}, map[string]toolcall.Tool[answer]{})
			if err != nil {
				t.Fatal(err)
			}
			if got.Text != "done" {
				t.Errorf("answer = %q, want done", got.Text)
			}
			requests := rec.all()
			if len(requests) != 4 {
				t.Fatalf("requests = %d, want 1 create and 3 polls", len(requests))
			}
			create := requests[0].body
			if create["background"] != true || create["service_tier"] != "default" || create["store"] != false {
				t.Errorf("create: background=%v service_tier=%v store=%v", create["background"], create["service_tier"], create["store"])
			}
			if _, ok := create["stream"]; ok {
				t.Error("background create set stream")
			}
			if diff := cmp.Diff(map[string]any{"completion_window": window}, create["background_options"]); diff != "" {
				t.Errorf("background_options (-want, +got):\n%s", diff)
			}
			if !strings.Contains(requests[1].query, "include") {
				t.Errorf("poll query %q does not ask for the included reasoning state", requests[1].query)
			}
		})
	}
}

func TestBackgroundCancelsPendingResponse(t *testing.T) {
	t.Parallel()
	var rec callLog
	cfg := config(t)
	cfg.BackgroundWindow = "8h"
	cfg.BackgroundPollInterval = time.Millisecond
	// The run ends at its first poll, after the create call has returned an
	// ID, rather than on a timer that a slow create call could outlast.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e := serve(t, func(w http.ResponseWriter, r *http.Request) {
		rec.add(t, r)
		if r.Method == http.MethodPost && r.URL.Path == "/responses" {
			writeResponse(w, "queued")
			return
		}
		if r.Method == http.MethodGet {
			cancel()
		}
		writeResponse(w, "in_progress")
	}, cfg)
	_, err := e.Execute(ctx, request{}, map[string]toolcall.Tool[answer]{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Execute error = %v, want canceled", err)
	}
	var cancelled bool
	for _, r := range rec.all() {
		cancelled = cancelled || r.method == http.MethodPost && r.path == "/responses/"+backgroundID+"/cancel"
	}
	if !cancelled {
		t.Error("the pending response was not cancelled")
	}
}

func TestBackgroundFailedResponse(t *testing.T) {
	t.Parallel()
	cfg := config(t)
	cfg.BackgroundWindow = "2h"
	cfg.BackgroundPollInterval = time.Millisecond
	e := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			writeResponse(w, "queued")
			return
		}
		writeResponse(w, "failed")
	}, cfg)
	_, err := e.Execute(t.Context(), request{}, map[string]toolcall.Tool[answer]{})
	if err == nil || !strings.Contains(err.Error(), "response.failed") {
		t.Fatalf("Execute error = %v, want a failed response", err)
	}
}

func TestFlexFallbackSendsOnce(t *testing.T) {
	t.Parallel()
	var rec callLog
	cfg := config(t)
	cfg.ServiceTier = responses.ResponseNewParamsServiceTierFlex
	cfg.FlexStandardFallback = true
	e := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if rec.add(t, r).body["service_tier"] == "flex" {
			writeAPIError(w, http.StatusTooManyRequests, "resource_unavailable", "Resource Unavailable")
			return
		}
		writeAPIError(w, http.StatusServiceUnavailable, "server_error", "unavailable")
	}, cfg)
	if _, err := e.Execute(t.Context(), request{}, map[string]toolcall.Tool[answer]{}); err == nil {
		t.Fatal("Execute succeeded, want the standard tier's failure")
	}
	standard := 0
	for _, r := range rec.all() {
		if r.body["service_tier"] == "default" {
			standard++
		}
	}
	if standard != 1 {
		t.Errorf("standard requests = %d, want 1", standard)
	}
}

func TestBackgroundPollFailureKeepsResponse(t *testing.T) {
	t.Parallel()
	var rec callLog
	cfg := config(t)
	cfg.BackgroundWindow = "2h"
	cfg.BackgroundPollInterval = time.Millisecond
	e := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch got := rec.add(t, r); {
		case got.method == http.MethodPost && got.path == "/responses":
			writeResponse(w, "queued")
		case got.method == http.MethodGet:
			writeAPIError(w, http.StatusServiceUnavailable, "server_error", "unavailable")
		default:
			writeResponse(w, "cancelled")
		}
	}, cfg)
	if _, err := e.Execute(t.Context(), request{}, map[string]toolcall.Tool[answer]{}); err == nil {
		t.Fatal("Execute succeeded, want the poll failure")
	}
	var creates, cancels int
	for _, r := range rec.all() {
		switch {
		case r.method == http.MethodPost && r.path == "/responses":
			creates++
		case r.method == http.MethodPost && r.path == "/responses/"+backgroundID+"/cancel":
			cancels++
		}
	}
	if creates != 1 || cancels != 1 {
		t.Errorf("creates = %d, cancels = %d, want 1 and 1", creates, cancels)
	}
}

func TestBackgroundPollToleratesTransientFailures(t *testing.T) {
	t.Parallel()
	var rec callLog
	cfg := config(t)
	cfg.BackgroundWindow = "8h"
	cfg.BackgroundPollInterval = time.Millisecond
	polls := 0
	e := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch got := rec.add(t, r); {
		case got.method == http.MethodPost && got.path == "/responses":
			writeResponse(w, "queued")
		case got.method == http.MethodGet:
			polls++
			switch polls {
			case 1:
				writeAPIError(w, http.StatusServiceUnavailable, "server_error", "unavailable")
			case 2:
				// A body that does not decode stands in for a broken connection.
				_, _ = io.WriteString(w, "{")
			default:
				writeResponse(w, "completed", submit("submit", "done"))
			}
		default:
			t.Errorf("unexpected %s %s", got.method, got.path)
		}
	}, cfg)
	got, err := e.Execute(t.Context(), request{}, map[string]toolcall.Tool[answer]{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != "done" {
		t.Errorf("answer = %q, want done", got.Text)
	}
	if polls != 3 {
		t.Errorf("polls = %d, want 3", polls)
	}
}

func TestBackgroundRequestTimeoutHidesResponseID(t *testing.T) {
	t.Parallel()
	cfg := config(t)
	cfg.BackgroundWindow = "2h"
	cfg.BackgroundPollInterval = time.Millisecond
	cfg.RequestTimeout = 50 * time.Millisecond
	e := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			<-r.Context().Done()
			return
		}
		writeResponse(w, "queued")
	}, cfg)
	_, err := e.Execute(t.Context(), request{}, map[string]toolcall.Tool[answer]{})
	if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), backgroundID) {
		t.Errorf("Execute error = %v, want a bare deadline error", err)
	}
}

func TestBackgroundMalformedResponses(t *testing.T) {
	t.Parallel()
	const marker = "provider-text-marker"
	tests := []struct {
		name  string
		write func(http.ResponseWriter)
	}{
		{name: "null", write: func(w http.ResponseWriter) { _, _ = io.WriteString(w, "null") }},
		{name: "unknown status", write: func(w http.ResponseWriter) {
			_, _ = io.WriteString(w, `{"id":"`+backgroundID+`","status":"`+marker+`"}`)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := config(t)
			cfg.BackgroundWindow = "2h"
			cfg.BackgroundPollInterval = time.Millisecond
			e := serve(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost && !strings.HasSuffix(r.URL.Path, "/cancel") {
					writeResponse(w, "queued")
					return
				}
				tt.write(w)
			}, cfg)
			_, err := e.Execute(t.Context(), request{}, map[string]toolcall.Tool[answer]{})
			if err == nil || strings.Contains(err.Error(), marker) {
				t.Errorf("Execute error = %v, want a fixed error without provider text", err)
			}
		})
	}
}

func TestServiceTierConfigValidation(t *testing.T) {
	t.Parallel()
	flex := responses.ResponseNewParamsServiceTierFlex
	tests := []struct {
		name   string
		mutate func(*Config[answer])
	}{
		{name: "unknown window", mutate: func(c *Config[answer]) { c.BackgroundWindow = "4h" }},
		{name: "fallback without flex", mutate: func(c *Config[answer]) { c.FlexStandardFallback = true }},
		{name: "background on priority", mutate: func(c *Config[answer]) { c.ServiceTier, c.BackgroundWindow = "priority", "2h" }},
		{name: "background on flex", mutate: func(c *Config[answer]) { c.ServiceTier, c.BackgroundWindow = flex, "2h" }},
		{name: "negative poll interval", mutate: func(c *Config[answer]) { c.BackgroundPollInterval = -1 }},
		{name: "background with suspend on submit", mutate: func(c *Config[answer]) { c.BackgroundWindow, c.SuspendOnSubmit = "2h", true }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := config(t)
			tt.mutate(&cfg)
			if _, err := New[request](responses.ResponseService{}, cfg); err == nil {
				t.Error("New succeeded, want an error")
			}
		})
	}
}
