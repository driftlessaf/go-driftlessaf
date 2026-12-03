/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package dispatcher

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"chainguard.dev/driftlessaf/workqueue"
	"chainguard.dev/driftlessaf/workqueue/inmem"
)

// A held or failed admission must not even enumerate: that also prevents orphan
// recovery from changing leases, retry budgets and dead letters while held.
func TestPassGateBeforeQueueAccess(t *testing.T) {
	for _, tc := range []struct {
		name             string
		httpPath, failed bool
	}{
		{"direct held", false, false}, {"direct error", false, true}, {"http held", true, false}, {"http error", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, launches := 0, 0
			gate := func(context.Context) (func(error) error, error) {
				calls++
				if tc.failed {
					return nil, errors.New("control unavailable")
				}
				return nil, nil
			}
			hook := WithLaunchHooks(func(n int) {
				launches++
				if n != 0 {
					t.Errorf("held pass launched %d slots", n)
				}
			}, nil)
			callback := func(context.Context, string, workqueue.Options) error { t.Fatal("held callback ran"); return nil }
			// Nil is intentional: any queue access panics, including Identity.
			if tc.httpPath {
				response := httptest.NewRecorder()
				Handler(nil, 1, 1, callback, 5, WithPassGate(gate), hook).ServeHTTP(response, httptest.NewRequest("POST", "/", nil))
				if (response.Code >= http.StatusInternalServerError) != tc.failed {
					t.Errorf("HTTP status=%d, failed=%v", response.Code, tc.failed)
				}
			} else if err := HandleAsync(t.Context(), nil, 1, 1, callback, 5, WithPassGate(gate), hook)(); (err != nil) != tc.failed {
				t.Errorf("error=%v, failed=%v", err, tc.failed)
			}
			if calls != 1 || launches != 1 {
				t.Errorf("gate calls=%d, launch hooks=%d, want one each", calls, launches)
			}
		})
	}
}

func TestPassGateDrainsAdmittedWork(t *testing.T) {
	q := inmem.NewWorkQueue(10)
	for _, key := range []string{"first", "second"} {
		if err := q.Queue(t.Context(), key, workqueue.Options{}); err != nil {
			t.Fatal(err)
		}
	}
	var enabled atomic.Bool
	enabled.Store(true)
	var completed atomic.Int32
	gate := func(context.Context) (func(error) error, error) {
		if !enabled.Load() {
			return nil, nil
		}
		return func(error) error { completed.Add(1); return nil }, nil
	}
	started := make(chan struct{})
	release := make(chan struct{})
	callback := func(context.Context, string, workqueue.Options) error { close(started); <-release; return nil }
	join := HandleAsync(t.Context(), q, 1, 1, callback, 5, WithPassGate(gate))
	<-started
	enabled.Store(false)
	if completed.Load() != 0 {
		t.Fatal("pass completed before its callback")
	}
	if err := HandleAsync(t.Context(), nil, 1, 1, callback, 5, WithPassGate(gate))(); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := join(); err != nil {
		t.Fatal(err)
	}
	if err := join(); err != nil {
		t.Fatal(err)
	} // Futures preserve one completion even if joined again.
	if completed.Load() != 1 {
		t.Fatalf("completion calls=%d, want 1", completed.Load())
	}
	_, queued, _, err := q.Enumerate(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(queued) != 1 {
		t.Fatalf("held queue has %d keys, want 1", len(queued))
	}
	state, err := q.Get(t.Context(), queued[0].Name())
	if err != nil {
		t.Fatal(err)
	}
	if state.GetStatus() != workqueue.KeyState_QUEUED || state.GetAttempts() != 0 {
		t.Errorf("held key changed: %+v", state)
	}
}

func TestHTTPFollowupRechecksPassGate(t *testing.T) {
	q := inmem.NewWorkQueue(10)
	for _, key := range []string{"first", "second"} {
		if err := q.Queue(t.Context(), key, workqueue.Options{}); err != nil {
			t.Fatal(err)
		}
	}
	var enabled atomic.Bool
	enabled.Store(true)
	held := make(chan struct{})
	calls := 0
	completed := 0
	gate := func(context.Context) (func(error) error, error) {
		calls++
		if calls == 2 {
			<-held
		}
		if !enabled.Load() {
			return nil, nil
		}
		return func(error) error { completed++; return nil }, nil
	}
	callback := func(context.Context, string, workqueue.Options) error { enabled.Store(false); close(held); return nil }
	h := Handler(q, 2, 1, callback, 5, WithPassGate(gate), WithDispatchPeriod(1))
	response := httptest.NewRecorder()
	h.ServeHTTP(response, httptest.NewRequest("POST", "/", nil))
	if response.Code != http.StatusOK || calls != 2 || completed != 1 {
		t.Fatalf("status=%d, gates=%d, completed=%d", response.Code, calls, completed)
	}
	_, queued, _, err := q.Enumerate(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(queued) != 1 {
		t.Errorf("queued=%d, want untouched second key", len(queued))
	}
}

func TestPassGateSeesSuppressedMutationErrors(t *testing.T) {
	for _, kind := range []string{"claim", "enqueue"} {
		t.Run(kind, func(t *testing.T) {
			key := &mockKey{name: "parent"}
			q := &mockQueue{next: []workqueue.QueuedKey{key}}
			if kind == "claim" {
				key.startErr = errors.New("uncertain claim copy")
			} else {
				q.failKey = "child"
			}
			var observed error
			gate := func(context.Context) (func(error) error, error) {
				return func(err error) error { observed = err; return err }, nil
			}
			callback := func(context.Context, string, workqueue.Options) error {
				return workqueue.QueueKeys(workqueue.QueueKey{Key: "child"})
			}
			if err := HandleAsync(t.Context(), q, 1, 1, callback, 5, WithPassGate(gate))(); err == nil || observed == nil {
				t.Fatal("pass completion lost a swallowed queue mutation error")
			}
		})
	}
}

func TestPassGateEnumerationFailureSettles(t *testing.T) {
	want := errors.New("enumeration unavailable")
	for _, tc := range []struct {
		name             string
		queue            workqueue.Interface
		ownerConcurrency int
	}{
		{name: "plain", queue: &mockQueue{err: want}},
		{name: "capacity aware", queue: &capacityAwareQueue{err: want}},
		{name: "owner aware", queue: &ownerCapacityQueue{identity: "owner", err: want}, ownerConcurrency: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			completed := 0
			gate := func(context.Context) (func(error) error, error) {
				return func(outcome error) error {
					completed++
					if outcome != nil {
						t.Errorf("read-only pass outcome: got = %v, want = nil", outcome)
					}
					return nil
				}, nil
			}
			callback := func(context.Context, string, workqueue.Options) error {
				t.Fatal("callback ran after enumeration failed")
				return nil
			}
			if err := HandleAsync(t.Context(), tc.queue, 1, 1, callback, 5,
				WithPassGate(gate), WithOwnerConcurrency(tc.ownerConcurrency))(); !errors.Is(err, want) {
				t.Errorf("future error: got = %v, want = %v", err, want)
			}
			if completed != 1 {
				t.Errorf("completion calls: got = %d, want = 1", completed)
			}
		})
	}
}
