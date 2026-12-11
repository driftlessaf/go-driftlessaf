/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package responsesexecutor

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"time"

	"chainguard.dev/driftlessaf/agents/internal/calltiming"
	"github.com/chainguard-dev/clog"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"
)

// request sends one Responses request and returns the completed response,
// streaming it unless a background window is configured.
func (e *executor[Request, Response]) request(ctx context.Context, params responses.ResponseNewParams, timer *calltiming.Timer) (*responses.Response, error) {
	if e.config.BackgroundWindow != "" {
		return e.background(ctx, params, timer)
	}
	return e.stream(ctx, params, timer)
}

// background creates a background response and polls it until it reaches a
// terminal status. Once the create call returns an ID, an error cancels the
// response in case it is still pending, and is never one the caller retries,
// since a retry would create a second response.
func (e *executor[Request, Response]) background(ctx context.Context, params responses.ResponseNewParams, timer *calltiming.Timer) (*responses.Response, error) {
	created, err := e.call(ctx, func(ctx context.Context) (*responses.Response, error) {
		return e.client.New(timer.Context(ctx), params, option.WithMaxRetries(0), option.WithMiddleware(boundWire))
	})
	if err != nil {
		return nil, err
	}
	id := created.ID
	if id == "" {
		return nil, errors.New("responses background request returned no response ID")
	}
	out, err := e.poll(ctx, id, created, params.Include)
	if err != nil {
		e.cancelBackground(ctx, id)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// A retryable HTTP status would make the caller create the response again.
		if retryable(err) {
			return nil, errors.New("responses background poll failed after retries: " + err.Error())
		}
		return nil, err
	}
	return out, nil
}

// maxPollFailures bounds the polls in a row that may fail before a background
// run gives up. A failure costs only the poll interval, and a wait of hours
// will meet a few.
const maxPollFailures = 10

// poll waits for the response id, last seen as current, to finish. A poll is
// a GET, so a failure that may be transient is followed by the next poll
// rather than ending the run.
func (e *executor[Request, Response]) poll(ctx context.Context, id string, current *responses.Response, include []responses.ResponseIncludable) (*responses.Response, error) {
	interval := cmp.Or(e.config.BackgroundPollInterval, 15*time.Second)
	for failures := 0; !terminal(current.Status); {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}
		next, err := e.call(ctx, func(ctx context.Context) (*responses.Response, error) {
			return e.client.Get(ctx, id, responses.ResponseGetParams{Include: include}, option.WithMaxRetries(0), option.WithMiddleware(boundWire))
		})
		if err != nil {
			failures++
			if ctx.Err() == nil && pollTransient(err) && failures < maxPollFailures {
				clog.WarnContext(ctx, "Responses background poll failed; polling again", "error", err, "failures", failures)
				continue
			}
			return nil, err
		}
		failures = 0
		current = next
	}
	switch current.Status {
	case responses.ResponseStatusCompleted:
		if current.ID == "" || !current.Usage.JSON.InputTokens.Valid() || !current.Usage.JSON.OutputTokens.Valid() {
			return nil, errors.New("responses completion is missing identity or token usage")
		}
		return current, nil
	case responses.ResponseStatusFailed, responses.ResponseStatusIncomplete, responses.ResponseStatusCancelled:
		return nil, safeStreamFailure(responses.ResponseStreamEventUnion{Type: "response." + string(current.Status), Response: *current}, nil, safeResponseID(id))
	}
	return nil, errors.New("responses background request has an unrecognized status")
}

// terminal reports whether status ends polling. Only the two pending statuses
// continue it.
func terminal(status responses.ResponseStatus) bool {
	return status != responses.ResponseStatusQueued && status != responses.ResponseStatusInProgress
}

// call runs one HTTP call under the request timeout and returns a sanitized
// error, or a bare context error.
func (e *executor[Request, Response]) call(ctx context.Context, do func(context.Context) (*responses.Response, error)) (*responses.Response, error) {
	if e.config.RequestTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.config.RequestTimeout)
		defer cancel()
	}
	out, err := do(ctx)
	switch {
	case err == nil && out == nil:
		return nil, errors.New("responses background request returned no response")
	case err == nil:
		return out, nil
	case errors.Is(err, context.DeadlineExceeded):
		// The SDK's wrapper carries the request URL, which holds the response ID.
		return nil, context.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		return nil, context.Canceled
	}
	if api, ok := errors.AsType[*openai.Error](err); ok {
		return nil, safeHTTPFailure(api)
	}
	return nil, errTransport
}

// errTransport is a background call that failed before an HTTP status was
// read, or whose body could not be decoded.
var errTransport = errors.New("responses background request transport or decoding failure")

// pollTransient reports whether a failed poll may succeed if repeated: a
// retryable HTTP status, a transport or decoding failure, or the per-call
// deadline.
func pollTransient(err error) bool {
	return retryable(err) || errors.Is(err, errTransport) || errors.Is(err, context.DeadlineExceeded)
}

// cancelBackground asks OpenAI to stop response id, after the run that
// created it gave up. It is best effort.
func (e *executor[Request, Response]) cancelBackground(ctx context.Context, id string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if _, err := e.client.Cancel(ctx, id, option.WithMaxRetries(0), option.WithMiddleware(boundWire)); err != nil {
		status := http.StatusOK
		if api, ok := errors.AsType[*openai.Error](err); ok {
			status = api.StatusCode
		}
		clog.WarnContext(ctx, "Cancelling an abandoned background response failed", "response_id", safeResponseID(id), "status", status)
	}
}
