/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package dispatcher

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"chainguard.dev/driftlessaf/workqueue"
	"chainguard.dev/driftlessaf/workqueue/inmem"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestHandler_InterruptionsPreserveFailureBudget(t *testing.T) {
	for _, priorFailures := range []int{0, 4} {
		t.Run(fmt.Sprintf("prior_failures=%d", priorFailures), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const key = "interrupted-audit"
				const maxRetry = 5
				q := inmem.NewWorkQueue(1)
				if err := q.Queue(t.Context(), key, workqueue.Options{Priority: 100}); err != nil {
					t.Fatal(err)
				}
				fail := func(context.Context, string, workqueue.Options) error { return errors.New("audit failed") }
				opts := []Option{WithBackoff(func(int) time.Duration { return time.Second })}
				for range priorFailures {
					if err := HandleAsync(t.Context(), q, 1, 1, fail, maxRetry, opts...)(); err != nil {
						t.Fatal(err)
					}
					time.Sleep(time.Minute)
				}
				for range maxRetry + 1 {
					ctx, cancel := context.WithCancel(t.Context())
					calls := 0
					callback := ProcessCallback(func(ctx context.Context, _ *workqueue.ProcessRequest) (*workqueue.ProcessResponse, error) {
						calls++
						cancel()
						<-ctx.Done()
						return nil, status.FromContextError(ctx.Err()).Err()
					})
					response := httptest.NewRecorder()
					Handler(q, 1, 1, callback, maxRetry, WithShutdownContext(ctx)).ServeHTTP(response, httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil))
					cancel()
					if calls != 1 {
						t.Fatalf("callback calls: got = %d, want = 1", calls)
					}
					state, err := q.Get(t.Context(), key)
					if err != nil {
						t.Fatalf("Get after interruption: got = %v, want = nil", err)
					}
					if state.GetStatus() != workqueue.KeyState_QUEUED || state.GetAttempts() != int32(priorFailures) {
						t.Fatalf("after interruption: got = %v, want queued with %d prior failures", state, priorFailures)
					}
					delay := time.Until(time.Unix(state.GetNotBeforeTime(), 0))
					if delay < workqueue.DrainRequeueDelay-time.Second || delay >= workqueue.DrainRequeueDelay+workqueue.DrainRequeueJitter {
						t.Fatalf("requeue delay: got = %v, want drain schedule", delay)
					}
					time.Sleep(time.Minute)
				}
				for range maxRetry - priorFailures {
					if err := HandleAsync(t.Context(), q, 1, 1, fail, maxRetry, opts...)(); err != nil {
						t.Fatal(err)
					}
					time.Sleep(time.Minute)
				}
				if _, err := q.Get(t.Context(), key); status.Code(err) != codes.NotFound {
					t.Errorf("Get after exhausting real failures: got = %v, want NotFound", err)
				}
			})
		})
	}
}

func TestHandler_HTTPCancellation(t *testing.T) {
	for _, tt := range []struct {
		name     string
		shutdown bool
	}{
		{name: "caller deadline consumes attempt"},
		{name: "process shutdown refunds attempt", shutdown: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const key = "slow-audit"
			q := inmem.NewWorkQueue(1)
			if err := q.Queue(t.Context(), key, workqueue.Options{}); err != nil {
				t.Fatal(err)
			}
			shutdown, stop := context.WithCancel(t.Context())
			defer stop()
			started := make(chan struct{})
			settled := make(chan struct{})
			handler := Handler(q, 1, 1, func(ctx context.Context, _ string, _ workqueue.Options) error {
				close(started)
				<-ctx.Done()
				if ctx.Err() != context.Canceled {
					t.Errorf("server context: got = %v, want Canceled", ctx.Err())
				}
				return status.FromContextError(ctx.Err()).Err()
			}, 1, WithShutdownContext(shutdown), WithLaunchHooks(nil, func(bool) { close(settled) }))
			server := httptest.NewUnstartedServer(handler)
			server.Config.BaseContext = func(net.Listener) context.Context { return shutdown }
			server.Start()
			defer server.Close()
			caller, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			req, err := http.NewRequestWithContext(caller, http.MethodPost, server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				resp, err := server.Client().Do(req)
				if resp != nil {
					resp.Body.Close()
				}
				done <- err
			}()
			t.Cleanup(func() { cancel(context.Canceled); <-settled })
			<-started
			if tt.shutdown {
				stop()
			} else {
				// An upstream deadline cancels the transport stream; its cause does not
				// cross the HTTP boundary into the server's request context.
				cancel(context.DeadlineExceeded)
			}
			err = <-done
			if tt.shutdown && err != nil {
				t.Errorf("shutdown response error: got = %v, want nil", err)
			}
			if !tt.shutdown && !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("caller error: got = %v, want DeadlineExceeded", err)
			}
			<-settled
			state, err := q.Get(t.Context(), key)
			if tt.shutdown {
				if err != nil || state.GetStatus() != workqueue.KeyState_QUEUED || state.GetAttempts() != 0 {
					t.Errorf("shutdown state: got = (%v, %v), want queued with 0 attempts", state, err)
				}
			} else if status.Code(err) != codes.NotFound {
				t.Errorf("Get after caller deadline: got = %v, want NotFound", err)
			}
		})
	}
}

func TestHandleAsync_ShutdownPreservesTerminalErrors(t *testing.T) {
	for _, tt := range []struct {
		name         string
		err          error
		wantAction   ErrorAction
		wantDead     int
		wantComplete int
	}{
		{name: "non-retriable", err: workqueue.NonRetriableError(status.Error(codes.Canceled, "canceled"), "invalid request"), wantAction: ErrorDropped, wantComplete: 1},
		{name: "dead-letter", err: workqueue.DeadLetterError(status.Error(codes.Canceled, "canceled"), "invalid request"), wantAction: ErrorDeadLettered, wantDead: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			next := &mockKey{name: "terminal", attempts: 1}
			q := &mockQueue{next: []workqueue.QueuedKey{next}}
			cap := &captureEmitter{}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if err := HandleAsync(ctx, q, 1, 1, func(context.Context, string, workqueue.Options) error {
				cancel()
				return tt.err
			}, 5, WithShutdownContext(ctx), withCapture(cap))(); err != nil {
				t.Fatal(err)
			}
			if next.requeueOpts != 0 || next.dead != tt.wantDead || next.complete != tt.wantComplete {
				t.Errorf("disposition: got requeues=%d dead=%d complete=%d, want 0/%d/%d", next.requeueOpts, next.dead, next.complete, tt.wantDead, tt.wantComplete)
			}
			if got := cap.result(); got == nil || got.Action != tt.wantAction {
				t.Errorf("error event: got = %+v, want action %v", got, tt.wantAction)
			}
		})
	}
}
