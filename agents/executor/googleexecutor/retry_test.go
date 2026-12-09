/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package googleexecutor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"syscall"
	"testing"

	"google.golang.org/api/googleapi"
	"google.golang.org/genai"
)

func TestIsRetryableVertexError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil error", err: nil, want: false},
		// googleapi.Error with HTTP status codes
		{name: "429 googleapi", err: &googleapi.Error{Code: http.StatusTooManyRequests, Message: "rate limited"}, want: true},
		{name: "499 googleapi", err: &googleapi.Error{Code: 499, Message: "The operation was cancelled."}, want: true},
		{name: "500 googleapi", err: &googleapi.Error{Code: http.StatusInternalServerError, Message: "internal"}, want: true},
		{name: "502 googleapi", err: &googleapi.Error{Code: http.StatusBadGateway, Message: "bad gateway"}, want: true},
		{name: "503 googleapi", err: &googleapi.Error{Code: http.StatusServiceUnavailable, Message: "unavailable"}, want: true},
		{name: "504 googleapi", err: &googleapi.Error{Code: http.StatusGatewayTimeout, Message: "timeout"}, want: true},
		{name: "504 genai", err: genai.APIError{Code: http.StatusGatewayTimeout, Message: "Deadline expired", Status: "DEADLINE_EXCEEDED"}, want: true},
		{name: "403 googleapi", err: &googleapi.Error{Code: http.StatusForbidden, Message: "forbidden"}, want: false},
		{name: "404 googleapi", err: &googleapi.Error{Code: http.StatusNotFound, Message: "not found"}, want: false},
		{name: "400 googleapi", err: &googleapi.Error{Code: http.StatusBadRequest, Message: "bad request"}, want: false},
		// String-based fallback for non-googleapi errors
		{name: "RESOURCE_EXHAUSTED string", err: errors.New("googleapi: RESOURCE_EXHAUSTED"), want: true},
		{name: "Resource exhausted string", err: errors.New("Resource exhausted: too many requests"), want: true},
		{name: "rate limit string", err: errors.New("rate limit exceeded"), want: true},
		{name: "Overloaded string", err: errors.New("model Overloaded, try again"), want: true},
		{name: "quota exceeded string", err: errors.New("quota exceeded for project"), want: true},
		{name: "Internal error string", err: errors.New("Internal error occurred"), want: true},
		{name: "server error string", err: errors.New("server error: please retry"), want: true},
		{name: "permission denied string", err: errors.New("permission denied: insufficient access"), want: false},
		{name: "not found string", err: errors.New("model not found"), want: false},
		{name: "invalid argument string", err: errors.New("invalid argument: bad request"), want: false},
		{name: "auth error string", err: errors.New("authentication failed"), want: false},
		{name: "UNAVAILABLE string", err: errors.New("Error 503, Message: Visibility check was unavailable. Please retry the request, Status: UNAVAILABLE, Details: []"), want: true},
		{name: "unavailable lowercase string", err: errors.New("service unavailable: please retry"), want: true},
		{name: "DEADLINE_EXCEEDED string", err: errors.New("Error 504, Message: Deadline expired, Status: DEADLINE_EXCEEDED"), want: true},
		{name: "request context deadline requires opt-in", err: fmt.Errorf("request failed: %w", context.DeadlineExceeded), want: false},
		// Structured codes whose message text matches a transient keyword
		// must still retry: a real Vertex 529 always carries "Overloaded".
		{name: "structured 401 with retryable message", err: &googleapi.Error{Code: http.StatusUnauthorized, Message: "rate limit"}, want: true},
		{name: "structured 529 falls through on Overloaded", err: &googleapi.Error{Code: 529, Message: "Overloaded"}, want: true},
		// Transport drops carry no status: the request was sound, so a
		// re-send is retried. The shapes are the shared classifier's.
		{name: "TCP reset by peer", err: fmt.Errorf("doRequest: error sending request: %w", &net.OpError{Op: "read", Net: "tcp", Err: &os.SyscallError{Syscall: "read", Err: syscall.ECONNRESET}}), want: true},
		{name: "body ended early", err: fmt.Errorf("reading body: %w", io.ErrUnexpectedEOF), want: true},
		{name: "client connection lost", err: errors.New("http2: client connection lost"), want: true},
		{name: "graceful GOAWAY", err: errors.New(`http2: server sent GOAWAY and closed the connection; LastStreamID=605, ErrCode=NO_ERROR, debug=""`), want: true},
		{name: "GOAWAY with a real code", err: errors.New(`http2: server sent GOAWAY and closed the connection; LastStreamID=605, ErrCode=ENHANCE_YOUR_CALM, debug=""`), want: false},
		{name: "connection refused", err: &net.OpError{Op: "dial", Net: "tcp", Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED}}, want: false},
		{name: "plain EOF", err: io.EOF, want: false},
		{name: "reset under the request deadline", err: fmt.Errorf("%w: %w", context.DeadlineExceeded, &net.OpError{Op: "read", Net: "tcp", Err: &os.SyscallError{Syscall: "read", Err: syscall.ECONNRESET}}), want: false},
		// An API error is the provider's verdict, so its message is never
		// read as a transport drop.
		{name: "genai 400 quoting a GOAWAY", err: genai.APIError{Code: http.StatusBadRequest, Message: `http2: server sent GOAWAY and closed the connection; LastStreamID=1, ErrCode=NO_ERROR, debug=""`}, want: false},
		{name: "googleapi 400 quoting a lost connection", err: &googleapi.Error{Code: http.StatusBadRequest, Message: "http2: client connection lost"}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := isRetryableVertexError(tt.err); got != tt.want {
				t.Errorf("isRetryableVertexError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// TestIsCapacityRejection checks that only a structured provider verdict
// counts as a capacity rejection; keyword matches in message text do not.
func TestIsCapacityRejection(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil error", err: nil, want: false},
		{name: "429 genai", err: genai.APIError{Code: http.StatusTooManyRequests, Message: "Resource exhausted", Status: "RESOURCE_EXHAUSTED"}, want: true},
		{name: "429 genai pointer", err: &genai.APIError{Code: http.StatusTooManyRequests}, want: true},
		{name: "RESOURCE_EXHAUSTED status genai", err: genai.APIError{Status: "RESOURCE_EXHAUSTED"}, want: true},
		{name: "wrapped 429 genai", err: fmt.Errorf("send failed after 5 retries: %w", genai.APIError{Code: http.StatusTooManyRequests}), want: true},
		{name: "429 googleapi", err: &googleapi.Error{Code: http.StatusTooManyRequests}, want: true},
		{name: "503 genai", err: genai.APIError{Code: http.StatusServiceUnavailable, Status: "UNAVAILABLE"}, want: false},
		{name: "529 googleapi overloaded", err: &googleapi.Error{Code: 529, Message: "Overloaded"}, want: false},
		{name: "400 genai quoting RESOURCE_EXHAUSTED", err: genai.APIError{Code: http.StatusBadRequest, Message: "RESOURCE_EXHAUSTED", Status: "INVALID_ARGUMENT"}, want: false},
		{name: "RESOURCE_EXHAUSTED string", err: errors.New("rpc error: code = ResourceExhausted desc = RESOURCE_EXHAUSTED"), want: false},
		{name: "context deadline", err: context.DeadlineExceeded, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := isCapacityRejection(tt.err); got != tt.want {
				t.Errorf("isCapacityRejection(%v): got = %v, want = %v", tt.err, got, tt.want)
			}
		})
	}
}

// TestIsCacheRejection checks that only a provider 4xx an immediate retry
// would repeat holds cache creation; a transient code, cancellation or a
// transport error must not, since an executor outlives any one request.
func TestIsCacheRejection(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "400 genai", err: genai.APIError{Code: http.StatusBadRequest, Message: "Model does not support explicit context caching.", Status: "INVALID_ARGUMENT"}, want: true},
		{name: "403 googleapi", err: &googleapi.Error{Code: http.StatusForbidden, Message: "forbidden"}, want: true},
		{name: "404 googleapi", err: &googleapi.Error{Code: http.StatusNotFound, Message: "not found"}, want: true},
		{name: "408 googleapi", err: &googleapi.Error{Code: http.StatusRequestTimeout, Message: "request timeout"}, want: false},
		{name: "429 genai", err: genai.APIError{Code: http.StatusTooManyRequests, Message: "Resource exhausted", Status: "RESOURCE_EXHAUSTED"}, want: false},
		{name: "499 googleapi", err: &googleapi.Error{Code: 499, Message: "The operation was cancelled."}, want: false},
		{name: "503 genai", err: genai.APIError{Code: http.StatusServiceUnavailable, Message: "unavailable", Status: "UNAVAILABLE"}, want: false},
		{name: "context canceled", err: fmt.Errorf("creating cached content: %w", context.Canceled), want: false},
		{name: "context deadline", err: fmt.Errorf("creating cached content: %w", context.DeadlineExceeded), want: false},
		{name: "transport error", err: errors.New("read tcp 10.0.0.1:443: connection reset by peer"), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := isCacheRejection(tt.err); got != tt.want {
				t.Errorf("isCacheRejection(%v): got = %v, want = %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestResponseCodeFromError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want int
	}{
		{name: "nil error maps to 0", err: nil, want: 0},
		// googleapi.Error: code copied verbatim
		{name: "429 googleapi", err: &googleapi.Error{Code: http.StatusTooManyRequests}, want: 429},
		{name: "500 googleapi", err: &googleapi.Error{Code: http.StatusInternalServerError}, want: 500},
		{name: "529 googleapi", err: &googleapi.Error{Code: 529}, want: 529},
		{name: "403 googleapi", err: &googleapi.Error{Code: http.StatusForbidden}, want: 403},
		{name: "wrapped 429 googleapi", err: fmt.Errorf("send: %w", &googleapi.Error{Code: http.StatusTooManyRequests}), want: 429},
		// googleapi.Error without a code: mapped from its message, since a zero
		// code would read as success.
		{name: "googleapi without a code", err: &googleapi.Error{Message: "rate limit"}, want: 429},
		{name: "opaque googleapi without a code", err: &googleapi.Error{Message: "something weird happened"}, want: -1},
		{name: "504 genai", err: genai.APIError{Code: http.StatusGatewayTimeout, Status: "DEADLINE_EXCEEDED"}, want: 504},
		{name: "504 genai pointer", err: &genai.APIError{Code: http.StatusGatewayTimeout, Status: "DEADLINE_EXCEEDED"}, want: 504},
		{name: "wrapped 504 genai", err: fmt.Errorf("send: %w", genai.APIError{Code: http.StatusGatewayTimeout, Status: "DEADLINE_EXCEEDED"}), want: 504},
		{name: "RESOURCE_EXHAUSTED genai without a code", err: genai.APIError{Message: "Resource exhausted.", Status: "RESOURCE_EXHAUSTED"}, want: 429},
		{name: "status wins over message without a code", err: genai.APIError{Message: "rate limit service unavailable", Status: "UNAVAILABLE"}, want: 503},
		{name: "unrecognized status without a code", err: genai.APIError{Message: "rate limit", Status: "FAILED_PRECONDITION"}, want: -1},
		{name: "message without a code or status", err: genai.APIError{Message: "Resource exhausted."}, want: 429},
		{name: "request context deadline is unknown without opt-in", err: fmt.Errorf("request failed: %w", context.DeadlineExceeded), want: -1},
		// gRPC string fallbacks
		{name: "RESOURCE_EXHAUSTED", err: errors.New("rpc error: code = ResourceExhausted desc = quota"), want: 429},
		{name: "rate limit", err: errors.New("rate limit exceeded"), want: 429},
		{name: "Overloaded", err: errors.New("model Overloaded, try again"), want: 529},
		{name: "UNAVAILABLE", err: errors.New("Status: UNAVAILABLE, Details: []"), want: 503},
		{name: "CANCELLED", err: errors.New("rpc error: code = CANCELLED"), want: 499},
		{name: "Internal error", err: errors.New("Internal error occurred"), want: 500},
		{name: "DEADLINE_EXCEEDED", err: errors.New("Status: DEADLINE_EXCEEDED"), want: 504},
		// Unrecognised → -1, surfaced as "unknown" by the telemetry recorder
		{name: "opaque error maps to -1", err: errors.New("something weird happened"), want: -1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := responseCodeFromError(tt.err); got != tt.want {
				t.Errorf("responseCodeFromError(%v) = %d, want %d", tt.err, got, tt.want)
			}
		})
	}
}

func TestResponseCodeFromErrorWithRequestTimeout(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want int
	}{
		{
			name: "marked request timeout",
			err:  requestTimeoutError{err: context.DeadlineExceeded},
			want: 504,
		},
		{
			name: "wrapped marked request timeout",
			err:  fmt.Errorf("request failed: %w", requestTimeoutError{err: context.DeadlineExceeded}),
			want: 504,
		},
		{
			name: "overall context deadline remains unknown",
			err:  context.DeadlineExceeded,
			want: -1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := responseCodeFromErrorWithRequestTimeout(tt.err); got != tt.want {
				t.Errorf("responseCodeFromErrorWithRequestTimeout(%v) = %d, want %d", tt.err, got, tt.want)
			}
		})
	}
}

func TestMarkRequestTimeout(t *testing.T) {
	t.Parallel()

	t.Run("marks request deadline while outer context is active", func(t *testing.T) {
		t.Parallel()
		err := markRequestTimeout(t.Context(), context.DeadlineExceeded, true)
		if _, ok := errors.AsType[requestTimeoutError](err); !ok {
			t.Fatalf("markRequestTimeout() = %T, want requestTimeoutError", err)
		}
	})

	t.Run("does not mark when disabled", func(t *testing.T) {
		t.Parallel()
		err := markRequestTimeout(t.Context(), context.DeadlineExceeded, false)
		if _, ok := errors.AsType[requestTimeoutError](err); ok {
			t.Fatalf("markRequestTimeout() = %T, want unmarked error", err)
		}
	})

	t.Run("does not mark an expired outer context", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := markRequestTimeout(ctx, context.DeadlineExceeded, true)
		if _, ok := errors.AsType[requestTimeoutError](err); ok {
			t.Fatalf("markRequestTimeout() = %T, want unmarked error", err)
		}
	})
}

func TestResponseCodeFromMessage(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		s    string
		want int
	}{
		{name: "RESOURCE_EXHAUSTED", s: "rpc error: code = ResourceExhausted desc = quota", want: 429},
		{name: "rate limit", s: "rate limit exceeded", want: 429},
		{name: "Overloaded", s: "model Overloaded, try again", want: 529},
		{name: "UNAVAILABLE", s: "Status: UNAVAILABLE", want: 503},
		{name: "unavailable lowercase", s: "service unavailable", want: 503},
		{name: "CANCELLED", s: "rpc error: code = CANCELLED", want: 499},
		{name: "Internal error", s: "Internal error occurred", want: 500},
		{name: "server error", s: "server error: please retry", want: 500},
		{name: "DEADLINE_EXCEEDED", s: "Status: DEADLINE_EXCEEDED", want: 504},
		{name: "no match", s: "permission denied", want: -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := responseCodeFromMessage(tt.s); got != tt.want {
				t.Errorf("responseCodeFromMessage(%q) = %d, want %d", tt.s, got, tt.want)
			}
		})
	}
}

func TestIsRetryableVertexError_WrappedError(t *testing.T) {
	t.Parallel()

	t.Run("wrapped googleapi error", func(t *testing.T) {
		t.Parallel()
		original := &googleapi.Error{Code: 499, Message: "The operation was cancelled."}
		wrapped := fmt.Errorf("failed to send tool responses: %w", original)

		if !isRetryableVertexError(wrapped) {
			t.Error("isRetryableVertexError() = false, want true for wrapped 499 googleapi.Error")
		}
	})

	t.Run("wrapped ResourceExhausted string", func(t *testing.T) {
		t.Parallel()
		original := errors.New("rpc error: code = ResourceExhausted desc = 429")
		wrapped := fmt.Errorf("send_initial_message failed after 5 retries: %w", original)

		if !isRetryableVertexError(wrapped) {
			t.Error("isRetryableVertexError() = false, want true for wrapped ResourceExhausted error")
		}
	})
}

func TestIsRetryableVertexErrorWithin(t *testing.T) {
	t.Parallel()

	active := t.Context()
	if isRetryableVertexErrorWithin(active, context.DeadlineExceeded, false) {
		t.Error("request deadline without opt-in = retryable, want non-retryable")
	}
	if !isRetryableVertexErrorWithin(active, context.DeadlineExceeded, true) {
		t.Error("active context request deadline = non-retryable, want retryable")
	}

	expired, cancel := context.WithCancel(t.Context())
	cancel()
	if isRetryableVertexErrorWithin(expired, context.DeadlineExceeded, true) {
		t.Error("expired overall context deadline = retryable, want non-retryable")
	}
}
