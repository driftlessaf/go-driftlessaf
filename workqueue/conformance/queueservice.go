/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package conformance

import (
	"math"
	"slices"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/timestamppb"

	"chainguard.dev/driftlessaf/workqueue"
)

// QueueServiceFixture is one empty queue behind a QueueService.
type QueueServiceFixture struct {
	// Client calls the service.
	Client workqueue.QueueServiceClient
	// Queue is the name the service serves the queue under.
	Queue string
	// Backend is the queue's storage. The suite uses it to put keys in
	// progress and in the dead letters, which QueueService can't do.
	Backend workqueue.Interface
}

// TestQueueService checks that a QueueService serves the producer and reader
// half of the workqueue API as documented on its messages. ctor returns a
// fixture for an empty queue, and is called once per scenario.
func TestQueueService(t *testing.T, ctor func(*testing.T) QueueServiceFixture) {
	t.Run("merge keeps the higher priority and the earlier not-before", func(t *testing.T) {
		f := ctor(t)
		later := time.Now().Add(time.Hour)
		f.enqueue(t, []workqueue.EnqueueResponse_Result{workqueue.EnqueueResponse_QUEUED},
			&workqueue.EnqueueItem{Key: "k", Priority: 5, When: &workqueue.EnqueueItem_NotBefore{NotBefore: timestamppb.New(later)}})
		f.enqueue(t, []workqueue.EnqueueResponse_Result{workqueue.EnqueueResponse_MERGED},
			&workqueue.EnqueueItem{Key: "k", Priority: 1})

		q := f.getKey(t, "k")
		if q.GetPriority() != 5 {
			t.Errorf("priority: got = %d, want = 5", q.GetPriority())
		}
		if nb := q.GetNotBeforeTime(); nb > time.Now().Unix() {
			t.Errorf("not_before_time: got = %d, want = now or earlier", nb)
		}
	})

	t.Run("a floor isn't pulled earlier", func(t *testing.T) {
		f := ctor(t)
		later := time.Now().Add(time.Hour).Truncate(time.Second)
		f.enqueue(t, []workqueue.EnqueueResponse_Result{workqueue.EnqueueResponse_QUEUED},
			&workqueue.EnqueueItem{Key: "k", When: &workqueue.EnqueueItem_NotBefore{NotBefore: timestamppb.New(later)}, NotBeforeFloor: true})
		f.enqueue(t, []workqueue.EnqueueResponse_Result{workqueue.EnqueueResponse_MERGED},
			&workqueue.EnqueueItem{Key: "k"})

		if got := f.getKey(t, "k").GetNotBeforeTime(); got != later.Unix() {
			t.Errorf("not_before_time: got = %d, want = %d", got, later.Unix())
		}
	})

	t.Run("a floor replaces a queued not-before without one", func(t *testing.T) {
		f := ctor(t)
		f.enqueue(t, []workqueue.EnqueueResponse_Result{workqueue.EnqueueResponse_QUEUED},
			&workqueue.EnqueueItem{Key: "k"})
		later := time.Now().Add(30 * time.Minute).Truncate(time.Second)
		f.enqueue(t, []workqueue.EnqueueResponse_Result{workqueue.EnqueueResponse_MERGED},
			&workqueue.EnqueueItem{Key: "k", When: &workqueue.EnqueueItem_NotBefore{NotBefore: timestamppb.New(later)}, NotBeforeFloor: true})

		if got := f.getKey(t, "k").GetNotBeforeTime(); got != later.Unix() {
			t.Errorf("not_before_time: got = %d, want = %d", got, later.Unix())
		}
	})

	t.Run("a floor given as a delay isn't pulled earlier", func(t *testing.T) {
		f := ctor(t)
		before := time.Now()
		f.enqueue(t, []workqueue.EnqueueResponse_Result{workqueue.EnqueueResponse_QUEUED},
			&workqueue.EnqueueItem{Key: "k", When: &workqueue.EnqueueItem_DelaySeconds{DelaySeconds: 2400}, NotBeforeFloor: true})
		f.enqueue(t, []workqueue.EnqueueResponse_Result{workqueue.EnqueueResponse_MERGED},
			&workqueue.EnqueueItem{Key: "k"})
		if got, want := f.getKey(t, "k").GetNotBeforeTime(), before.Add(2400*time.Second).Unix(); got < want {
			t.Errorf("not_before_time: got = %d, want at least %d", got, want)
		}
	})

	t.Run("of two floors the later one wins", func(t *testing.T) {
		f := ctor(t)
		earlier := time.Now().Add(20 * time.Minute).Truncate(time.Second)
		later := time.Now().Add(40 * time.Minute).Truncate(time.Second)
		for _, tc := range []struct {
			key           string
			first, second time.Time
		}{
			{key: "rising", first: earlier, second: later},
			{key: "falling", first: later, second: earlier},
		} {
			f.enqueue(t, []workqueue.EnqueueResponse_Result{workqueue.EnqueueResponse_QUEUED},
				&workqueue.EnqueueItem{Key: tc.key, When: &workqueue.EnqueueItem_NotBefore{NotBefore: timestamppb.New(tc.first)}, NotBeforeFloor: true})
			f.enqueue(t, []workqueue.EnqueueResponse_Result{workqueue.EnqueueResponse_MERGED},
				&workqueue.EnqueueItem{Key: tc.key, When: &workqueue.EnqueueItem_NotBefore{NotBefore: timestamppb.New(tc.second)}, NotBeforeFloor: true})
			if got := f.getKey(t, tc.key).GetNotBeforeTime(); got != later.Unix() {
				t.Errorf("%s not_before_time: got = %d, want = %d", tc.key, got, later.Unix())
			}
		}
	})

	t.Run("a far floor is clamped", func(t *testing.T) {
		f := ctor(t)
		far := time.Now().Add(48 * time.Hour)
		f.enqueue(t, []workqueue.EnqueueResponse_Result{workqueue.EnqueueResponse_QUEUED},
			&workqueue.EnqueueItem{Key: "k", When: &workqueue.EnqueueItem_NotBefore{NotBefore: timestamppb.New(far)}, NotBeforeFloor: true})
		limit := time.Now().Add(workqueue.MaximumRequeueFloor).Unix()
		if got := f.getKey(t, "k").GetNotBeforeTime(); got > limit {
			t.Errorf("not_before_time: got = %d, want at most %d", got, limit)
		}
	})

	t.Run("a delay defers the key", func(t *testing.T) {
		f := ctor(t)
		before := time.Now()
		f.enqueue(t, []workqueue.EnqueueResponse_Result{workqueue.EnqueueResponse_QUEUED},
			&workqueue.EnqueueItem{Key: "k", When: &workqueue.EnqueueItem_DelaySeconds{DelaySeconds: 3600}})
		if got, want := f.getKey(t, "k").GetNotBeforeTime(), before.Add(time.Hour).Unix(); got < want {
			t.Errorf("not_before_time: got = %d, want at least %d", got, want)
		}
	})

	t.Run("a batch answers each item in order", func(t *testing.T) {
		f := ctor(t)
		f.enqueue(t, nil,
			&workqueue.EnqueueItem{Key: "a"},
			&workqueue.EnqueueItem{Key: "c"})
		f.enqueue(t, []workqueue.EnqueueResponse_Result{
			workqueue.EnqueueResponse_MERGED,
			workqueue.EnqueueResponse_QUEUED,
			workqueue.EnqueueResponse_MERGED,
			workqueue.EnqueueResponse_QUEUED,
		},
			&workqueue.EnqueueItem{Key: "a"},
			&workqueue.EnqueueItem{Key: "b"},
			&workqueue.EnqueueItem{Key: "c", Priority: 3},
			&workqueue.EnqueueItem{Key: "d"},
		)
	})

	t.Run("a key in several states is listed once, as GetKeyState reports it", func(t *testing.T) {
		f := ctor(t)
		f.enqueue(t, nil,
			&workqueue.EnqueueItem{Key: "k", Priority: 7},
			&workqueue.EnqueueItem{Key: "only-queued", Priority: 3})
		f.checkListed(t, "only-queued", workqueue.KeyState_QUEUED, 3)
		owned := f.start(t, "k")
		f.enqueue(t, []workqueue.EnqueueResponse_Result{workqueue.EnqueueResponse_QUEUED},
			&workqueue.EnqueueItem{Key: "k", Priority: 2})

		f.checkListed(t, "k", workqueue.KeyState_IN_PROGRESS, 7)
		f.checkListed(t, "k", workqueue.KeyState_QUEUED, 2, workqueue.KeyState_QUEUED)

		if err := owned.Deadletter(t.Context()); err != nil {
			t.Fatalf("Deadletter: %v", err)
		}
		f.checkListed(t, "k", workqueue.KeyState_QUEUED, 2)
		f.checkListed(t, "k", workqueue.KeyState_DEAD_LETTER, 7, workqueue.KeyState_DEAD_LETTER)
	})

	t.Run("list filters and pages in key order", func(t *testing.T) {
		f := ctor(t)
		later := timestamppb.New(time.Now().Add(time.Hour))
		f.enqueue(t, nil,
			&workqueue.EnqueueItem{Key: "a/1"},
			&workqueue.EnqueueItem{Key: "a/2"},
			&workqueue.EnqueueItem{Key: "a/3", When: &workqueue.EnqueueItem_NotBefore{NotBefore: later}},
			&workqueue.EnqueueItem{Key: "a/4"},
			&workqueue.EnqueueItem{Key: "b/1"},
		)
		if err := f.start(t, "a/4").Deadletter(t.Context()); err != nil {
			t.Fatalf("Deadletter: %v", err)
		}
		f.start(t, "a/2")

		for _, tc := range []struct {
			name string
			req  *workqueue.ListKeysRequest
			want []string
		}{{
			name: "all",
			req:  &workqueue.ListKeysRequest{},
			want: []string{"a/1", "a/2", "a/3", "a/4", "b/1"},
		}, {
			name: "by prefix",
			req:  &workqueue.ListKeysRequest{KeyPrefix: "a/"},
			want: []string{"a/1", "a/2", "a/3", "a/4"},
		}, {
			name: "by state",
			req:  &workqueue.ListKeysRequest{States: []workqueue.KeyState_Status{workqueue.KeyState_IN_PROGRESS, workqueue.KeyState_DEAD_LETTER}},
			want: []string{"a/2", "a/4"},
		}, {
			name: "queued",
			req:  &workqueue.ListKeysRequest{States: []workqueue.KeyState_Status{workqueue.KeyState_QUEUED}},
			want: []string{"a/1", "a/3", "b/1"},
		}} {
			t.Run(tc.name, func(t *testing.T) {
				for _, pageSize := range []int32{0, 1, 2} {
					req := proto.CloneOf(tc.req)
					req.PageSize = pageSize
					if diff := cmp.Diff(tc.want, f.listAll(t, req)); diff != "" {
						t.Errorf("page size %d (-want, +got):\n%s", pageSize, diff)
					}
				}
			})
		}
	})

	t.Run("invalid requests are refused", func(t *testing.T) {
		f := ctor(t)
		many := make([]*workqueue.EnqueueItem, 101)
		for i := range many {
			many[i] = &workqueue.EnqueueItem{Key: "k"}
		}
		for _, tc := range []struct {
			name string
			call func() error
			want codes.Code
		}{{
			name: "another queue",
			call: func() error {
				_, err := f.Client.Enqueue(t.Context(), &workqueue.EnqueueRequest{Queue: f.Queue + "-other", Items: []*workqueue.EnqueueItem{{Key: "k"}}})
				return err
			},
			want: codes.NotFound,
		}, {
			name: "listing another queue",
			call: func() error {
				_, err := f.Client.ListKeys(t.Context(), &workqueue.ListKeysRequest{Queue: f.Queue + "-other"})
				return err
			},
			want: codes.NotFound,
		}, {
			name: "an empty key",
			call: func() error {
				_, err := f.Client.Enqueue(t.Context(), &workqueue.EnqueueRequest{Queue: f.Queue, Items: []*workqueue.EnqueueItem{{}}})
				return err
			},
			want: codes.InvalidArgument,
		}, {
			name: "a negative delay",
			call: func() error {
				_, err := f.Client.Enqueue(t.Context(), &workqueue.EnqueueRequest{Queue: f.Queue, Items: []*workqueue.EnqueueItem{{Key: "k", When: &workqueue.EnqueueItem_DelaySeconds{DelaySeconds: -1}}}})
				return err
			},
			want: codes.InvalidArgument,
		}, {
			name: "too many items",
			call: func() error {
				_, err := f.Client.Enqueue(t.Context(), &workqueue.EnqueueRequest{Queue: f.Queue, Items: many})
				return err
			},
			want: codes.InvalidArgument,
		}, {
			name: "too large a page",
			call: func() error {
				_, err := f.Client.ListKeys(t.Context(), &workqueue.ListKeysRequest{Queue: f.Queue, PageSize: 1001})
				return err
			},
			want: codes.InvalidArgument,
		}, {
			name: "a negative page size",
			call: func() error {
				_, err := f.Client.ListKeys(t.Context(), &workqueue.ListKeysRequest{Queue: f.Queue, PageSize: -1})
				return err
			},
			want: codes.InvalidArgument,
		}, {
			name: "the unknown state",
			call: func() error {
				_, err := f.Client.ListKeys(t.Context(), &workqueue.ListKeysRequest{Queue: f.Queue, States: []workqueue.KeyState_Status{workqueue.KeyState_UNKNOWN}})
				return err
			},
			want: codes.InvalidArgument,
		}, {
			name: "an unknown state",
			call: func() error {
				_, err := f.Client.ListKeys(t.Context(), &workqueue.ListKeysRequest{Queue: f.Queue, States: []workqueue.KeyState_Status{99}})
				return err
			},
			want: codes.InvalidArgument,
		}, {
			name: "a delay too long",
			call: func() error {
				_, err := f.Client.Enqueue(t.Context(), &workqueue.EnqueueRequest{Queue: f.Queue, Items: []*workqueue.EnqueueItem{{Key: "k", When: &workqueue.EnqueueItem_DelaySeconds{DelaySeconds: math.MaxInt64}}}})
				return err
			},
			want: codes.InvalidArgument,
		}, {
			name: "a not_before out of range",
			call: func() error {
				_, err := f.Client.Enqueue(t.Context(), &workqueue.EnqueueRequest{Queue: f.Queue, Items: []*workqueue.EnqueueItem{{Key: "k", When: &workqueue.EnqueueItem_NotBefore{NotBefore: &timestamppb.Timestamp{Seconds: math.MaxInt64}}}}})
				return err
			},
			want: codes.InvalidArgument,
		}} {
			t.Run(tc.name, func(t *testing.T) {
				if got := status.Code(tc.call()); got != tc.want {
					t.Errorf("code: got = %v, want = %v", got, tc.want)
				}
			})
		}
	})
}

// enqueue enqueues items in one call. A nil want only checks that every item
// was accepted.
func (f QueueServiceFixture) enqueue(t *testing.T, want []workqueue.EnqueueResponse_Result, items ...*workqueue.EnqueueItem) {
	t.Helper()
	resp, err := f.Client.Enqueue(t.Context(), &workqueue.EnqueueRequest{Queue: f.Queue, Items: items})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if want == nil {
		if len(resp.GetResults()) != len(items) || slices.Contains(resp.GetResults(), workqueue.EnqueueResponse_RESULT_UNSPECIFIED) {
			t.Fatalf("Enqueue results: got = %v, want one result per item", resp.GetResults())
		}
		return
	}
	if diff := cmp.Diff(want, resp.GetResults()); diff != "" {
		t.Fatalf("Enqueue results (-want, +got):\n%s", diff)
	}
}

// getKey returns key's state as ListKeys reports it, or nil when it isn't
// listed.
func (f QueueServiceFixture) getKey(t *testing.T, key string, states ...workqueue.KeyState_Status) *workqueue.KeyState {
	t.Helper()
	resp, err := f.Client.ListKeys(t.Context(), &workqueue.ListKeysRequest{Queue: f.Queue, KeyPrefix: key, States: states})
	if err != nil {
		t.Fatalf("ListKeys: %v", err)
	}
	for _, k := range resp.GetKeys() {
		if k.GetKey() == key {
			return k
		}
	}
	return nil
}

// checkListed checks that ListKeys over states reports key with status and
// priority. Over every state, it also checks that the listing matches
// GetKeyState, which the backend's Get serves.
func (f QueueServiceFixture) checkListed(t *testing.T, key string, status workqueue.KeyState_Status, priority int64, states ...workqueue.KeyState_Status) {
	t.Helper()
	got := f.getKey(t, key, states...)
	if got.GetStatus() != status || got.GetPriority() != priority {
		t.Errorf("ListKeys(%v) for %q: got = %v, want status %v, priority %d", states, key, got, status, priority)
	}
	if len(states) > 0 {
		return
	}
	want, err := f.Backend.Get(t.Context(), key)
	if err != nil {
		t.Fatalf("Get(%q): %v", key, err)
	}
	if diff := cmp.Diff(want, got, protocmp.Transform()); diff != "" {
		t.Errorf("ListKeys and GetKeyState for %q (-GetKeyState, +ListKeys):\n%s", key, diff)
	}
}

// listAll pages through req and returns the keys it lists.
func (f QueueServiceFixture) listAll(t *testing.T, req *workqueue.ListKeysRequest) []string {
	t.Helper()
	req.Queue = f.Queue
	var keys []string
	for range 100 {
		resp, err := f.Client.ListKeys(t.Context(), req)
		if err != nil {
			t.Fatalf("ListKeys: %v", err)
		}
		if req.GetPageSize() > 0 && len(resp.GetKeys()) > int(req.GetPageSize()) {
			t.Fatalf("ListKeys: got %d keys, want at most %d", len(resp.GetKeys()), req.GetPageSize())
		}
		for _, k := range resp.GetKeys() {
			keys = append(keys, k.GetKey())
		}
		if resp.GetNextPageToken() == "" {
			return keys
		}
		req.PageToken = resp.GetNextPageToken()
	}
	t.Fatal("ListKeys: no last page after 100 pages")
	return nil
}

// start claims key through the backend.
func (f QueueServiceFixture) start(t *testing.T, key string) workqueue.OwnedInProgressKey {
	t.Helper()
	_, queued, _, err := f.Backend.Enumerate(t.Context())
	if err != nil {
		t.Fatalf("Enumerate: %v", err)
	}
	for _, q := range queued {
		if q.Name() != key {
			continue
		}
		owned, err := q.Start(t.Context())
		if err != nil {
			t.Fatalf("Start(%q): %v", key, err)
		}
		return owned
	}
	t.Fatalf("Enumerate: %q isn't queued", key)
	return nil
}
