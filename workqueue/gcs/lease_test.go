/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package gcs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"cloud.google.com/go/storage"
	"github.com/google/go-cmp/cmp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"

	"chainguard.dev/driftlessaf/workqueue"
)

// gcsCall records a single request the fake GCS endpoint received.
type gcsCall struct {
	method string
	path   string // unescaped URL path
	query  url.Values
	body   string
}

// fakeGCS is an httptest-backed stand-in for the GCS JSON API that records
// every call and delegates responses to a test-provided handler.
type fakeGCS struct {
	mu      sync.Mutex
	calls   []gcsCall
	handler func(call gcsCall) (status int, body string)
}

func (f *fakeGCS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reqBody, _ := io.ReadAll(r.Body)
	call := gcsCall{method: r.Method, path: r.URL.Path, query: r.URL.Query(), body: string(reqBody)}
	f.mu.Lock()
	f.calls = append(f.calls, call)
	handler := f.handler
	f.mu.Unlock()

	status, body := handler(call)
	if body == "" {
		w.WriteHeader(status)
		return
	}
	// Honor the listing's fields mask the way GCS does. Without this the fake
	// answers every mask with the same full object, so a test that narrows the
	// selection is answered as though it had not.
	if status == http.StatusOK {
		if mask := call.query.Get("fields"); mask != "" {
			body = projectListing(body, mask)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	fmt.Fprint(w, body)
}

// projectListing drops object members the fields mask did not request, applying
// the same projection GCS would. A body that is not an object listing is
// returned unchanged.
func projectListing(body, mask string) string {
	var listing struct {
		Kind     string            `json:"kind,omitempty"`
		NextPage string            `json:"nextPageToken,omitempty"`
		Prefixes []string          `json:"prefixes,omitempty"`
		Items    []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal([]byte(body), &listing); err != nil || listing.Items == nil {
		return body
	}

	start := strings.Index(mask, "items(")
	if start < 0 {
		return body
	}
	end := strings.LastIndex(mask, ")")
	if end < start {
		return body
	}
	keep := make(map[string]struct{})
	for f := range strings.SplitSeq(mask[start+len("items("):end], ",") {
		keep[strings.TrimSpace(f)] = struct{}{}
	}

	for i, raw := range listing.Items {
		var item map[string]json.RawMessage
		if err := json.Unmarshal(raw, &item); err != nil {
			continue
		}
		for member := range item {
			// "kind" is structural, not an attribute, and GCS always returns it.
			if member == "kind" {
				continue
			}
			if _, ok := keep[member]; !ok {
				delete(item, member)
			}
		}
		projected, err := json.Marshal(item)
		if err != nil {
			continue
		}
		listing.Items[i] = projected
	}

	out, err := json.Marshal(listing)
	if err != nil {
		return body
	}
	return string(out)
}

func (f *fakeGCS) recorded() []gcsCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]gcsCall, len(f.calls))
	copy(out, f.calls)
	return out
}

// findCall returns the first recorded call matching method whose path contains
// pathSubstr.
func findCall(calls []gcsCall, method, pathSubstr string) (gcsCall, bool) {
	for _, c := range calls {
		if c.method == method && strings.Contains(c.path, pathSubstr) {
			return c, true
		}
	}
	return gcsCall{}, false
}

func objectJSON(name string, gen, metagen int64) string {
	return fmt.Sprintf(`{"kind":"storage#object","bucket":"test-bucket","name":%q,"generation":"%d","metageneration":"%d"}`, name, gen, metagen)
}

func rewriteJSON(name string, gen int64) string {
	// A rewrite produces a fresh generation, whose metageneration starts at 1.
	return fmt.Sprintf(`{"kind":"storage#rewriteResponse","totalBytesRewritten":"0","objectSize":"0","done":true,"resource":%s}`, objectJSON(name, gen, 1))
}

func errorJSON(code int) string {
	return fmt.Sprintf(`{"error":{"code":%d,"message":"scripted error"}}`, code)
}

// newTestClient points a storage client at the fake and disables the client's
// internal retries so scripted response sequences are deterministic. The
// network is in memory, so that it also works in a synctest bubble. Tests of
// lease timing run in one: on a real clock, a machine that stalls for longer
// than the lease's margins fails them.
func newTestClient(t *testing.T, f *fakeGCS) ClientInterface {
	t.Helper()
	srv := httptest.NewTestServer(t, f)
	hc := srv.Client() // Sets srv.URL.

	client, err := storage.NewClient(t.Context(),
		option.WithEndpoint(srv.URL+"/storage/v1/"),
		option.WithHTTPClient(hc))
	if err != nil {
		t.Fatalf("NewClient() = %v", err)
	}
	t.Cleanup(func() { client.Close() })
	client.SetRetry(storage.WithPolicy(storage.RetryNever))
	return client.Bucket("test-bucket")
}

// newTestKey builds an inProgressKey as Start would have, owned by a
// cancelable context so cleanup paths that invoke ownerCancel are safe to
// call.
func newTestKey(t *testing.T, client ClientInterface, key string, gen, metagen int64) *inProgressKey {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	return &inProgressKey{
		client:      client,
		ownerCtx:    ctx,
		ownerCancel: cancel,
		attrs: &keyAttrs{
			Name:           inProgressPrefix + key,
			Generation:     gen,
			Metageneration: metagen,
			Metadata: map[string]string{
				attemptsMetadataKey: "1",
				priorityMetadataKey: noPriority,
			},
		},
	}
}

// newObservedKey builds an inProgressKey as Enumerate would have: no owner
// context and no heartbeat.
func newObservedKey(client ClientInterface, key string, gen, metagen int64) *inProgressKey {
	return &inProgressKey{
		client: client,
		attrs: &keyAttrs{
			Name:           inProgressPrefix + key,
			Generation:     gen,
			Metageneration: metagen,
			Metadata: map[string]string{
				attemptsMetadataKey: "1",
				priorityMetadataKey: noPriority,
			},
		},
	}
}

// waitFor polls cond until it holds or the timeout elapses.
func waitFor(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", msg)
}

// cancelledAt waits for the work under oip to be cancelled and returns when it
// was, as the cancellation itself records it, not when a poll first saw it.
func cancelledAt(t *testing.T, oip *inProgressKey) time.Time {
	t.Helper()
	at := make(chan time.Time, 1)
	context.AfterFunc(oip.Context(), func() { at <- time.Now() })
	select {
	case got := <-at:
		return got
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for the work to be cancelled")
		return time.Time{}
	}
}

// setLeaseIntervals shortens the heartbeat timers for a test and restores them
// afterward. Tests using this must not run in parallel.
func setLeaseIntervals(t *testing.T, refresh time.Duration) {
	t.Helper()
	origRefresh, origRetry := RefreshInterval, heartbeatRetryInterval
	RefreshInterval, heartbeatRetryInterval = refresh, 20*time.Millisecond
	t.Cleanup(func() {
		RefreshInterval, heartbeatRetryInterval = origRefresh, origRetry
	})
}

// startHeartbeatForTest starts the heartbeat and guarantees the goroutine has
// fully exited before the test's interval globals are restored.
func startHeartbeatForTest(t *testing.T, oip *inProgressKey) {
	t.Helper()
	oip.startHeartbeat(t.Context())
	t.Cleanup(func() {
		oip.ownerCancel()
		<-oip.heartbeatStopped
	})
}

func TestIsNotFoundAndLostOwnership(t *testing.T) {
	tests := []struct {
		name          string
		err           error
		wantNotFound  bool
		wantOwnership bool
	}{{
		name: "nil error",
	}, {
		name:          "precondition failed",
		err:           &googleapi.Error{Code: http.StatusPreconditionFailed},
		wantOwnership: true,
	}, {
		name:          "wrapped precondition failed",
		err:           fmt.Errorf("Run() = %w", &googleapi.Error{Code: http.StatusPreconditionFailed}),
		wantOwnership: true,
	}, {
		name:          "not found",
		err:           &googleapi.Error{Code: http.StatusNotFound},
		wantNotFound:  true,
		wantOwnership: true,
	}, {
		name:          "object does not exist",
		err:           storage.ErrObjectNotExist,
		wantNotFound:  true,
		wantOwnership: true,
	}, {
		name:          "wrapped object does not exist",
		err:           fmt.Errorf("deleting: %w", storage.ErrObjectNotExist),
		wantNotFound:  true,
		wantOwnership: true,
	}, {
		name: "rate limited",
		err:  &googleapi.Error{Code: http.StatusTooManyRequests},
	}, {
		name: "server error",
		err:  &googleapi.Error{Code: http.StatusServiceUnavailable},
	}, {
		name: "generic error",
		err:  errors.New("boom"),
	}, {
		name: "context deadline",
		err:  context.DeadlineExceeded,
	}}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := isNotFound(test.err); got != test.wantNotFound {
				t.Errorf("isNotFound: got = %v, want = %v", got, test.wantNotFound)
			}
			if got := lostOwnership(test.err); got != test.wantOwnership {
				t.Errorf("lostOwnership: got = %v, want = %v", got, test.wantOwnership)
			}
		})
	}
}

func TestHeartbeatExtendsLeaseWithGenerationPins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		setLeaseIntervals(t, 30*time.Millisecond)

		key := fmt.Sprintf("test-%d", rand.Int64())
		gen, metagen := rand.Int64N(1<<40)+1, rand.Int64N(100)+1

		var mu sync.Mutex
		serverMetagen := metagen
		f := &fakeGCS{}
		f.handler = func(call gcsCall) (int, string) {
			// Bump the metageneration server-side, as a real metadata update would.
			mu.Lock()
			serverMetagen++
			mg := serverMetagen
			mu.Unlock()
			return http.StatusOK, objectJSON(inProgressPrefix+key, gen, mg)
		}
		oip := newTestKey(t, newTestClient(t, f), key, gen, metagen)

		startHeartbeatForTest(t, oip)

		waitFor(t, func() bool {
			return len(f.recorded()) >= 2
		}, "two heartbeat updates")

		if err := oip.Context().Err(); err != nil {
			t.Errorf("owner context: got = %v, want = nil", err)
		}
		for i, call := range f.recorded()[:2] {
			if got := call.query.Get("ifGenerationMatch"); got != strconv.FormatInt(gen, 10) {
				t.Errorf("call %d ifGenerationMatch: got = %q, want = %q", i, got, strconv.FormatInt(gen, 10))
			}
			// The metageneration is deliberately unpinned: our own refresh can
			// land server-side while failing client-side, so pinning it would
			// 412 against our own write.
			if got := call.query.Get("ifMetagenerationMatch"); got != "" {
				t.Errorf("call %d ifMetagenerationMatch: got = %q, want = unset", i, got)
			}
		}
	})
}

func TestHeartbeatCancelsOnLostOwnership(t *testing.T) {
	tests := []struct {
		name   string
		status int
	}{{
		name:   "precondition failed",
		status: http.StatusPreconditionFailed,
	}, {
		name:   "not found",
		status: http.StatusNotFound,
	}}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				setLeaseIntervals(t, 30*time.Millisecond)

				key := fmt.Sprintf("test-%d", rand.Int64())
				f := &fakeGCS{}
				f.handler = func(gcsCall) (int, string) {
					return test.status, errorJSON(test.status)
				}
				oip := newTestKey(t, newTestClient(t, f), key, rand.Int64N(1<<40)+1, 1)

				startHeartbeatForTest(t, oip)

				waitFor(t, func() bool {
					return oip.Context().Err() != nil
				}, "owner context cancellation")

				if got := len(f.recorded()); got != 1 {
					t.Errorf("update attempts: got = %d, want = 1 (no retry on definitive loss)", got)
				}
			})
		})
	}
}

func TestHeartbeatRetriesTransientErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		setLeaseIntervals(t, 100*time.Millisecond)

		key := fmt.Sprintf("test-%d", rand.Int64())
		gen := rand.Int64N(1<<40) + 1

		var mu sync.Mutex
		failures := 2
		f := &fakeGCS{}
		f.handler = func(call gcsCall) (int, string) {
			mu.Lock()
			defer mu.Unlock()
			if failures > 0 {
				failures--
				return http.StatusServiceUnavailable, errorJSON(http.StatusServiceUnavailable)
			}
			mg, _ := strconv.ParseInt(call.query.Get("ifMetagenerationMatch"), 10, 64)
			return http.StatusOK, objectJSON(inProgressPrefix+key, gen, mg+1)
		}
		oip := newTestKey(t, newTestClient(t, f), key, gen, 1)

		startHeartbeatForTest(t, oip)

		// Two transient failures then a success: the lease survives.
		waitFor(t, func() bool {
			return len(f.recorded()) >= 3
		}, "retried heartbeat updates")

		if err := oip.Context().Err(); err != nil {
			t.Errorf("owner context: got = %v, want = nil (transient errors must not cancel)", err)
		}
	})
}

func TestHeartbeatGivesUpAtLeaseExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		setLeaseIntervals(t, 50*time.Millisecond)

		key := fmt.Sprintf("test-%d", rand.Int64())
		f := &fakeGCS{}
		f.handler = func(gcsCall) (int, string) {
			return http.StatusServiceUnavailable, errorJSON(http.StatusServiceUnavailable)
		}
		oip := newTestKey(t, newTestClient(t, f), key, rand.Int64N(1<<40)+1, 1)

		startHeartbeatForTest(t, oip)

		waitFor(t, func() bool {
			return oip.Context().Err() != nil
		}, "owner context cancellation at lease expiry")

		if got := len(f.recorded()); got < 2 {
			t.Errorf("update attempts: got = %d, want >= 2 (transient errors retry before giving up)", got)
		}
	})
}

// TestHeartbeatPacesRetriesToTheRefreshInterval keeps heartbeatRetryInterval
// at its 30s default under a short RefreshInterval and fails every renewal.
// Retries are paced at a third of the refresh interval, so the heartbeat
// tries several times before it gives up. Paced at the whole interval, it
// would try twice.
func TestHeartbeatPacesRetriesToTheRefreshInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		origRefresh, origRetry := RefreshInterval, heartbeatRetryInterval
		RefreshInterval, heartbeatRetryInterval = 300*time.Millisecond, 30*time.Second
		t.Cleanup(func() {
			RefreshInterval, heartbeatRetryInterval = origRefresh, origRetry
		})

		key := fmt.Sprintf("test-%d", rand.Int64())
		f := &fakeGCS{}
		f.handler = func(gcsCall) (int, string) {
			return http.StatusServiceUnavailable, errorJSON(http.StatusServiceUnavailable)
		}
		oip := newTestKey(t, newTestClient(t, f), key, rand.Int64N(1<<40)+1, 1)

		startHeartbeatForTest(t, oip)

		waitFor(t, func() bool {
			return oip.Context().Err() != nil
		}, "owner context cancellation")

		if got := len(f.recorded()); got < 3 {
			t.Errorf("renewal attempts before giving up: got = %d, want >= 3", got)
		}
	})
}

// TestHeartbeatClampsAnAttemptAtTheStopPoint hangs every renewal. With a 2s
// refresh interval, retries are paced at 667ms and each attempt may run 2s:
// attempts start at 2.0s and 4.7s, against a stop point at 5.0s and a lapse
// at 6.0s. Clamped at the stop point, the work stops about 5.0s in, a second
// before the lapse. Unclamped, the second attempt would run to 6.7s, past it.
func TestHeartbeatClampsAnAttemptAtTheStopPoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		origRefresh, origRetry := RefreshInterval, heartbeatRetryInterval
		RefreshInterval, heartbeatRetryInterval = 2*time.Second, 30*time.Second
		t.Cleanup(func() {
			RefreshInterval, heartbeatRetryInterval = origRefresh, origRetry
		})

		f := &fakeGCS{}
		f.handler = func(gcsCall) (int, string) {
			time.Sleep(3 * time.Second)
			return http.StatusServiceUnavailable, errorJSON(http.StatusServiceUnavailable)
		}
		oip := newTestKey(t, newTestClient(t, f), fmt.Sprintf("test-%d", rand.Int64()), rand.Int64N(1<<40)+1, 1)

		// Without a stamped expiration the lease runs 3 refreshes from the start.
		lapses := time.Now().Add(3 * RefreshInterval)
		startHeartbeatForTest(t, oip)

		if at := cancelledAt(t, oip); !at.Before(lapses) {
			t.Errorf("work cancelled %v after the lease lapsed, want before it", at.Sub(lapses))
		}
	})
}

// TestHeartbeatGivesUpByTheStopPoint fails every renewal fast and checks the
// work is cancelled by the stop point, half a refresh interval before the
// lease lapses, not merely before the lapse. With a 2.4s interval the retries
// land at about 2.4, 3.2, 4.0, 4.8 and 5.6s. The stop point is 6.0s and the
// lapse 7.2s, so giving up at the lapse instead cancels at about 6.4s.
func TestHeartbeatGivesUpByTheStopPoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		origRefresh, origRetry := RefreshInterval, heartbeatRetryInterval
		RefreshInterval, heartbeatRetryInterval = 2400*time.Millisecond, 800*time.Millisecond
		t.Cleanup(func() {
			RefreshInterval, heartbeatRetryInterval = origRefresh, origRetry
		})

		f := &fakeGCS{}
		f.handler = func(gcsCall) (int, string) {
			return http.StatusServiceUnavailable, errorJSON(http.StatusServiceUnavailable)
		}
		oip := newTestKey(t, newTestClient(t, f), fmt.Sprintf("test-%d", rand.Int64()), rand.Int64N(1<<40)+1, 1)

		// Without a stamped expiration the lease runs 3 refreshes from the start.
		stopBy := time.Now().Add(3*RefreshInterval - RefreshInterval/2)
		startHeartbeatForTest(t, oip)

		if at := cancelledAt(t, oip); !at.Before(stopBy) {
			t.Errorf("work cancelled %v after the stop point, want before it", at.Sub(stopBy))
		}
	})
}

// slowCopyGCS answers a claim's copy after copyDelay, echoing the metadata
// Start stamped the way GCS returns it, deletes at once, and hangs every
// renewal past its attempt's deadline.
func slowCopyGCS(copyDelay time.Duration) *fakeGCS {
	f := &fakeGCS{}
	f.handler = func(call gcsCall) (int, string) {
		switch call.method {
		case http.MethodPost:
			time.Sleep(copyDelay)
			var req struct {
				Metadata map[string]string `json:"metadata"`
			}
			_ = json.Unmarshal([]byte(call.body), &req)
			obj, _ := json.Marshal(map[string]any{
				"kind":           "storage#object",
				"bucket":         "test-bucket",
				"name":           inProgressPrefix + "test-key",
				"generation":     "2",
				"metageneration": "1",
				"metadata":       req.Metadata,
			})
			return http.StatusOK, `{"kind":"storage#rewriteResponse","done":true,"resource":` + string(obj) + `}`
		case http.MethodDelete:
			return http.StatusNoContent, ""
		default:
			time.Sleep(3 * time.Second)
			return http.StatusServiceUnavailable, errorJSON(http.StatusServiceUnavailable)
		}
	}
	return f
}

// claimAfterASecond moves a bubble's clock, which starts on a whole second, just
// past it, so a claim's stamped lease rounds up to a known second.
func claimAfterASecond() {
	time.Sleep(time.Millisecond)
}

// TestHeartbeatStopsWorkAfterASlowClaim claims a key whose copy takes 2.5
// refresh intervals, then hangs every renewal. Start stamps the lease before
// the copy, so with a 2s interval and the claim at the start of second S the
// lease lapses at S+7, its stop point is S+6, and Start returns at about S+5.
// The work must stop by the stop point. Renewing only a full interval after
// Start returned, it would run until S+7, the lapse.
func TestHeartbeatStopsWorkAfterASlowClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		origRefresh, origRetry := RefreshInterval, heartbeatRetryInterval
		RefreshInterval, heartbeatRetryInterval = 2*time.Second, 30*time.Second
		t.Cleanup(func() {
			RefreshInterval, heartbeatRetryInterval = origRefresh, origRetry
		})

		f := slowCopyGCS(5 * RefreshInterval / 2)
		qk := &queuedKey{
			client: newTestClient(t, f),
			attrs:  &keyAttrs{Name: queuedPrefix + "test-key"},
		}
		claimAfterASecond()
		owned, err := qk.Start(t.Context())
		if err != nil {
			t.Fatalf("Start() = %v", err)
		}
		oip := owned.(*inProgressKey)
		t.Cleanup(func() {
			oip.ownerCancel()
			<-oip.heartbeatStopped
		})

		rewrite, ok := findCall(f.recorded(), http.MethodPost, "rewriteTo")
		if !ok {
			t.Fatal("no copy recorded")
		}
		lapses, err := time.Parse(time.RFC3339, rewriteMetadata(t, rewrite)[expirationMetadataKey])
		if err != nil {
			t.Fatalf("stamped expiry: %v", err)
		}
		stopBy := lapses.Add(-RefreshInterval / 2)

		if at := cancelledAt(t, oip); at.After(stopBy) {
			t.Errorf("work cancelled %v after the stop point (%v relative to the lapse), want by it", at.Sub(stopBy).Round(time.Millisecond), at.Sub(lapses).Round(time.Millisecond))
		}
	})
}

// TestStartRefusesAClaimPastItsStopPoint claims a key whose copy lands after
// the stop point of the lease Start stamped: with a 1s interval and the claim
// at the start of second S, the lease lapses at S+4 and its stop point is
// S+3.5, and the copy lands at about S+3.8. Start must not return the key, as
// its work would start on a lease others may already see as orphaned. It must
// hand the key back to the queue with the attempt it counted refunded, so the
// refusal never spends the key's last attempt.
func TestStartRefusesAClaimPastItsStopPoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		origRefresh := RefreshInterval
		RefreshInterval = time.Second
		t.Cleanup(func() { RefreshInterval = origRefresh })

		const claimed = inProgressPrefix + "test-key"
		f := &fakeGCS{}
		f.handler = func(call gcsCall) (int, string) {
			switch {
			case call.method == http.MethodPost && strings.HasSuffix(call.path, "/o/"+claimed):
				// The claim's copy lands late, echoing the metadata it stamped.
				time.Sleep(3800 * time.Millisecond)
				var req struct {
					Metadata map[string]string `json:"metadata"`
				}
				_ = json.Unmarshal([]byte(call.body), &req)
				obj, _ := json.Marshal(map[string]any{
					"kind":           "storage#object",
					"bucket":         "test-bucket",
					"name":           claimed,
					"generation":     "2",
					"metageneration": "1",
					"metadata":       req.Metadata,
				})
				return http.StatusOK, `{"kind":"storage#rewriteResponse","done":true,"resource":` + string(obj) + `}`
			case call.method == http.MethodPost:
				// The requeue's copy back to queued/.
				return http.StatusOK, rewriteJSON(queuedPrefix+"test-key", 3)
			case call.method == http.MethodGet:
				return http.StatusOK, objectJSON(claimed, 2, 1)
			case call.method == http.MethodDelete:
				return http.StatusNoContent, ""
			default:
				return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
			}
		}
		qk := &queuedKey{
			client: newTestClient(t, f),
			attrs:  &keyAttrs{Name: queuedPrefix + "test-key"},
		}
		claimAfterASecond()
		owned, err := qk.Start(t.Context())
		if err == nil {
			oip := owned.(*inProgressKey)
			oip.ownerCancel()
			<-oip.heartbeatStopped
			t.Fatal("Start() = a claimed key, want an error for a claim past its stop point")
		}
		if errors.Is(err, workqueue.ErrClaimLost) {
			t.Errorf("Start() = %v, want an error other than a lost claim: no other dispatcher holds the key", err)
		}

		var requeue gcsCall
		for _, c := range f.recorded() {
			if c.method == http.MethodPost && strings.HasSuffix(c.path, "/o/"+queuedPrefix+"test-key") {
				requeue = c
			}
		}
		if requeue.method == "" {
			t.Fatal("the refused key was not copied back to queued/")
		}
		if got := rewriteMetadata(t, requeue)[attemptsMetadataKey]; got != "0" {
			t.Errorf("requeued attempts: got = %q, want = \"0\" (the refused claim's attempt refunded)", got)
		}
	})
}

// TestHeartbeatLandsASlowRenewal answers every renewal after 500ms, slower
// than a third of the 1.2s refresh interval. Retries are paced at a third,
// but each attempt keeps a full interval, so the renewals land and the work
// keeps running.
func TestHeartbeatLandsASlowRenewal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		origRefresh, origRetry := RefreshInterval, heartbeatRetryInterval
		RefreshInterval, heartbeatRetryInterval = 1200*time.Millisecond, 30*time.Second
		t.Cleanup(func() {
			RefreshInterval, heartbeatRetryInterval = origRefresh, origRetry
		})

		key := fmt.Sprintf("test-%d", rand.Int64())
		gen := rand.Int64N(1<<40) + 1
		f := &fakeGCS{}
		f.handler = func(call gcsCall) (int, string) {
			time.Sleep(500 * time.Millisecond)
			mg, _ := strconv.ParseInt(call.query.Get("ifMetagenerationMatch"), 10, 64)
			return http.StatusOK, objectJSON(inProgressPrefix+key, gen, mg+1)
		}
		oip := newTestKey(t, newTestClient(t, f), key, gen, 1)

		startHeartbeatForTest(t, oip)

		// Past the stop point of the first lease (3.0s).
		time.Sleep(4 * time.Second)
		if err := oip.Context().Err(); err != nil {
			t.Errorf("owner context: got = %v, want = nil (slow renewals that land must not cancel)", err)
		}
	})
}

// TestHeartbeatKeepsTheIntervalOfItsClaim changes RefreshInterval under a
// running heartbeat, as a test of another package does when it restores the
// interval: it cannot wait for the heartbeat of a key it never finishes. The
// heartbeat must renew on the interval its claim was made with, and under
// -race must not read the variable at all.
func TestHeartbeatKeepsTheIntervalOfItsClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		orig := RefreshInterval
		t.Cleanup(func() { RefreshInterval = orig })
		RefreshInterval = time.Second

		key := fmt.Sprintf("test-%d", rand.Int64())
		gen := rand.Int64N(1<<40) + 1
		renewed := make(chan struct{}, 1)
		f := &fakeGCS{}
		f.handler = func(gcsCall) (int, string) {
			select {
			case renewed <- struct{}{}:
			default:
			}
			return http.StatusOK, objectJSON(inProgressPrefix+key, gen, 2)
		}
		oip := newTestKey(t, newTestClient(t, f), key, gen, 1)
		oip.attrs.Metadata[expirationMetadataKey] = leaseExpiry(time.Now().UTC().Add(3 * RefreshInterval)).Format(time.RFC3339)
		startHeartbeatForTest(t, oip)
		RefreshInterval = time.Hour

		select {
		case <-renewed:
		case <-oip.Context().Done():
			t.Fatal("the heartbeat gave up its lease before renewing it")
		}
		patch, ok := findCall(f.recorded(), http.MethodPatch, "/o/"+inProgressPrefix+key)
		if !ok {
			t.Fatal("no renewal recorded")
		}
		stored, err := time.Parse(time.RFC3339, rewriteMetadata(t, patch)[expirationMetadataKey])
		if err != nil {
			t.Fatalf("stored expiry: %v", err)
		}
		// Three of the changed interval is three hours away.
		if limit := time.Now().Add(time.Hour); stored.After(limit) {
			t.Errorf("renewed expiry: got = %s, want one three seconds from the renewal", stored.Format(time.RFC3339))
		}
	})
}

// TestRefreshLeaseReturnsTheStoredExpiry checks that a renewal returns the
// expiry it wrote, to the second the metadata keeps, so the owner's stop
// point and other consumers' orphan check use the same instant.
func TestRefreshLeaseReturnsTheStoredExpiry(t *testing.T) {
	key := fmt.Sprintf("test-%d", rand.Int64())
	gen := rand.Int64N(1<<40) + 1
	f := &fakeGCS{}
	f.handler = func(call gcsCall) (int, string) {
		mg, _ := strconv.ParseInt(call.query.Get("ifMetagenerationMatch"), 10, 64)
		return http.StatusOK, objectJSON(inProgressPrefix+key, gen, mg+1)
	}
	oip := newTestKey(t, newTestClient(t, f), key, gen, 1)

	got, ok := oip.refreshLease(t.Context(), currentLeaseIntervals(), time.Now().Add(time.Hour))
	if !ok {
		t.Fatal("refreshLease: got = not renewed, want renewed")
	}
	patch, found := findCall(f.recorded(), http.MethodPatch, "")
	if !found {
		t.Fatal("no renewal recorded")
	}
	stored, err := time.Parse(time.RFC3339, rewriteMetadata(t, patch)[expirationMetadataKey])
	if err != nil {
		t.Fatalf("stored expiry: %v", err)
	}
	if !got.Equal(stored) {
		t.Errorf("returned expiry: got = %s, want = the stored %s", got.Format(time.RFC3339Nano), stored.Format(time.RFC3339Nano))
	}
	if min := time.Now().Add(3 * RefreshInterval); got.Before(min.Add(-time.Second)) {
		t.Errorf("returned expiry %s is shorter than three refresh intervals", got)
	}
}

// TestHeartbeatStopsWorkBeforeLeaseLapses fails the first renewal quickly and
// hangs every later one, as a partitioned pod sees it. The work must be
// cancelled before the lease lapses, when others may claim the key: an attempt
// that started before then must not carry it past. With a 2s refresh interval
// the work stops by the stop point at 5.0s, a second before the lapse at 6.0s.
func TestHeartbeatStopsWorkBeforeLeaseLapses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		origRefresh, origRetry := RefreshInterval, heartbeatRetryInterval
		RefreshInterval, heartbeatRetryInterval = 2*time.Second, 200*time.Millisecond
		t.Cleanup(func() {
			RefreshInterval, heartbeatRetryInterval = origRefresh, origRetry
		})

		key := fmt.Sprintf("test-%d", rand.Int64())
		var mu sync.Mutex
		calls := 0
		f := &fakeGCS{}
		f.handler = func(gcsCall) (int, string) {
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			if n == 1 {
				time.Sleep(80 * time.Millisecond)
			} else {
				time.Sleep(time.Second)
			}
			return http.StatusServiceUnavailable, errorJSON(http.StatusServiceUnavailable)
		}
		oip := newTestKey(t, newTestClient(t, f), key, rand.Int64N(1<<40)+1, 1)

		// Without a stamped expiration the lease runs 3 refreshes from the start.
		lapses := time.Now().Add(3 * RefreshInterval)
		startHeartbeatForTest(t, oip)

		if at := cancelledAt(t, oip); !at.Before(lapses) {
			t.Errorf("work cancelled %v after the lease lapsed, want before it", at.Sub(lapses))
		}
	})
}

func TestRequeuePinsGenerations(t *testing.T) {
	key := fmt.Sprintf("test-%d", rand.Int64())
	gen := rand.Int64N(1<<40) + 1

	f := &fakeGCS{}
	f.handler = func(call gcsCall) (int, string) {
		switch {
		case call.method == http.MethodPost && strings.Contains(call.path, "/rewriteTo/"):
			return http.StatusOK, rewriteJSON(queuedPrefix+key, rand.Int64N(1<<40)+1)
		case call.method == http.MethodDelete:
			return http.StatusNoContent, ""
		}
		return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
	}
	oip := newTestKey(t, newTestClient(t, f), key, gen, 1)

	if err := oip.RequeueWithOptions(t.Context(), workqueue.Options{}); err != nil {
		t.Fatalf("RequeueWithOptions() = %v, want nil", err)
	}

	calls := f.recorded()
	rewrite, ok := findCall(calls, http.MethodPost, "/rewriteTo/")
	if !ok {
		t.Fatal("rewrite call: got = none, want = one")
	}
	if got := rewrite.query.Get("sourceGeneration"); got != strconv.FormatInt(gen, 10) {
		t.Errorf("rewrite sourceGeneration: got = %q, want = %q", got, strconv.FormatInt(gen, 10))
	}
	if got := rewrite.query.Get("ifGenerationMatch"); got != "0" {
		t.Errorf("rewrite destination ifGenerationMatch: got = %q, want = %q (DoesNotExist)", got, "0")
	}
	del, ok := findCall(calls, http.MethodDelete, "/o/"+inProgressPrefix+key)
	if !ok {
		t.Fatal("in-progress delete call: got = none, want = one")
	}
	if got := del.query.Get("ifGenerationMatch"); got != strconv.FormatInt(gen, 10) {
		t.Errorf("delete ifGenerationMatch: got = %q, want = %q", got, strconv.FormatInt(gen, 10))
	}
}

func TestRequeueSkipsWhenOwnershipLost(t *testing.T) {
	t.Run("source generation gone", func(t *testing.T) {
		key := fmt.Sprintf("test-%d", rand.Int64())
		f := &fakeGCS{}
		f.handler = func(call gcsCall) (int, string) {
			if call.method == http.MethodPost && strings.Contains(call.path, "/rewriteTo/") {
				return http.StatusNotFound, errorJSON(http.StatusNotFound)
			}
			return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
		}
		oip := newTestKey(t, newTestClient(t, f), key, rand.Int64N(1<<40)+1, 1)

		if err := oip.RequeueWithOptions(t.Context(), workqueue.Options{}); err != nil {
			t.Fatalf("RequeueWithOptions() = %v, want nil", err)
		}
		if _, ok := findCall(f.recorded(), http.MethodDelete, "/o/"); ok {
			t.Error("delete call: got = one, want = none (must not touch the new owner's object)")
		}
	})

	t.Run("replaced between copy and delete", func(t *testing.T) {
		key := fmt.Sprintf("test-%d", rand.Int64())
		twinGen := rand.Int64N(1<<40) + 1
		f := &fakeGCS{}
		f.handler = func(call gcsCall) (int, string) {
			switch {
			case call.method == http.MethodPost && strings.Contains(call.path, "/rewriteTo/"):
				return http.StatusOK, rewriteJSON(queuedPrefix+key, twinGen)
			case call.method == http.MethodDelete && strings.Contains(call.path, "/o/"+inProgressPrefix+key):
				return http.StatusPreconditionFailed, errorJSON(http.StatusPreconditionFailed)
			case call.method == http.MethodDelete && strings.Contains(call.path, "/o/"+queuedPrefix+key):
				return http.StatusNoContent, ""
			}
			return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
		}
		oip := newTestKey(t, newTestClient(t, f), key, rand.Int64N(1<<40)+1, 1)

		if err := oip.RequeueWithOptions(t.Context(), workqueue.Options{}); err != nil {
			t.Fatalf("RequeueWithOptions() = %v, want nil", err)
		}
		// A live attempt still holds the in-progress object (its owner refreshed
		// the lease), so the twin is LEFT intact, never deleted: a concurrent
		// enqueue may have deduped into it without bumping its metageneration, so
		// deleting it could drop that event. A duplicate re-run is the safe bias.
		if _, ok := findCall(f.recorded(), http.MethodDelete, "/o/"+queuedPrefix+key); ok {
			t.Error("queued twin delete call: got = one, want = none (deleting could drop a deduped enqueue; leave it for at-least-once)")
		}
	})

	t.Run("keeps twin when in-progress already gone", func(t *testing.T) {
		key := fmt.Sprintf("test-%d", rand.Int64())
		f := &fakeGCS{}
		f.handler = func(call gcsCall) (int, string) {
			switch {
			case call.method == http.MethodPost && strings.Contains(call.path, "/rewriteTo/"):
				return http.StatusOK, rewriteJSON(queuedPrefix+key, rand.Int64N(1<<40)+1)
			case call.method == http.MethodDelete && strings.Contains(call.path, "/o/"+inProgressPrefix+key):
				return http.StatusNotFound, errorJSON(http.StatusNotFound)
			}
			return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
		}
		oip := newTestKey(t, newTestClient(t, f), key, rand.Int64N(1<<40)+1, 1)

		if err := oip.RequeueWithOptions(t.Context(), workqueue.Options{}); err != nil {
			t.Fatalf("RequeueWithOptions() = %v, want nil", err)
		}
		// With the in-progress object gone, the queued copy is the key's only
		// remaining record and must be left in place.
		if _, ok := findCall(f.recorded(), http.MethodDelete, "/o/"+queuedPrefix+key); ok {
			t.Error("queued twin delete call: got = one, want = none (the twin is the key's only record)")
		}
	})
}

func TestRequeueMergesIntoExistingQueuedTwin(t *testing.T) {
	key := fmt.Sprintf("test-%d", rand.Int64())
	gen := rand.Int64N(1<<40) + 1

	f := &fakeGCS{}
	f.handler = func(call gcsCall) (int, string) {
		switch {
		case call.method == http.MethodPost && strings.Contains(call.path, "/rewriteTo/"):
			// The queued twin already exists.
			return http.StatusPreconditionFailed, errorJSON(http.StatusPreconditionFailed)
		case call.method == http.MethodGet && strings.Contains(call.path, "/o/"+queuedPrefix+key):
			return http.StatusOK, objectJSON(queuedPrefix+key, rand.Int64N(1<<40)+1, 1)
		case call.method == http.MethodPatch && strings.Contains(call.path, "/o/"+queuedPrefix+key):
			return http.StatusOK, objectJSON(queuedPrefix+key, rand.Int64N(1<<40)+1, 2)
		case call.method == http.MethodDelete:
			return http.StatusNoContent, ""
		}
		return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
	}
	oip := newTestKey(t, newTestClient(t, f), key, gen, 1)

	if err := oip.RequeueWithOptions(t.Context(), workqueue.Options{}); err != nil {
		t.Fatalf("RequeueWithOptions() = %v, want nil", err)
	}
	del, ok := findCall(f.recorded(), http.MethodDelete, "/o/"+inProgressPrefix+key)
	if !ok {
		t.Fatal("in-progress delete call: got = none, want = one")
	}
	if got := del.query.Get("ifGenerationMatch"); got != strconv.FormatInt(gen, 10) {
		t.Errorf("delete ifGenerationMatch: got = %q, want = %q", got, strconv.FormatInt(gen, 10))
	}
}

func TestCompletePinsDelete(t *testing.T) {
	tests := []struct {
		name         string
		deleteStatus int
		wantErr      bool
		wantCounted  float64
	}{{
		name:         "deletes own generation",
		deleteStatus: http.StatusNoContent,
		wantCounted:  1,
	}, {
		name:         "skips delete when ownership lost",
		deleteStatus: http.StatusPreconditionFailed,
		wantCounted:  1,
	}, {
		name:         "surfaces transient errors",
		deleteStatus: http.StatusServiceUnavailable,
		wantErr:      true,
	}}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			key := fmt.Sprintf("test-%d", rand.Int64())
			gen := rand.Int64N(1<<40) + 1

			f := &fakeGCS{}
			f.handler = func(call gcsCall) (int, string) {
				switch {
				case call.method == http.MethodDelete && strings.Contains(call.path, "/o/"+deadLetterPrefix+key):
					// Best-effort dead-letter cleanup: nothing to delete.
					return http.StatusNotFound, errorJSON(http.StatusNotFound)
				case call.method == http.MethodDelete && strings.Contains(call.path, "/o/"+inProgressPrefix+key):
					if test.deleteStatus == http.StatusNoContent {
						return http.StatusNoContent, ""
					}
					return test.deleteStatus, errorJSON(test.deleteStatus)
				}
				return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
			}
			oip := newTestKey(t, newTestClient(t, f), key, gen, 1)
			oip.queueName = key

			err := oip.Complete(t.Context())
			if gotErr := err != nil; gotErr != test.wantErr {
				t.Fatalf("Complete() = %v, want error = %v", err, test.wantErr)
			}
			checkCompletions(t, oip, test.wantCounted, 0)
			del, ok := findCall(f.recorded(), http.MethodDelete, "/o/"+inProgressPrefix+key)
			if !ok {
				t.Fatal("in-progress delete call: got = none, want = one")
			}
			if got := del.query.Get("ifGenerationMatch"); got != strconv.FormatInt(gen, 10) {
				t.Errorf("delete ifGenerationMatch: got = %q, want = %q", got, strconv.FormatInt(gen, 10))
			}
		})
	}
}

func TestDeadletterPinsGenerations(t *testing.T) {
	t.Run("dead-letters own generation", func(t *testing.T) {
		key := fmt.Sprintf("test-%d", rand.Int64())
		gen := rand.Int64N(1<<40) + 1

		f := &fakeGCS{}
		f.handler = func(call gcsCall) (int, string) {
			switch {
			case call.method == http.MethodGet && strings.Contains(call.path, "/o/"+queuedPrefix+key):
				// No copy was queued during the attempt.
				return http.StatusNotFound, errorJSON(http.StatusNotFound)
			case call.method == http.MethodPost && strings.Contains(call.path, "/rewriteTo/"):
				return http.StatusOK, rewriteJSON(deadLetterPrefix+key, rand.Int64N(1<<40)+1)
			case call.method == http.MethodDelete:
				return http.StatusNoContent, ""
			}
			return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
		}
		oip := newTestKey(t, newTestClient(t, f), key, gen, 1)

		if err := oip.Deadletter(t.Context()); err != nil {
			t.Fatalf("Deadletter() = %v, want nil", err)
		}
		calls := f.recorded()
		rewrite, ok := findCall(calls, http.MethodPost, "/rewriteTo/")
		if !ok {
			t.Fatal("rewrite call: got = none, want = one")
		}
		if got := rewrite.query.Get("sourceGeneration"); got != strconv.FormatInt(gen, 10) {
			t.Errorf("rewrite sourceGeneration: got = %q, want = %q", got, strconv.FormatInt(gen, 10))
		}
		del, ok := findCall(calls, http.MethodDelete, "/o/"+inProgressPrefix+key)
		if !ok {
			t.Fatal("in-progress delete call: got = none, want = one")
		}
		if got := del.query.Get("ifGenerationMatch"); got != strconv.FormatInt(gen, 10) {
			t.Errorf("delete ifGenerationMatch: got = %q, want = %q", got, strconv.FormatInt(gen, 10))
		}
	})

	t.Run("skips when source generation gone", func(t *testing.T) {
		key := fmt.Sprintf("test-%d", rand.Int64())
		f := &fakeGCS{}
		f.handler = func(call gcsCall) (int, string) {
			switch {
			case call.method == http.MethodGet && strings.Contains(call.path, "/o/"+queuedPrefix+key):
				return http.StatusNotFound, errorJSON(http.StatusNotFound)
			case call.method == http.MethodPost && strings.Contains(call.path, "/rewriteTo/"):
				return http.StatusNotFound, errorJSON(http.StatusNotFound)
			}
			return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
		}
		oip := newTestKey(t, newTestClient(t, f), key, rand.Int64N(1<<40)+1, 1)
		oip.queueName = key

		if err := oip.Deadletter(t.Context()); !errors.Is(err, workqueue.ErrDeadletterSkipped) {
			t.Fatalf("Deadletter() = %v, want ErrDeadletterSkipped", err)
		}
		checkCompletions(t, oip, 0, 0)
		if _, ok := findCall(f.recorded(), http.MethodDelete, "/o/"); ok {
			t.Error("delete call: got = one, want = none (must not touch the new owner's object)")
		}
	})

	// Once the copy has landed the move is reported as a success even when the
	// conditioned delete finds the object replaced (412) or already gone (404,
	// as when the client's idempotent retry re-issues a delete that succeeded).
	// Nothing was absorbed, either because no copy was queued or because the
	// queued delete found a newer copy (412), so nothing is restored.
	for _, test := range []struct {
		name         string
		queuedDelete int // queued delete answer; no copy is queued when unset
		deleteStatus int
	}{{
		name:         "reports success when replaced after copy",
		deleteStatus: http.StatusPreconditionFailed,
	}, {
		name:         "reports success when delete finds the object gone",
		deleteStatus: http.StatusNotFound,
	}, {
		name:         "restores nothing when replaced after a newer copy survived",
		queuedDelete: http.StatusPreconditionFailed,
		deleteStatus: http.StatusPreconditionFailed,
	}, {
		name:         "restores nothing when gone after a newer copy survived",
		queuedDelete: http.StatusPreconditionFailed,
		deleteStatus: http.StatusNotFound,
	}} {
		t.Run(test.name, func(t *testing.T) {
			key := fmt.Sprintf("test-%d", rand.Int64())
			f := &fakeGCS{}
			f.handler = func(call gcsCall) (int, string) {
				switch {
				case call.method == http.MethodGet && strings.Contains(call.path, "/o/"+queuedPrefix+key):
					if test.queuedDelete == 0 {
						// No copy was queued during the attempt.
						return http.StatusNotFound, errorJSON(http.StatusNotFound)
					}
					return http.StatusOK, objectJSON(queuedPrefix+key, rand.Int64N(1<<40)+1, 1)
				case call.method == http.MethodPost && strings.Contains(call.path, "/rewriteTo/"):
					return http.StatusOK, rewriteJSON(deadLetterPrefix+key, rand.Int64N(1<<40)+1)
				case call.method == http.MethodDelete && strings.Contains(call.path, "/o/"+queuedPrefix+key):
					return test.queuedDelete, errorJSON(test.queuedDelete)
				case call.method == http.MethodDelete:
					return test.deleteStatus, errorJSON(test.deleteStatus)
				}
				return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
			}
			oip := newTestKey(t, newTestClient(t, f), key, rand.Int64N(1<<40)+1, 1)

			if err := oip.DeadletterWithOptions(t.Context(), workqueue.DeadletterOptions{AbsorbQueued: true}); err != nil {
				t.Fatalf("DeadletterWithOptions() = %v, want nil (the dead-letter entry already landed)", err)
			}
			if _, ok := findCall(f.recorded(), http.MethodDelete, "/o/"+queuedPrefix+key); ok != (test.queuedDelete != 0) {
				t.Errorf("queued delete issued: got = %t, want = %t", ok, test.queuedDelete != 0)
			}
			if _, ok := findCall(f.recorded(), http.MethodPost, "/upload/"); ok {
				t.Error("restore of the queued copy: got = one, want = none (nothing was absorbed)")
			}
		})
	}
}

// TestDeadletterAbsorbsQueuedCopy verifies that a dead-letter with
// AbsorbQueued deletes a copy of the key queued during the attempt, pinned to
// the generation it read before the dead-letter copy, and does so before
// releasing the in-progress object, which is what keeps another dispatcher
// from claiming the copy first. A copy that is already gone, or replaced by a
// newer generation, is left alone. When the copy can't be deleted, or can't
// be read, the in-progress object stays, so a later sweep retries the move. A
// plain Deadletter neither reads nor deletes the copy.
func TestDeadletterAbsorbsQueuedCopy(t *testing.T) {
	for _, test := range []struct {
		name             string
		plain            bool // plain Deadletter, without AbsorbQueued
		queuedAbsent     bool
		getStatus        int
		copyStatus       int // scripted failure for the dead-letter copy, if any
		queuedStatus     int
		inProgressStatus int // scripted failure for the in-progress delete, if any
		wantErr          bool
		wantRewrite      bool
		wantDeletes      []string
	}{
		{name: "deletes the copy, then the in-progress object", queuedStatus: http.StatusNoContent, wantRewrite: true, wantDeletes: []string{"queued", "in-progress"}},
		{name: "leaves a newer copy that replaced the one read", queuedStatus: http.StatusPreconditionFailed, wantRewrite: true, wantDeletes: []string{"queued", "in-progress"}},
		{name: "goes on when the copy vanished after the read", queuedStatus: http.StatusNotFound, wantRewrite: true, wantDeletes: []string{"queued", "in-progress"}},
		{name: "keeps the in-progress object when the copy survives", queuedStatus: http.StatusForbidden, wantErr: true, wantRewrite: true, wantDeletes: []string{"queued"}},
		{name: "skips the delete when no copy was queued", queuedAbsent: true, wantRewrite: true, wantDeletes: []string{"in-progress"}},
		{name: "moves nothing when the copy can't be read", getStatus: http.StatusForbidden, wantErr: true},
		{name: "deletes nothing when the dead-letter copy fails", copyStatus: http.StatusServiceUnavailable, wantErr: true, wantRewrite: true},
		{name: "reports an in-progress delete that failed", queuedStatus: http.StatusNoContent, inProgressStatus: http.StatusServiceUnavailable, wantErr: true, wantRewrite: true, wantDeletes: []string{"queued", "in-progress"}},
		{name: "plain dead-letter leaves the copy", plain: true, wantRewrite: true, wantDeletes: []string{"in-progress"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			key := fmt.Sprintf("test-%d", rand.Int64())
			queuedGen := rand.Int64N(1<<40) + 1
			f := &fakeGCS{}
			f.handler = func(call gcsCall) (int, string) {
				switch {
				case call.method == http.MethodGet && strings.Contains(call.path, "/o/"+queuedPrefix+key):
					if test.getStatus != 0 {
						return test.getStatus, errorJSON(test.getStatus)
					}
					if test.queuedAbsent {
						return http.StatusNotFound, errorJSON(http.StatusNotFound)
					}
					return http.StatusOK, objectJSON(queuedPrefix+key, queuedGen, 1)
				case call.method == http.MethodPost && strings.Contains(call.path, "/rewriteTo/"):
					if test.copyStatus != 0 {
						return test.copyStatus, errorJSON(test.copyStatus)
					}
					return http.StatusOK, rewriteJSON(deadLetterPrefix+key, rand.Int64N(1<<40)+1)
				case call.method == http.MethodDelete && strings.Contains(call.path, "/o/"+queuedPrefix+key):
					if test.queuedStatus == http.StatusNoContent {
						return http.StatusNoContent, ""
					}
					return test.queuedStatus, errorJSON(test.queuedStatus)
				case call.method == http.MethodDelete && strings.Contains(call.path, "/o/"+inProgressPrefix+key):
					if test.inProgressStatus != 0 {
						return test.inProgressStatus, errorJSON(test.inProgressStatus)
					}
					return http.StatusNoContent, ""
				}
				return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
			}
			oip := newTestKey(t, newTestClient(t, f), key, rand.Int64N(1<<40)+1, 1)
			oip.queueName = key

			var err error
			if test.plain {
				err = oip.Deadletter(t.Context())
			} else {
				err = oip.DeadletterWithOptions(t.Context(), workqueue.DeadletterOptions{AbsorbQueued: true})
			}
			if gotErr := err != nil; gotErr != test.wantErr {
				t.Fatalf("Deadletter(plain=%t) = %v, want error = %t", test.plain, err, test.wantErr)
			}
			// A failed move is retried, so counting it would count the key twice.
			if test.wantErr {
				checkCompletions(t, oip, 0, 0)
			} else {
				checkCompletions(t, oip, 0, 1)
			}
			if _, got := findCall(f.recorded(), http.MethodGet, "/o/"+queuedPrefix+key); got == test.plain {
				t.Errorf("queued copy read: got = %t, want = %t", got, !test.plain)
			}

			var order []string
			for _, call := range f.recorded() {
				if call.method != http.MethodDelete {
					continue
				}
				switch {
				case strings.Contains(call.path, "/o/"+queuedPrefix+key):
					order = append(order, "queued")
					if got, want := call.query.Get("ifGenerationMatch"), strconv.FormatInt(queuedGen, 10); got != want {
						t.Errorf("queued delete ifGenerationMatch: got = %q, want = %q", got, want)
					}
				case strings.Contains(call.path, "/o/"+inProgressPrefix+key):
					order = append(order, "in-progress")
				}
			}
			if !slices.Equal(order, test.wantDeletes) {
				t.Errorf("deletes: got = %v, want = %v", order, test.wantDeletes)
			}
			if _, got := findCall(f.recorded(), http.MethodPost, "/rewriteTo/"); got != test.wantRewrite {
				t.Errorf("dead-letter rewrite issued: got = %t, want = %t", got, test.wantRewrite)
			}
		})
	}
}

// uploadMetadata returns the custom metadata of a multipart upload, read from
// the JSON object resource that is the request's first part.
func uploadMetadata(t *testing.T, call gcsCall) map[string]string {
	t.Helper()
	for line := range strings.SplitSeq(call.body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var obj struct {
			Metadata map[string]string `json:"metadata"`
		}
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("upload resource %q: %v", line, err)
		}
		return obj.Metadata
	}
	t.Fatalf("upload body has no object resource: %q", call.body)
	return nil
}

// TestDeadletterRestoresAbsorbedCopy verifies that when Deadletter absorbs a
// queued copy and then finds a live owner holding the in-progress object, it
// puts the copy back, since that owner's Complete removes the dead-letter
// entry and the copy would otherwise be the producer's only lost event. A
// copy a producer queued again in the meantime already carries the event.
// The in-progress object may also be gone because the delete already landed,
// so the restored copy carries the attempt count, keeping a dead-lettered key
// from starting a new retry budget.
func TestDeadletterRestoresAbsorbedCopy(t *testing.T) {
	for _, test := range []struct {
		name          string
		requeued      bool // a producer queues the key again before restore
		deleteStatus  int  // in-progress delete answer; 412 when unset
		restoreStatus int  // scripted failure for the re-create, if any
		wantErr       bool
	}{
		{name: "re-creates the absorbed copy"},
		{name: "re-creates the absorbed copy when the delete already landed", deleteStatus: http.StatusNotFound},
		{name: "accepts a copy a producer queued again", requeued: true},
		{name: "reports a re-create that failed", restoreStatus: http.StatusInternalServerError, wantErr: true},
		{name: "reports a re-create that was refused", restoreStatus: http.StatusForbidden, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			key := fmt.Sprintf("test-%d", rand.Int64())
			gen, metagen := rand.Int64N(1<<40)+1, rand.Int64N(100)+1
			queuedGen := rand.Int64N(1<<40) + 1
			priority := strconv.Itoa(rand.IntN(1000))
			queuedName := queuedPrefix + key

			// The handler keeps whether the queued copy exists so that the
			// re-create is answered as GCS would: ifGenerationMatch=0 on an
			// object that exists fails its precondition.
			var mu sync.Mutex
			queuedExists := true
			f := &fakeGCS{}
			f.handler = func(call gcsCall) (int, string) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case call.method == http.MethodGet && strings.Contains(call.path, "/o/"+queuedName):
					return http.StatusOK, fmt.Sprintf(`{"kind":"storage#object","bucket":"test-bucket","name":%q,"generation":"%d","metageneration":"1","metadata":{%q:%q}}`,
						queuedName, queuedGen, priorityMetadataKey, priority)
				case call.method == http.MethodGet && strings.Contains(call.path, "/o/"+inProgressPrefix+key):
					// Freshness re-read: the lease is still the one observed.
					return http.StatusOK, objectJSON(inProgressPrefix+key, gen, metagen)
				case call.method == http.MethodPost && strings.Contains(call.path, "/rewriteTo/"):
					return http.StatusOK, rewriteJSON(deadLetterPrefix+key, rand.Int64N(1<<40)+1)
				case call.method == http.MethodDelete && strings.Contains(call.path, "/o/"+queuedName):
					if !queuedExists {
						return http.StatusNotFound, errorJSON(http.StatusNotFound)
					}
					queuedExists = false
					return http.StatusNoContent, ""
				case call.method == http.MethodDelete && strings.Contains(call.path, "/o/"+inProgressPrefix+key):
					// The live owner's refresh moved the metageneration,
					// or, for 404, an earlier try of this delete landed.
					if test.requeued {
						queuedExists = true
					}
					status := http.StatusPreconditionFailed
					if test.deleteStatus != 0 {
						status = test.deleteStatus
					}
					return status, errorJSON(status)
				case call.method == http.MethodPost && strings.HasPrefix(call.path, "/upload/") && call.query.Get("name") == queuedName:
					if test.restoreStatus != 0 {
						return test.restoreStatus, errorJSON(test.restoreStatus)
					}
					if call.query.Get("ifGenerationMatch") == "0" && queuedExists {
						return http.StatusPreconditionFailed, errorJSON(http.StatusPreconditionFailed)
					}
					queuedExists = true
					return http.StatusOK, objectJSON(queuedName, rand.Int64N(1<<40)+1, 1)
				}
				return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
			}
			oip := newObservedKey(newTestClient(t, f), key, gen, metagen)
			oip.queueName = key
			attempts := strconv.Itoa(rand.IntN(1000) + 2)
			oip.attrs.Metadata[attemptsMetadataKey] = attempts

			err := oip.DeadletterWithOptions(t.Context(), workqueue.DeadletterOptions{AbsorbQueued: true})
			if gotErr := err != nil; gotErr != test.wantErr {
				t.Fatalf("DeadletterWithOptions() = %v, want error = %t", err, test.wantErr)
			}
			if test.wantErr {
				checkCompletions(t, oip, 0, 0)
			} else {
				checkCompletions(t, oip, 0, 1)
			}

			var upload gcsCall
			var found bool
			for _, call := range f.recorded() {
				if call.method == http.MethodPost && strings.HasPrefix(call.path, "/upload/") {
					upload, found = call, true
				}
			}
			if !found {
				t.Fatal("no re-create of the queued copy was issued")
			}
			if got := upload.query.Get("name"); got != queuedName {
				t.Errorf("re-create name: got = %q, want = %q", got, queuedName)
			}
			if got := upload.query.Get("ifGenerationMatch"); got != "0" {
				t.Errorf("re-create ifGenerationMatch: got = %q, want = %q (DoesNotExist)", got, "0")
			}
			want := map[string]string{priorityMetadataKey: priority, attemptsMetadataKey: attempts}
			if diff := cmp.Diff(want, uploadMetadata(t, upload)); diff != "" {
				t.Errorf("re-create metadata: (-want, +got) = %s", diff)
			}
			if !test.wantErr {
				mu.Lock()
				defer mu.Unlock()
				if !queuedExists {
					t.Error("queued copy: got = absent, want = present")
				}
			}
		})
	}
}

// TestObservedDeadletterCountsExpiredLease verifies that an orphan retired by
// Deadletter increments mExpiredLeases once, exactly as one retired by Requeue
// does, so the sweep's dead-letter path does not hide the lease expiries that
// finally settle a key.
func TestObservedDeadletterCountsExpiredLease(t *testing.T) {
	key := fmt.Sprintf("test-%d", rand.Int64())
	gen, metagen := rand.Int64N(1<<40)+1, rand.Int64N(100)+1

	f := &fakeGCS{}
	f.handler = func(call gcsCall) (int, string) {
		switch {
		case call.method == http.MethodGet && strings.Contains(call.path, "/o/"+queuedPrefix+key):
			// No copy was queued during the attempt.
			return http.StatusNotFound, errorJSON(http.StatusNotFound)
		case call.method == http.MethodGet && strings.Contains(call.path, "/o/"+inProgressPrefix+key):
			return http.StatusOK, objectJSON(inProgressPrefix+key, gen, metagen)
		case call.method == http.MethodPost && strings.Contains(call.path, "/rewriteTo/"):
			return http.StatusOK, rewriteJSON(deadLetterPrefix+key, rand.Int64N(1<<40)+1)
		case call.method == http.MethodDelete:
			return http.StatusNoContent, ""
		}
		return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
	}
	// newObservedKey carries no lease expiration, which IsOrphaned reports as
	// orphaned.
	oip := newObservedKey(newTestClient(t, f), key, gen, metagen)
	if !oip.IsOrphaned() {
		t.Fatal("IsOrphaned() = false, want true for a key without a lease expiration")
	}

	before := testutil.ToFloat64(mExpiredLeases.With(oip.baseLabels()))
	if err := oip.Deadletter(t.Context()); err != nil {
		t.Fatalf("Deadletter() = %v, want nil", err)
	}
	if got := testutil.ToFloat64(mExpiredLeases.With(oip.baseLabels())); got != before+1 {
		t.Errorf("expired leases: got = %v, want = %v", got, before+1)
	}
}

// TestObservedFlooredRequeueCountsExpiredLease verifies that an orphan the
// sweep requeues with NotBeforeFloor, which goes straight to
// RequeueWithOptions, increments mExpiredLeases once, so counting it only in
// Requeue would hide a floored key's lease expiries.
func TestObservedFlooredRequeueCountsExpiredLease(t *testing.T) {
	key := fmt.Sprintf("test-%d", rand.Int64())
	gen, metagen := rand.Int64N(1<<40)+1, rand.Int64N(100)+1

	f := &fakeGCS{}
	f.handler = func(call gcsCall) (int, string) {
		switch {
		case call.method == http.MethodGet && strings.Contains(call.path, "/o/"+inProgressPrefix+key):
			return http.StatusOK, objectJSON(inProgressPrefix+key, gen, metagen)
		case call.method == http.MethodPost && strings.Contains(call.path, "/rewriteTo/"):
			return http.StatusOK, rewriteJSON(queuedPrefix+key, rand.Int64N(1<<40)+1)
		case call.method == http.MethodDelete:
			return http.StatusNoContent, ""
		}
		return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
	}
	// newObservedKey carries no lease expiration, which IsOrphaned reports as
	// orphaned.
	oip := newObservedKey(newTestClient(t, f), key, gen, metagen)
	if !oip.IsOrphaned() {
		t.Fatal("IsOrphaned() = false, want true for a key without a lease expiration")
	}

	before := testutil.ToFloat64(mExpiredLeases.With(oip.baseLabels()))
	if err := oip.RequeueWithOptions(t.Context(), workqueue.Options{NotBeforeFloor: true}); err != nil {
		t.Fatalf("RequeueWithOptions() = %v, want nil", err)
	}
	if got := testutil.ToFloat64(mExpiredLeases.With(oip.baseLabels())); got != before+1 {
		t.Errorf("expired leases: got = %v, want = %v", got, before+1)
	}
}

// TestObservedDeadletterPinsCopySourceMetageneration verifies that an observed
// key's Deadletter pins the copy source to the metageneration the freshness
// re-read returned, so a lease refresh landing between the re-read and the copy
// fails the copy. Without the pin the copy succeeds (the generation is
// unchanged), the metageneration-pinned delete fails, and a dead-letter twin is
// left behind while the live lease keeps running.
func TestObservedDeadletterPinsCopySourceMetageneration(t *testing.T) {
	key := fmt.Sprintf("test-%d", rand.Int64())
	gen, metagen := rand.Int64N(1<<40)+1, rand.Int64N(100)+2

	// deadLettered records whether the fake accepted a copy into dead-letter/,
	// which is a twin written next to the live lease.
	var mu sync.Mutex
	deadLettered := false
	f := &fakeGCS{}
	f.handler = func(call gcsCall) (int, string) {
		switch {
		case call.method == http.MethodGet && strings.Contains(call.path, "/o/"+queuedPrefix+key):
			// No copy was queued during the attempt.
			return http.StatusNotFound, errorJSON(http.StatusNotFound)
		case call.method == http.MethodGet && strings.Contains(call.path, "/o/"+inProgressPrefix+key):
			// Freshness re-read: the lease is still the one observed.
			return http.StatusOK, objectJSON(inProgressPrefix+key, gen, metagen)
		case call.method == http.MethodPost && strings.Contains(call.path, "/rewriteTo/"):
			// The owner refreshed its lease after the re-read. A source pinned
			// to the observed metageneration fails the precondition; an
			// unpinned source copies the refreshed object.
			if call.query.Get("ifSourceMetagenerationMatch") == strconv.FormatInt(metagen, 10) {
				return http.StatusPreconditionFailed, errorJSON(http.StatusPreconditionFailed)
			}
			mu.Lock()
			deadLettered = true
			mu.Unlock()
			return http.StatusOK, rewriteJSON(deadLetterPrefix+key, rand.Int64N(1<<40)+1)
		case call.method == http.MethodDelete:
			return http.StatusPreconditionFailed, errorJSON(http.StatusPreconditionFailed)
		}
		return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
	}
	oip := newObservedKey(newTestClient(t, f), key, gen, metagen)

	if err := oip.Deadletter(t.Context()); !errors.Is(err, workqueue.ErrDeadletterSkipped) {
		t.Fatalf("Deadletter() = %v, want ErrDeadletterSkipped (lost ownership is a skip)", err)
	}

	calls := f.recorded()
	if _, ok := findCall(calls, http.MethodGet, "/o/"+inProgressPrefix+key); !ok {
		t.Fatal("Attrs() call: got = none, want = one (freshness check must run for observed keys)")
	}
	rewrite, ok := findCall(calls, http.MethodPost, "/rewriteTo/")
	if !ok {
		t.Fatal("rewrite call: got = none, want = one")
	}
	if got := rewrite.query.Get("ifSourceMetagenerationMatch"); got != strconv.FormatInt(metagen, 10) {
		t.Errorf("rewrite ifSourceMetagenerationMatch: got = %q, want = %q", got, strconv.FormatInt(metagen, 10))
	}
	if _, ok := findCall(calls, http.MethodDelete, "/o/"+inProgressPrefix+key); ok {
		t.Error("delete call: got = one, want = none (copy failed, the live lease must stay intact)")
	}
	mu.Lock()
	defer mu.Unlock()
	if deadLettered {
		t.Error("dead-letter object: got = written, want = none (a twin of a live lease)")
	}
}

func TestObservedRequeueFreshnessGuard(t *testing.T) {
	tests := []struct {
		name        string
		attrsStatus func(gen, metagen int64) (int, string)
		wantRequeue bool
	}{{
		name: "requeues when lease unchanged",
		attrsStatus: func(gen, metagen int64) (int, string) {
			return http.StatusOK, ""
		},
		wantRequeue: true,
	}, {
		name: "skips when lease refreshed since observation",
		attrsStatus: func(gen, metagen int64) (int, string) {
			return http.StatusOK, "bump-metagen"
		},
	}, {
		name: "skips when object replaced",
		attrsStatus: func(gen, metagen int64) (int, string) {
			return http.StatusOK, "bump-gen"
		},
	}, {
		name: "skips when object gone",
		attrsStatus: func(gen, metagen int64) (int, string) {
			return http.StatusNotFound, errorJSON(http.StatusNotFound)
		},
	}}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			key := fmt.Sprintf("test-%d", rand.Int64())
			gen, metagen := rand.Int64N(1<<40)+1, rand.Int64N(100)+2

			f := &fakeGCS{}
			f.handler = func(call gcsCall) (int, string) {
				switch {
				case call.method == http.MethodGet && strings.Contains(call.path, "/o/"+inProgressPrefix+key):
					status, body := test.attrsStatus(gen, metagen)
					if status != http.StatusOK {
						return status, body
					}
					switch body {
					case "bump-metagen":
						return status, objectJSON(inProgressPrefix+key, gen, metagen+1)
					case "bump-gen":
						return status, objectJSON(inProgressPrefix+key, gen+1, 1)
					}
					return status, objectJSON(inProgressPrefix+key, gen, metagen)
				case call.method == http.MethodPost && strings.Contains(call.path, "/rewriteTo/"):
					return http.StatusOK, rewriteJSON(queuedPrefix+key, rand.Int64N(1<<40)+1)
				case call.method == http.MethodDelete:
					return http.StatusNoContent, ""
				}
				return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
			}
			oip := newObservedKey(newTestClient(t, f), key, gen, metagen)

			if err := oip.RequeueWithOptions(t.Context(), workqueue.Options{}); err != nil {
				t.Fatalf("RequeueWithOptions() = %v, want nil", err)
			}

			calls := f.recorded()
			_, gotRewrite := findCall(calls, http.MethodPost, "/rewriteTo/")
			if gotRewrite != test.wantRequeue {
				t.Errorf("rewrite call present: got = %v, want = %v", gotRewrite, test.wantRequeue)
			}
			del, gotDelete := findCall(calls, http.MethodDelete, "/o/"+inProgressPrefix+key)
			if gotDelete != test.wantRequeue {
				t.Errorf("delete call present: got = %v, want = %v", gotDelete, test.wantRequeue)
			}
			if !test.wantRequeue {
				return
			}
			// The observed-key delete must pin both the generation and the
			// metageneration verified by the freshness check.
			if got := del.query.Get("ifGenerationMatch"); got != strconv.FormatInt(gen, 10) {
				t.Errorf("delete ifGenerationMatch: got = %q, want = %q", got, strconv.FormatInt(gen, 10))
			}
			if got := del.query.Get("ifMetagenerationMatch"); got != strconv.FormatInt(metagen, 10) {
				t.Errorf("delete ifMetagenerationMatch: got = %q, want = %q", got, strconv.FormatInt(metagen, 10))
			}
		})
	}
}

func TestCompleteDrainsActiveHeartbeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		setLeaseIntervals(t, 30*time.Millisecond)

		key := fmt.Sprintf("test-%d", rand.Int64())
		gen := rand.Int64N(1<<40) + 1

		f := &fakeGCS{}
		f.handler = func(call gcsCall) (int, string) {
			switch {
			case call.method == http.MethodPatch:
				// Hold heartbeat updates open so Complete races an in-flight
				// refresh; cancellation must abort it client-side.
				time.Sleep(100 * time.Millisecond)
				mg, _ := strconv.ParseInt(call.query.Get("ifMetagenerationMatch"), 10, 64)
				return http.StatusOK, objectJSON(inProgressPrefix+key, gen, mg+1)
			case call.method == http.MethodDelete && strings.Contains(call.path, "/o/"+deadLetterPrefix+key):
				return http.StatusNotFound, errorJSON(http.StatusNotFound)
			case call.method == http.MethodDelete && strings.Contains(call.path, "/o/"+inProgressPrefix+key):
				return http.StatusNoContent, ""
			}
			return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
		}
		oip := newTestKey(t, newTestClient(t, f), key, gen, 1)

		startHeartbeatForTest(t, oip)

		// Wait until at least one heartbeat update is in flight.
		waitFor(t, func() bool {
			_, ok := findCall(f.recorded(), http.MethodPatch, "/o/"+inProgressPrefix+key)
			return ok
		}, "an in-flight heartbeat update")

		if err := oip.Complete(t.Context()); err != nil {
			t.Fatalf("Complete() = %v, want nil", err)
		}

		// Complete must have waited for the heartbeat goroutine to exit.
		select {
		case <-oip.heartbeatStopped:
		default:
			t.Error("heartbeat goroutine: got = running, want = stopped after Complete")
		}
	})
}

func TestRequeueRetriesWhenQueuedTwinVanishesMidMerge(t *testing.T) {
	key := fmt.Sprintf("test-%d", rand.Int64())
	gen := rand.Int64N(1<<40) + 1

	// First pass: the copy hits the existing queued twin (precondition
	// failure), but the twin is deleted before its metadata can be merged.
	// Second pass: the copy succeeds against the now-vacant queued name.
	var mu sync.Mutex
	rewrites := 0
	f := &fakeGCS{}
	f.handler = func(call gcsCall) (int, string) {
		switch {
		case call.method == http.MethodPost && strings.Contains(call.path, "/rewriteTo/"):
			mu.Lock()
			defer mu.Unlock()
			rewrites++
			if rewrites == 1 {
				return http.StatusPreconditionFailed, errorJSON(http.StatusPreconditionFailed)
			}
			return http.StatusOK, rewriteJSON(queuedPrefix+key, rand.Int64N(1<<40)+1)
		case call.method == http.MethodGet && strings.Contains(call.path, "/o/"+queuedPrefix+key):
			return http.StatusNotFound, errorJSON(http.StatusNotFound)
		case call.method == http.MethodDelete && strings.Contains(call.path, "/o/"+inProgressPrefix+key):
			return http.StatusNoContent, ""
		}
		return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
	}
	oip := newTestKey(t, newTestClient(t, f), key, gen, 1)

	if err := oip.RequeueWithOptions(t.Context(), workqueue.Options{}); err != nil {
		t.Fatalf("RequeueWithOptions() = %v, want nil", err)
	}

	calls := f.recorded()
	gotRewrites := 0
	for _, c := range calls {
		if c.method == http.MethodPost && strings.Contains(c.path, "/rewriteTo/") {
			gotRewrites++
		}
	}
	if gotRewrites != 2 {
		t.Errorf("rewrite attempts: got = %d, want = 2 (one merge collision, one retry)", gotRewrites)
	}
	del, ok := findCall(calls, http.MethodDelete, "/o/"+inProgressPrefix+key)
	if !ok {
		t.Fatal("in-progress delete call: got = none, want = one")
	}
	if got := del.query.Get("ifGenerationMatch"); got != strconv.FormatInt(gen, 10) {
		t.Errorf("delete ifGenerationMatch: got = %q, want = %q", got, strconv.FormatInt(gen, 10))
	}
}

// TestHeartbeatSurvivesLandedButTimedOutRefresh covers a lease refresh that
// times out client-side (per-attempt timeout) but LANDS server-side, bumping
// the metageneration while the owner's recorded value stays stale. The
// heartbeat's retry must still succeed: it pins only the generation, so a
// stale metageneration can never 412 against the owner's own write and cancel
// healthy work. No other actor touches the object in this scenario.
//
// The fake models real GCS: it evaluates the request's preconditions against
// server-side state and applies the update (bumping the metageneration)
// before the response is delayed past the per-attempt timeout.
func TestHeartbeatSurvivesLandedButTimedOutRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Generous intervals so the sequencing is deterministic under -race:
		// per-attempt timeout 60ms, server response delay 150ms, lease 600ms.
		origRefresh, origRetry := RefreshInterval, heartbeatRetryInterval
		RefreshInterval, heartbeatRetryInterval = 200*time.Millisecond, 60*time.Millisecond
		t.Cleanup(func() {
			RefreshInterval, heartbeatRetryInterval = origRefresh, origRetry
		})

		key := fmt.Sprintf("test-%d", rand.Int64())
		gen := rand.Int64N(1<<40) + 1

		var mu sync.Mutex
		metagen := int64(5)
		patches := 0
		f := &fakeGCS{}
		f.handler = func(call gcsCall) (int, string) {
			if call.method != http.MethodPatch {
				return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
			}
			mu.Lock()
			if g, _ := strconv.ParseInt(call.query.Get("ifGenerationMatch"), 10, 64); g != 0 && g != gen {
				mu.Unlock()
				return http.StatusPreconditionFailed, errorJSON(http.StatusPreconditionFailed)
			}
			if mg, _ := strconv.ParseInt(call.query.Get("ifMetagenerationMatch"), 10, 64); mg != 0 && mg != metagen {
				mu.Unlock()
				return http.StatusPreconditionFailed, errorJSON(http.StatusPreconditionFailed)
			}
			// Preconditions hold: the write LANDS.
			metagen++
			patches++
			n, mg := patches, metagen
			mu.Unlock()
			if n == 1 {
				// The first refresh lands server-side, but the response arrives
				// after the heartbeat's per-attempt timeout.
				time.Sleep(150 * time.Millisecond)
			}
			return http.StatusOK, objectJSON(inProgressPrefix+key, gen, mg)
		}
		oip := newTestKey(t, newTestClient(t, f), key, gen, 5)

		startHeartbeatForTest(t, oip)

		waitFor(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return patches >= 1
		}, "first (landed but slow) heartbeat update")

		// Give the heartbeat time to run its retry against the now-stale
		// recorded metageneration.
		time.Sleep(300 * time.Millisecond)

		if err := oip.Context().Err(); err != nil {
			t.Errorf("owner context after landed-but-timed-out refresh: got = %v, want = nil (a stale recorded metageneration must not cancel healthy work)", err)
		}
	})
}

// TestObservedRequeueRemovesAbandonedTwin covers an orphan requeue of an
// Enumerate-observed key that passes the freshness re-read, creates the
// queued twin, and THEN loses the pinned delete because the owner's refresh
// landed in between. The requeue is abandoned, and it must remove the twin it
// created (pinned to the twin's creation generation): a leaked twin would
// re-execute the key as soon as the still-live owner Completes.
// TestObservedRequeueLeavesTwinOnLostOwnership pins the at-least-once bias: when
// an observed requeue creates the queued twin but then loses the pinned
// in-progress delete (the owner refreshed its lease in between), the twin is
// LEFT in place, never deleted. A concurrent enqueue may have deduplicated into
// the twin without bumping its metageneration (dedups are deliberately cheap
// no-ops), so a pristine twin is indistinguishable from one now carrying a real
// queued event; deleting it could drop that event. A spurious re-execution once
// the live owner completes is the safe trade — receivers are idempotent.
func TestObservedRequeueLeavesTwinOnLostOwnership(t *testing.T) {
	key := fmt.Sprintf("test-%d", rand.Int64())
	gen, metagen := rand.Int64N(1<<40)+1, rand.Int64N(100)+2

	var mu sync.Mutex
	twinCreated, twinDeleted := false, false
	f := &fakeGCS{}
	f.handler = func(call gcsCall) (int, string) {
		switch {
		case call.method == http.MethodGet && strings.Contains(call.path, "/o/"+inProgressPrefix+key):
			// Freshness re-read: the lease looks exactly as observed.
			return http.StatusOK, objectJSON(inProgressPrefix+key, gen, metagen)
		case call.method == http.MethodPost && strings.Contains(call.path, "/rewriteTo/"):
			mu.Lock()
			twinCreated = true
			mu.Unlock()
			return http.StatusOK, rewriteJSON(queuedPrefix+key, rand.Int64N(1<<40)+1)
		case call.method == http.MethodDelete && strings.Contains(call.path, "/o/"+inProgressPrefix+key):
			// The owner's lease refresh landed between the freshness re-read
			// and this pinned delete: the metageneration no longer matches.
			return http.StatusPreconditionFailed, errorJSON(http.StatusPreconditionFailed)
		case call.method == http.MethodDelete && strings.Contains(call.path, "/o/"+queuedPrefix+key):
			mu.Lock()
			twinDeleted = true
			mu.Unlock()
			return http.StatusNoContent, ""
		}
		return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
	}
	oip := newObservedKey(newTestClient(t, f), key, gen, metagen)

	if err := oip.RequeueWithOptions(t.Context(), workqueue.Options{}); err != nil {
		t.Fatalf("RequeueWithOptions() = %v, want nil", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !twinCreated {
		t.Fatal("queued twin: got = not created, want = created (test scenario did not reach the copy)")
	}
	if twinDeleted {
		t.Error("requeue twin: got = deleted, want = left intact (deleting it could drop an enqueue that deduped into it; a duplicate re-run is the safe bias)")
	}
}

// rewriteMetadata unmarshals the object metadata from a recorded rewrite
// request body.
func rewriteMetadata(t *testing.T, call gcsCall) map[string]string {
	t.Helper()
	var obj struct {
		Metadata map[string]string `json:"metadata"`
	}
	if err := json.Unmarshal([]byte(call.body), &obj); err != nil {
		t.Fatalf("Unmarshal(%q) = %v", call.body, err)
	}
	return obj.Metadata
}

// copyAndDeleteHandler responds to the rewrite and delete calls Start,
// Requeue, and Deadletter make, and to Deadletter's read of the queued copy,
// which it reports absent.
func copyAndDeleteHandler(dst string, gen int64) func(call gcsCall) (int, string) {
	return func(call gcsCall) (int, string) {
		switch call.method {
		case "POST":
			return 200, rewriteJSON(dst, gen)
		case "DELETE":
			return 200, ""
		case "GET":
			if strings.Contains(call.path, "/o/"+queuedPrefix) {
				return 404, errorJSON(404)
			}
			return 500, errorJSON(500)
		default:
			return 500, errorJSON(500)
		}
	}
}

// TestStartStampsAWholeLease checks that a claim's first lease is rounded up
// to the second the metadata stores, as renewals are, so it is never shorter
// than three refresh intervals. Rounded down, a short interval's first stop
// point could land before the first renewal.
func TestStartStampsAWholeLease(t *testing.T) {
	f := &fakeGCS{handler: copyAndDeleteHandler("in-progress/test-key", 2)}
	qk := &queuedKey{
		client: newTestClient(t, f),
		attrs:  &keyAttrs{Name: queuedPrefix + "test-key"},
	}
	before := time.Now()
	owned, err := qk.Start(t.Context())
	if err != nil {
		t.Fatalf("Start() = %v", err)
	}
	// Stop the claim's heartbeat, which reads RefreshInterval, before a later
	// test changes it.
	oip := owned.(*inProgressKey)
	t.Cleanup(func() {
		oip.ownerCancel()
		<-oip.heartbeatStopped
	})
	rewrite, ok := findCall(f.recorded(), "POST", "rewriteTo")
	if !ok {
		t.Fatal("no rewrite call recorded")
	}
	stamped, err := time.Parse(time.RFC3339, rewriteMetadata(t, rewrite)[expirationMetadataKey])
	if err != nil {
		t.Fatalf("stamped expiry: %v", err)
	}
	if min := before.Add(3 * RefreshInterval); stamped.Before(min) {
		t.Errorf("stamped expiry %s is shorter than three refresh intervals from the claim (%s)", stamped.Format(time.RFC3339Nano), min.Format(time.RFC3339Nano))
	}
}

func TestStartRecordsOwner(t *testing.T) {
	tests := []struct {
		name      string
		owner     string
		metadata  map[string]string
		wantOwner string
		wantSet   bool
	}{{
		name:      "owner recorded on claim",
		owner:     "us-test1",
		wantOwner: "us-test1",
		wantSet:   true,
	}, {
		name:     "no owner configured strips stale owner",
		owner:    "",
		metadata: map[string]string{ownerMetadataKey: "stale"},
		wantSet:  false,
	}, {
		name:      "owner overwrites stale owner",
		owner:     "us-test2",
		metadata:  map[string]string{ownerMetadataKey: "stale"},
		wantOwner: "us-test2",
		wantSet:   true,
	}}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := &fakeGCS{handler: copyAndDeleteHandler("in-progress/test-key", 2)}
			client := newTestClient(t, f)

			qk := &queuedKey{
				client: client,
				attrs: &keyAttrs{
					Name:     queuedPrefix + "test-key",
					Metadata: test.metadata,
				},
				identity: test.owner,
			}
			if _, err := qk.Start(t.Context()); err != nil {
				t.Fatalf("Start() = %v", err)
			}

			rewrite, ok := findCall(f.recorded(), "POST", "rewriteTo")
			if !ok {
				t.Fatal("no rewrite call recorded")
			}
			md := rewriteMetadata(t, rewrite)
			got, set := md[ownerMetadataKey]
			if set != test.wantSet {
				t.Errorf("owner metadata set = %v, want %v (metadata: %v)", set, test.wantSet, md)
			}
			if set && got != test.wantOwner {
				t.Errorf("owner = %q, want %q", got, test.wantOwner)
			}
		})
	}
}

func TestStartReturnsCopyFailure(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		wantRace bool
	}{{
		name:     "destination exists: another dispatcher claimed the key",
		status:   http.StatusPreconditionFailed,
		wantRace: true,
	}, {
		name:     "source gone: the winner already removed the queued object",
		status:   http.StatusNotFound,
		wantRace: true,
	}, {
		name:     "server error is not a lost race",
		status:   http.StatusInternalServerError,
		wantRace: false,
	}}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := &fakeGCS{handler: func(call gcsCall) (int, string) {
				return test.status, errorJSON(test.status)
			}}
			queueName := fmt.Sprintf("start-copy-failure-%d", rand.Int64())
			qk := &queuedKey{
				client:    newTestClient(t, f),
				attrs:     &keyAttrs{Name: queuedPrefix + "test-key"},
				queueName: queueName,
			}

			oip, err := qk.Start(t.Context())
			if err == nil {
				t.Fatalf("Start() = %v, nil; want an error", oip)
			}
			if gerr, ok := errors.AsType[*googleapi.Error](err); !ok || gerr.Code != test.status {
				t.Errorf("Start() error: got = %v, want = a googleapi.Error with code %d", err, test.status)
			}
			if got := errors.Is(err, workqueue.ErrClaimLost); got != test.wantRace {
				t.Errorf("Start() error wraps ErrClaimLost: got = %t, want = %t", got, test.wantRace)
			}
			if _, ok := findCall(f.recorded(), http.MethodDelete, "/o/"); ok {
				t.Error("delete call: got = one, want = none (the queued object belongs to the winner)")
			}

			want := 0.0
			if test.wantRace {
				want = 1
			}
			if got := testutil.ToFloat64(mLostStartRaces.With(qk.baseLabels())); got != want {
				t.Errorf("lost start races: got = %v, want = %v", got, want)
			}
		})
	}
}

func TestRequeueClearsOwner(t *testing.T) {
	f := &fakeGCS{handler: copyAndDeleteHandler("queued/test-key", 2)}
	client := newTestClient(t, f)

	key := newTestKey(t, client, "test-key", 1, 1)
	key.attrs.Metadata[ownerMetadataKey] = "us-test1"

	if err := key.Requeue(t.Context()); err != nil {
		t.Fatalf("Requeue() = %v", err)
	}

	rewrite, ok := findCall(f.recorded(), "POST", "rewriteTo")
	if !ok {
		t.Fatal("no rewrite call recorded")
	}
	if md := rewriteMetadata(t, rewrite); md[ownerMetadataKey] != "" {
		t.Errorf("requeued object still carries owner: %v", md)
	}
}

func TestDeadletterClearsOwner(t *testing.T) {
	f := &fakeGCS{handler: copyAndDeleteHandler("dead-letter/test-key", 2)}
	client := newTestClient(t, f)

	key := newTestKey(t, client, "test-key", 1, 1)
	key.attrs.Metadata[ownerMetadataKey] = "us-test1"

	if err := key.Deadletter(t.Context()); err != nil {
		t.Fatalf("Deadletter() = %v", err)
	}

	rewrite, ok := findCall(f.recorded(), "POST", "rewriteTo")
	if !ok {
		t.Fatal("no rewrite call recorded")
	}
	if md := rewriteMetadata(t, rewrite); md[ownerMetadataKey] != "" {
		t.Errorf("dead-lettered object still carries owner: %v", md)
	}
}

// listJSON builds an object listing response from (name, owner) pairs, where
// an empty owner omits the metadata entirely.
func listJSON(objects ...[2]string) string {
	items := make([]string, 0, len(objects))
	for _, obj := range objects {
		md := ""
		if obj[1] != "" {
			md = fmt.Sprintf(`,"metadata":{%q:%q}`, ownerMetadataKey, obj[1])
		}
		items = append(items, fmt.Sprintf(`{"kind":"storage#object","bucket":"test-bucket","name":%q,"generation":"1","metageneration":"1"%s}`, obj[0], md))
	}
	return fmt.Sprintf(`{"kind":"storage#objects","items":[%s]}`, strings.Join(items, ","))
}

func TestEnumerateCountsInProgressByOwner(t *testing.T) {
	f := &fakeGCS{handler: func(call gcsCall) (int, string) {
		return 200, listJSON(
			[2]string{"in-progress/a", "us-a"},
			[2]string{"in-progress/b", "us-a"},
			[2]string{"in-progress/c", ""},
			[2]string{"queued/d", ""},
		)
	}}
	wq := NewWorkQueue(newTestClient(t, f), 10, WithName("owner-metric-test"))

	wip, _, _, err := wq.Enumerate(t.Context())
	if err != nil {
		t.Fatalf("Enumerate() = %v", err)
	}
	owners := map[string]string{}
	for _, key := range wip {
		owners[key.Name()] = key.Owner()
	}
	if diff := cmp.Diff(map[string]string{"a": "us-a", "b": "us-a", "c": ""}, owners); diff != "" {
		t.Errorf("in-progress owners (-want, +got):\n%s", diff)
	}

	ownerLabels := func(owner string) prometheus.Labels {
		return prometheus.Labels{
			"service_name":  baseServiceName,
			"revision_name": baseRevisionName,
			"queue_name":    "owner-metric-test",
			"owner":         owner,
		}
	}
	if got := testutil.ToFloat64(mInProgressKeysByOwner.With(ownerLabels("us-a"))); got != 2 {
		t.Errorf("in-progress by owner us-a = %v, want 2", got)
	}
	if got := testutil.ToFloat64(mInProgressKeysByOwner.With(ownerLabels("unknown"))); got != 1 {
		t.Errorf("in-progress by owner unknown = %v, want 1", got)
	}

	// A second enumeration without us-a keys drops its series entirely
	// (With below recreates it at zero) rather than freezing it at 2.
	f.mu.Lock()
	f.handler = func(call gcsCall) (int, string) {
		return 200, listJSON([2]string{"in-progress/c", ""})
	}
	f.mu.Unlock()

	if _, _, _, err := wq.Enumerate(t.Context()); err != nil {
		t.Fatalf("Enumerate() = %v", err)
	}
	if got := testutil.ToFloat64(mInProgressKeysByOwner.With(ownerLabels("us-a"))); got != 0 {
		t.Errorf("in-progress by owner us-a = %v, want 0 after us-a released its keys", got)
	}
	if got := testutil.ToFloat64(mInProgressKeysByOwner.With(ownerLabels("unknown"))); got != 1 {
		t.Errorf("in-progress by owner unknown = %v, want 1", got)
	}
}

func TestProtectedBackoffWithQueuedPush(t *testing.T) {
	for _, twin := range []bool{false, true} {
		t.Run(fmt.Sprint(twin), func(t *testing.T) {
			const name = "schedule"
			var mu sync.Mutex
			var metadata map[string]string
			if twin {
				metadata = map[string]string{notBeforeMetadataKey: noNotBefore, attemptsMetadataKey: "0"}
			}
			f := &fakeGCS{handler: func(call gcsCall) (int, string) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case call.method == http.MethodPost && strings.Contains(call.path, "/rewriteTo/"):
					if metadata != nil {
						return http.StatusPreconditionFailed, errorJSON(http.StatusPreconditionFailed)
					}
					var body struct {
						Metadata map[string]string `json:"metadata"`
					}
					if err := json.Unmarshal([]byte(call.body), &body); err != nil {
						return http.StatusBadRequest, errorJSON(http.StatusBadRequest)
					}
					metadata = body.Metadata
					return http.StatusOK, rewriteJSON(queuedPrefix+name, 2)
				case call.method == http.MethodPost:
					return http.StatusPreconditionFailed, errorJSON(http.StatusPreconditionFailed)
				case call.method == http.MethodPatch:
					var body struct {
						Metadata map[string]string `json:"metadata"`
					}
					if err := json.Unmarshal([]byte(call.body), &body); err != nil {
						return http.StatusBadRequest, errorJSON(http.StatusBadRequest)
					}
					metadata = body.Metadata
				case call.method == http.MethodDelete:
					return http.StatusNoContent, ""
				}
				raw, _ := json.Marshal(map[string]any{"name": queuedPrefix + name, "bucket": "test-bucket", "generation": "2", "metageneration": "1", "metadata": metadata})
				return http.StatusOK, string(raw)
			}}
			client := newTestClient(t, f)
			key := newTestKey(t, client, name, 1, 1)
			key.attrs.Metadata[attemptsMetadataKey] = "3"
			if err := key.RequeueWithOptions(t.Context(), workqueue.Options{BackoffDelay: 4 * time.Minute, NotBeforeFloor: true}); err != nil {
				t.Fatalf("RequeueWithOptions(schedule, protected 4m, twin=%t) returned %v, expected nil", twin, err)
			}
			mu.Lock()
			deadline := metadata[notBeforeMetadataKey]
			mu.Unlock()
			q := NewWorkQueue(client, 1)
			for _, delay := range []time.Duration{0, time.Minute, 10 * time.Minute} {
				if err := q.Queue(t.Context(), name, workqueue.Options{NotBefore: time.Now().Add(delay)}); err != nil {
					t.Fatalf("Queue(schedule, %v, twin=%t) returned %v, expected nil", delay, twin, err)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if metadata[attemptsMetadataKey] != "3" || metadata[notBeforeMetadataKey] != deadline || metadata[notBeforeFloorMetadataKey] != notBeforeFloorValue {
				t.Errorf("RequeueWithOptions then Queue(schedule, twin=%t) stored %v, expected attempts=3 and protected deadline=%s", twin, metadata, deadline)
			}
		})
	}
}

// TestStartTimesTheClaim claims a key whose copy takes a while, and reads the
// timing its context carries. The key's wait starts at its creation, or at
// its not-before if that is later.
func TestStartTimesTheClaim(t *testing.T) {
	for _, tc := range []struct {
		name      string
		notBefore time.Duration // after the creation, unless zero
		requeued  time.Duration // before the creation, unless zero
	}{
		{name: "queued to run at once"},
		{name: "queued with a not-before", notBefore: 4 * time.Second},
		{name: "requeued within a second", requeued: 250 * time.Millisecond},
		{name: "requeued with a not-before", requeued: 250 * time.Millisecond, notBefore: 4 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const copyTakes = 3 * time.Second
				// The fake clock starts on a whole second. A requeue's object is
				// created on a fraction of one.
				time.Sleep(tc.requeued)
				created := time.Now()
				metadata := map[string]string{}
				if tc.requeued > 0 {
					metadata[lastAttemptedKey] = strconv.FormatInt(created.Add(-tc.requeued).Unix(), 10)
				}
				if tc.notBefore > 0 {
					metadata[notBeforeMetadataKey] = created.Add(tc.notBefore).UTC().Format(time.RFC3339)
				}
				qk := &queuedKey{
					client: newTestClient(t, slowCopyGCS(copyTakes)),
					attrs:  &keyAttrs{Name: queuedPrefix + "test-key", Created: created, Metadata: metadata},
				}
				time.Sleep(10 * time.Second)
				claiming := time.Now()
				owned, err := qk.Start(t.Context())
				if err != nil {
					t.Fatalf("Start() = %v", err)
				}
				oip := owned.(*inProgressKey)
				defer func() {
					oip.ownerCancel()
					<-oip.heartbeatStopped
				}()
				got, ok := workqueue.ClaimTimingFromContext(owned.Context())
				if !ok {
					t.Fatal("the claimed key's context has no timing")
				}
				want := created
				if tc.notBefore > 0 {
					// A not-before is kept in whole seconds.
					want = created.Add(tc.notBefore).Truncate(time.Second)
				}
				if !got.Queued.Equal(want) {
					t.Errorf("queued: got = %v, want %v", got.Queued, want)
				}
				if !got.Claiming.Equal(claiming) {
					t.Errorf("claiming: got = %v, want %v", got.Claiming, claiming)
				}
				if took := got.Claimed.Sub(got.Claiming); took < copyTakes {
					t.Errorf("claim: got = %v, want at least the copy's %v", took, copyTakes)
				}
			})
		})
	}
	if _, ok := workqueue.ClaimTimingFromContext(t.Context()); ok {
		t.Error("ClaimTimingFromContext() without a claim: got a timing, want none")
	}
}
