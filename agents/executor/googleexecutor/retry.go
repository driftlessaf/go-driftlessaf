/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package googleexecutor

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"chainguard.dev/driftlessaf/agents/executor/internal/execshared"
	"google.golang.org/api/googleapi"
	"google.golang.org/genai"
)

// requestTimeoutError marks a deadline that came from the GenAI client's
// per-request timeout, rather than from the caller's overall context. Keeping
// that distinction in the error chain lets retry and telemetry treat provider
// attempt timeouts as 504s without misclassifying operation-level expiry.
type requestTimeoutError struct {
	err error
}

func (e requestTimeoutError) Error() string { return e.err.Error() }
func (e requestTimeoutError) Unwrap() error { return e.err }

// responseCodeFromError maps a Vertex API error to an HTTP-style response code.
// Returns 0 for nil err (the success path; the caller chooses how to render
// that), the structured HTTP code if the error wraps a genai.APIError or
// *googleapi.Error,
// otherwise the code recovered from gRPC keywords in the error text, or -1
// for errors that don't carry a recognisable status — so the counter never
// silently drops a request.
//
// This is the single source of truth for "what HTTP code did we observe":
// isRetryableVertexError consults this and responseCodeFromMessage so the
// keyword list lives in one place.
func responseCodeFromError(err error) int {
	if err == nil {
		return 0
	}
	// The legacy googleapi error used by older clients is checked after the
	// GenAI one. A structured error without a code, such as a body that names only
	// RESOURCE_EXHAUSTED, is mapped from its status, and from its message
	// only when it has no status either; a zero code would read as success.
	if genaiErr, ok := genaiAPIError(err); ok {
		switch {
		case genaiErr.Code != 0:
			return genaiErr.Code
		case genaiErr.Status != "":
			return responseCodeFromMessage(genaiErr.Status)
		}
	} else if apiErr, ok := errors.AsType[*googleapi.Error](err); ok && apiErr.Code != 0 {
		return apiErr.Code
	}
	return responseCodeFromMessage(err.Error())
}

// genaiAPIError returns the genai.APIError in err's chain. The GenAI SDK
// returns it as a value today, while callers may wrap a pointer themselves.
func genaiAPIError(err error) (genai.APIError, bool) {
	if ptr, ok := errors.AsType[*genai.APIError](err); ok && ptr != nil {
		return *ptr, true
	}
	return errors.AsType[genai.APIError](err)
}

// responseCodeFromErrorWithRequestTimeout additionally maps explicitly marked
// per-request timeouts to 504. A bare context.DeadlineExceeded remains unknown
// because it may represent expiry of the caller's overall operation.
func responseCodeFromErrorWithRequestTimeout(err error) int {
	if _, ok := errors.AsType[requestTimeoutError](err); ok {
		return 504
	}
	return responseCodeFromError(err)
}

// markRequestTimeout preserves whether a context deadline came from the
// client's request timeout. If the caller's context has expired, the error is
// left unmarked so telemetry and retry policy do not report it as a provider
// timeout.
func markRequestTimeout(ctx context.Context, err error, enabled bool) error {
	if enabled && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return requestTimeoutError{err: err}
	}
	return err
}

// responseCodeFromMessage recovers an HTTP-style code from gRPC keywords in
// the message text alone (RESOURCE_EXHAUSTED → 429, UNAVAILABLE → 503, …).
// Returns -1 if no keyword matches. Vertex returns these gRPC keywords both
// in plain string errors and inside *googleapi.Error.Message, so this lives
// as its own helper: responseCodeFromError uses it as a fallback when the
// error has no structured code, and isRetryableVertexError consults it
// whenever the structured code (if any) doesn't decide the question — a
// 529 with "Overloaded" in the message is the canonical case.
func responseCodeFromMessage(s string) int {
	switch {
	case strings.Contains(s, "RESOURCE_EXHAUSTED"),
		strings.Contains(s, "ResourceExhausted"),
		strings.Contains(s, "Resource exhausted"),
		strings.Contains(s, "rate limit"),
		strings.Contains(s, "quota exceeded"):
		return 429
	case strings.Contains(s, "Overloaded"):
		return 529
	case strings.Contains(s, "UNAVAILABLE"),
		strings.Contains(s, "unavailable"):
		return 503
	case strings.Contains(s, "DEADLINE_EXCEEDED"),
		strings.Contains(s, "DeadlineExceeded"):
		return 504
	case strings.Contains(s, "CANCELLED"):
		return 499
	case strings.Contains(s, "Internal error"),
		strings.Contains(s, "server error"):
		return 500
	}
	return -1
}

// isRetryableVertexError reports whether err is a transient Vertex AI failure
// worth retrying. An error is retryable if EITHER its structured
// genai.APIError.Code or *googleapi.Error.Code is in the retryable set OR its
// message text matches a retryable gRPC keyword. Both signals are needed:
// Vertex sometimes returns a structured error whose code we don't classify
// as retryable (e.g. 529) but whose message is unambiguously transient (e.g.
// "Overloaded"), and conversely gRPC errors that surface as plain strings
// have no structured code at all. A transport drop (isTransportDrop) carries
// no status and is retryable too: the request itself was sound.
func isRetryableVertexError(err error) bool {
	if err == nil {
		return false
	}
	if isTransportDrop(err) {
		return true
	}
	switch responseCodeFromError(err) {
	case 429, // rate limited
		499, // client closed request / cancelled (Vertex AI DSQ)
		500, // internal
		502, // bad gateway
		503, // unavailable
		504, // gateway timeout / deadline exceeded
		529: // overloaded
		return true
	}
	// No early return — a structured non-retryable code may still carry an
	// unambiguously transient message.
	// Message-string fallback. Lists every code responseCodeFromMessage
	// can produce that we classify as retryable (note 529, which only
	// arrives via "Overloaded" string matches).
	switch responseCodeFromMessage(err.Error()) {
	case 429, 499, 500, 503, 504, 529:
		return true
	}
	return false
}

// isTransportDrop reports whether err is the transport dropping a request
// mid-flight; see execshared.IsTransportDrop for the shapes. The chat records
// a turn only once GenerateContent returns the whole generation, so a drop on
// any of a long decode's continuation requests leaves the history unchanged.
// A re-send then starts the generation again rather than repeating part of it.
func isTransportDrop(err error) bool {
	return execshared.IsTransportDrop(err, hasVertexVerdict)
}

// hasVertexVerdict reports whether err carries a Vertex AI API error: the
// provider answered the request, and its status code says how.
func hasVertexVerdict(err error) bool {
	if _, ok := errors.AsType[*genai.APIError](err); ok {
		return true
	}
	if _, ok := errors.AsType[genai.APIError](err); ok {
		return true
	}
	_, ok := errors.AsType[*googleapi.Error](err)
	return ok
}

// isCapacityRejection reports whether err is Vertex AI refusing a request for
// capacity: a structured 429 or RESOURCE_EXHAUSTED status. Matching message
// text alone does not count, so only a provider verdict can trigger a
// capacity fallback.
func isCapacityRejection(err error) bool {
	if apiErr, ok := genaiAPIError(err); ok {
		return apiErr.Code == http.StatusTooManyRequests || apiErr.Status == "RESOURCE_EXHAUSTED"
	}
	if apiErr, ok := errors.AsType[*googleapi.Error](err); ok {
		return apiErr.Code == http.StatusTooManyRequests
	}
	return false
}

// isCacheRejection reports whether a Caches.Create error is a provider
// rejection that an immediate retry would repeat: a 4xx other than a timeout,
// a rate limit or a cancellation. Transport errors and context expiry carry
// no 4xx code, so the next Execute tries again.
func isCacheRejection(err error) bool {
	code := responseCodeFromError(err)
	return code >= http.StatusBadRequest && code < http.StatusInternalServerError &&
		code != http.StatusRequestTimeout && !isRetryableVertexError(err)
}

// isCacheExpiredError reports whether err is Vertex AI rejecting a request
// because its CachedContent has expired. The provider signals this only as an
// INVALID_ARGUMENT whose message reads "Cache content <id> is expired.".
func isCacheExpiredError(err error) bool {
	if err == nil || responseCodeFromError(err) != http.StatusBadRequest {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Cache content") && strings.Contains(msg, "is expired")
}

// isCacheBelowMinimumError reports whether err is Vertex AI rejecting a
// CachedContent create for having fewer tokens than the model's minimum. The
// provider signals this only as an INVALID_ARGUMENT whose message reads "The
// minimum token count to start explicit caching is <n>.".
func isCacheBelowMinimumError(err error) bool {
	if err == nil || responseCodeFromError(err) != http.StatusBadRequest {
		return false
	}
	return strings.Contains(err.Error(), "minimum token count to start explicit caching")
}

// isRetryableVertexErrorWithin distinguishes an individual request timeout
// from expiry of the caller's overall operation. The former may be retried;
// the latter must propagate without starting more work or requesting a
// workqueue requeue.
func isRetryableVertexErrorWithin(ctx context.Context, err error, retryRequestTimeouts bool) bool {
	if ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return retryRequestTimeouts
	}
	return isRetryableVertexError(err)
}
