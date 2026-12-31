/*
Copyright 2024 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package gcs

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"github.com/google/go-cmp/cmp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"chainguard.dev/driftlessaf/workqueue"
	"chainguard.dev/driftlessaf/workqueue/conformance"
)

func TestDeadLetterKey(t *testing.T) {
	key := &inProgressKey{
		attrs: &keyAttrs{
			Name: "in-progress/test-key",
		},
	}
	got := key.deadLetterKey()
	want := "dead-letter/test-key"
	if got != want {
		t.Errorf("deadLetterKey(): got = %q, want = %q", got, want)
	}
}

func TestEnumerateAttrSelectionMatchesKeyAttrs(t *testing.T) {
	typ := reflect.TypeFor[keyAttrs]()
	want := make([]string, 0, typ.NumField())
	for field := range typ.Fields() {
		// Only exported, non-embedded fields name a GCS object attribute.
		// SetAttrSelection rejects an unknown attribute name and fails every
		// Enumerate, so anything else on keyAttrs stays out of the selection.
		if !field.IsExported() || field.Anonymous {
			// An embedded *storage.ObjectAttrs reaches an unselected attribute
			// through a promoted field while the selection still looks complete.
			if field.Anonymous && field.Type == reflect.TypeFor[*storage.ObjectAttrs]() {
				t.Errorf("keyAttrs embeds *storage.ObjectAttrs, which reintroduces "+
					"unselected attributes as promoted fields: %v", field.Name)
			}
			continue
		}
		want = append(want, field.Name)
	}
	slices.Sort(want)

	got := slices.Clone(enumerateAttrSelection)
	slices.Sort(got)
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("enumerateAttrSelection does not match keyAttrs (-want +got):\n%s", diff)
	}
}

func TestWorkQueue(t *testing.T) {
	bucket, ok := os.LookupEnv("WORKQUEUE_GCS_TEST_BUCKET")
	if !ok {
		t.Skip("WORKQUEUE_GCS_TEST_BUCKET not set")
	}
	// Adjust this to a suitable period for testing things.
	// The conformance tests own adjusting MaximumBackoffPeriod.
	workqueue.BackoffPeriod = 10 * time.Second

	client, err := storage.NewClient(t.Context())
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}

	conformance.TestSemantics(t, func(u int) workqueue.Interface {
		return NewWorkQueue(client.Bucket(bucket), u)
	})

	conformance.TestConcurrency(t, func(u int) workqueue.Interface {
		return NewWorkQueue(client.Bucket(bucket), u)
	})

	conformance.TestOwner(t, func(identity string) workqueue.Interface {
		return NewWorkQueue(client.Bucket(bucket), 1, WithIdentity(identity))
	})

	conformance.TestDurability(t, func(u int) workqueue.Interface {
		return NewWorkQueue(client.Bucket(bucket), u)
	})

	conformance.TestMaxRetry(t, func(u int) workqueue.Interface {
		return NewWorkQueue(client.Bucket(bucket), u)
	})

	conformance.TestRefundAttempt(t, func(u int) workqueue.Interface {
		return NewWorkQueue(client.Bucket(bucket), u)
	})

	conformance.TestBackoffDelay(t, func(u int) workqueue.Interface {
		return NewWorkQueue(client.Bucket(bucket), u)
	})

	conformance.TestTenantFairness(t, func(limit int, tenant workqueue.TenantFunc) workqueue.Interface {
		return NewWorkQueue(client.Bucket(bucket), limit, WithTenant(tenant))
	})

	// A lease lasts three refresh intervals, rounded up to the second its
	// expiration is written with. The heartbeat's retry pacing stays at its
	// default, clamped to the refresh interval, so each refresh has time to
	// reach the bucket.
	origRefresh := RefreshInterval
	RefreshInterval = time.Second
	t.Cleanup(func() { RefreshInterval = origRefresh })
	conformance.TestLeases(t, 3*RefreshInterval, func(identity string) workqueue.Interface {
		return NewWorkQueue(client.Bucket(bucket), 5, WithIdentity(identity))
	})

	// Races between claims only show at volume, with each claimer on its own
	// client the way separate dispatchers are.
	size := conformance.ContentionOptions{Instances: 10, Keys: 2000}
	if testing.Short() {
		size = conformance.ContentionOptions{Instances: 4}
	}
	// Created here, as the ctor runs inside TestContention's subtest.
	clients := make(map[string]*storage.Client, size.Instances)
	for i := range size.Instances {
		c, err := storage.NewClient(t.Context())
		if err != nil {
			t.Fatalf("Failed to create client: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		clients[fmt.Sprintf("claimer-%d", i)] = c
	}
	conformance.TestContention(t, size, func(identity string) workqueue.Interface {
		return NewWorkQueue(clients[identity].Bucket(bucket), 100, WithIdentity(identity))
	})
}

// listedFields returns the object attributes named inside the items(...) group
// of a listing's fields mask, and whether the mask also requests the pagination
// token.
func listedFields(t *testing.T, mask string) ([]string, bool) {
	t.Helper()
	start := strings.Index(mask, "items(")
	end := strings.LastIndex(mask, ")")
	if start < 0 || end < start {
		t.Fatalf("fields mask %q has no items(...) group", mask)
	}
	fields := strings.Split(mask[start+len("items("):end], ",")
	slices.Sort(fields)
	return fields, strings.Contains(mask[:start], "nextPageToken")
}

func TestEnumerateListsOnlyNeededFields(t *testing.T) {
	f := &fakeGCS{
		handler: func(gcsCall) (int, string) {
			return http.StatusOK, `{"kind":"storage#objects","items":[]}`
		},
	}
	wq := NewWorkQueue(newTestClient(t, f), 10)

	if _, _, _, err := wq.Enumerate(t.Context()); err != nil {
		t.Fatalf("Enumerate() = %v", err)
	}

	call, ok := findCall(f.recorded(), http.MethodGet, "/b/test-bucket/o")
	if !ok {
		t.Fatalf("no object listing recorded, got calls = %v", f.recorded())
	}

	got, hasToken := listedFields(t, call.query.Get("fields"))
	// Without the pagination token a restricted listing would silently observe
	// only the first page, hiding queued work and orphaned leases.
	if !hasToken {
		t.Errorf("fields = %q, want it to request nextPageToken", call.query.Get("fields"))
	}

	// Exactly the attributes this package reads off a listed object. Anything
	// extra is transferred on every enumeration and never used.
	want := []string{"generation", "metadata", "metageneration", "name", "timeCreated"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("listed fields (-want +got):\n%s", diff)
	}
}

// The narrowed selection must still deliver Generation and Metageneration. They
// pin the preconditions on the keys Enumerate returns, and a zero makes
// RequeueWithOptions read a lease it cannot match and skip orphan recovery.
//
// The selection travels the real path: SetAttrSelection to fields mask to a
// response the fake projects the way GCS does. The values are distinctive so a
// plausible default cannot satisfy the assertions.
func TestEnumerateNarrowedListingCarriesPreconditionFields(t *testing.T) {
	const (
		wantGeneration     = int64(4271)
		wantMetageneration = int64(9)
	)
	f := &fakeGCS{
		handler: func(gcsCall) (int, string) {
			return http.StatusOK, fmt.Sprintf(
				`{"kind":"storage#objects","items":[`+
					`{"name":"queued/a","generation":"%d","metageneration":"%d",`+
					`"timeCreated":"2026-01-01T00:00:00Z"}]}`,
				wantGeneration, wantMetageneration)
		},
	}
	wq := NewWorkQueue(newTestClient(t, f), 10)

	_, qd, _, err := wq.Enumerate(t.Context())
	if err != nil {
		t.Fatalf("Enumerate() = %v", err)
	}
	if len(qd) != 1 {
		t.Fatalf("Enumerate() queued keys = %d, want 1", len(qd))
	}

	qk, ok := qd[0].(*queuedKey)
	if !ok {
		t.Fatalf("queued key type: got = %T, want = *queuedKey", qd[0])
	}
	if got := qk.attrs.Generation; got != wantGeneration {
		t.Errorf("Generation: got = %d, want = %d", got, wantGeneration)
	}
	if got := qk.attrs.Metageneration; got != wantMetageneration {
		t.Errorf("Metageneration: got = %d, want = %d", got, wantMetageneration)
	}
}

func TestEnumeratedObservedKeyRequeuePreservesPreconditions(t *testing.T) {
	const (
		key     = "orphan"
		gen     = int64(1234)
		metagen = int64(7)
	)
	expired := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)

	f := &fakeGCS{}
	f.handler = func(call gcsCall) (int, string) {
		switch {
		case call.method == http.MethodGet && strings.HasSuffix(call.path, "/b/test-bucket/o"):
			return http.StatusOK, fmt.Sprintf(`{"items":[{"name":%q,"generation":%q,"metageneration":%q,"timeCreated":%q,"metadata":{"lease-expiration":%q}}]}`,
				inProgressPrefix+key, strconv.FormatInt(gen, 10), strconv.FormatInt(metagen, 10), time.Now().Add(-2*time.Hour).UTC().Format(time.RFC3339), expired)
		case call.method == http.MethodGet && strings.Contains(call.path, "/o/"+inProgressPrefix+key):
			return http.StatusOK, objectJSON(inProgressPrefix+key, gen, metagen)
		case call.method == http.MethodPost && strings.Contains(call.path, "/rewriteTo/"):
			return http.StatusOK, rewriteJSON(queuedPrefix+key, 4321)
		case call.method == http.MethodDelete && strings.Contains(call.path, "/o/"+inProgressPrefix+key):
			return http.StatusNoContent, ""
		}
		return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
	}
	wq := NewWorkQueue(newTestClient(t, f), 10)

	wip, _, _, err := wq.Enumerate(t.Context())
	if err != nil {
		t.Fatalf("Enumerate() = %v", err)
	}
	if len(wip) != 1 {
		t.Fatalf("Enumerate() in-progress keys = %d, want 1", len(wip))
	}
	if !wip[0].IsOrphaned() {
		t.Fatal("Enumerate() key IsOrphaned() = false, want true")
	}
	if err := wip[0].Requeue(t.Context()); err != nil {
		t.Fatalf("Requeue() = %v", err)
	}

	calls := f.recorded()
	rewrite, ok := findCall(calls, http.MethodPost, "/rewriteTo/")
	if !ok {
		t.Fatal("Requeue() made no rewrite request")
	}
	if got := rewrite.query.Get("sourceGeneration"); got != strconv.FormatInt(gen, 10) {
		t.Errorf("rewrite sourceGeneration: got = %q, want = %d", got, gen)
	}
	del, ok := findCall(calls, http.MethodDelete, "/o/"+inProgressPrefix+key)
	if !ok {
		t.Fatal("Requeue() made no delete request")
	}
	if got := del.query.Get("ifGenerationMatch"); got != strconv.FormatInt(gen, 10) {
		t.Errorf("delete ifGenerationMatch: got = %q, want = %d", got, gen)
	}
	if got := del.query.Get("ifMetagenerationMatch"); got != strconv.FormatInt(metagen, 10) {
		t.Errorf("delete ifMetagenerationMatch: got = %q, want = %d", got, metagen)
	}
}

// TestEnumeratedObservedKeyDeadletterPreservesPreconditions mirrors the
// requeue test for the orphan sweep's other exit: dead-lettering an observed
// key copies from exactly the leased generation and deletes pinned to the
// generation and the observed metageneration.
func TestEnumeratedObservedKeyDeadletterPreservesPreconditions(t *testing.T) {
	const (
		key     = "orphan"
		gen     = int64(1234)
		metagen = int64(7)
	)
	expired := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)

	f := &fakeGCS{}
	f.handler = func(call gcsCall) (int, string) {
		switch {
		case call.method == http.MethodGet && strings.HasSuffix(call.path, "/b/test-bucket/o"):
			return http.StatusOK, fmt.Sprintf(`{"items":[{"name":%q,"generation":%q,"metageneration":%q,"timeCreated":%q,"metadata":{"lease-expiration":%q,"attempts":"268"}}]}`,
				inProgressPrefix+key, strconv.FormatInt(gen, 10), strconv.FormatInt(metagen, 10), time.Now().Add(-2*time.Hour).UTC().Format(time.RFC3339), expired)
		case call.method == http.MethodGet && strings.Contains(call.path, "/o/"+queuedPrefix+key):
			// No copy was queued during the attempt.
			return http.StatusNotFound, errorJSON(http.StatusNotFound)
		case call.method == http.MethodGet && strings.Contains(call.path, "/o/"+inProgressPrefix+key):
			return http.StatusOK, objectJSON(inProgressPrefix+key, gen, metagen)
		case call.method == http.MethodPost && strings.Contains(call.path, "/rewriteTo/"):
			return http.StatusOK, rewriteJSON(deadLetterPrefix+key, 4321)
		case call.method == http.MethodDelete && strings.Contains(call.path, "/o/"+inProgressPrefix+key):
			return http.StatusNoContent, ""
		}
		return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
	}
	wq := NewWorkQueue(newTestClient(t, f), 10)

	wip, _, _, err := wq.Enumerate(t.Context())
	if err != nil {
		t.Fatalf("Enumerate() = %v", err)
	}
	if len(wip) != 1 || !wip[0].IsOrphaned() {
		t.Fatalf("Enumerate() = %d in-progress keys, want one orphan", len(wip))
	}
	observed, ok := wip[0].(*inProgressKey)
	if !ok {
		t.Fatalf("Enumerate() key type = %T, want *inProgressKey", wip[0])
	}
	if got := observed.GetAttempts(); got != 268 {
		t.Fatalf("GetAttempts() = %d, want 268", got)
	}
	if err := observed.Deadletter(t.Context()); err != nil {
		t.Fatalf("Deadletter() = %v", err)
	}

	calls := f.recorded()
	rewrite, ok := findCall(calls, http.MethodPost, "/rewriteTo/")
	if !ok {
		t.Fatal("Deadletter() made no rewrite request")
	}
	if !strings.Contains(rewrite.path, "dead-letter") {
		t.Errorf("rewrite destination path %q is not under the dead-letter prefix", rewrite.path)
	}
	if got := rewrite.query.Get("sourceGeneration"); got != strconv.FormatInt(gen, 10) {
		t.Errorf("rewrite sourceGeneration: got = %q, want = %d", got, gen)
	}
	del, ok := findCall(calls, http.MethodDelete, "/o/"+inProgressPrefix+key)
	if !ok {
		t.Fatal("Deadletter() made no delete request")
	}
	if got := del.query.Get("ifGenerationMatch"); got != strconv.FormatInt(gen, 10) {
		t.Errorf("delete ifGenerationMatch: got = %q, want = %d", got, gen)
	}
	if got := del.query.Get("ifMetagenerationMatch"); got != strconv.FormatInt(metagen, 10) {
		t.Errorf("delete ifMetagenerationMatch: got = %q, want = %d", got, metagen)
	}
}

// TestEnumeratedObservedKeyDeadletterSkipsRefreshedLease: an owner that
// refreshed the lease after the listing (metageneration moved) keeps its key;
// the sweep's dead-letter neither copies nor deletes.
func TestEnumeratedObservedKeyDeadletterSkipsRefreshedLease(t *testing.T) {
	const (
		key     = "orphan"
		gen     = int64(1234)
		metagen = int64(7)
	)
	expired := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)

	f := &fakeGCS{}
	f.handler = func(call gcsCall) (int, string) {
		switch {
		case call.method == http.MethodGet && strings.HasSuffix(call.path, "/b/test-bucket/o"):
			return http.StatusOK, fmt.Sprintf(`{"items":[{"name":%q,"generation":%q,"metageneration":%q,"timeCreated":%q,"metadata":{"lease-expiration":%q,"attempts":"9"}}]}`,
				inProgressPrefix+key, strconv.FormatInt(gen, 10), strconv.FormatInt(metagen, 10), time.Now().Add(-2*time.Hour).UTC().Format(time.RFC3339), expired)
		case call.method == http.MethodGet && strings.Contains(call.path, "/o/"+inProgressPrefix+key):
			return http.StatusOK, objectJSON(inProgressPrefix+key, gen, metagen+1)
		}
		return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
	}
	wq := NewWorkQueue(newTestClient(t, f), 10)

	wip, _, _, err := wq.Enumerate(t.Context())
	if err != nil {
		t.Fatalf("Enumerate() = %v", err)
	}
	if len(wip) != 1 {
		t.Fatalf("Enumerate() = %d in-progress keys, want 1", len(wip))
	}
	if err := wip[0].(*inProgressKey).Deadletter(t.Context()); !errors.Is(err, workqueue.ErrDeadletterSkipped) {
		t.Fatalf("Deadletter() = %v, want ErrDeadletterSkipped", err)
	}
	calls := f.recorded()
	if _, ok := findCall(calls, http.MethodPost, "/rewriteTo/"); ok {
		t.Error("Deadletter() copied a key whose lease was refreshed after observation")
	}
	if _, ok := findCall(calls, http.MethodDelete, "/o/"+inProgressPrefix+key); ok {
		t.Error("Deadletter() deleted a key whose lease was refreshed after observation")
	}
}

func TestEnumerateWithCapacitySkipsBacklogWhenFull(t *testing.T) {
	const (
		active     = "in-progress/active"
		queued     = "queued/queued"
		deadObject = "dead-letter/dead"
	)
	f := &fakeGCS{
		handler: func(call gcsCall) (int, string) {
			switch call.query.Get("prefix") {
			case inProgressPrefix:
				return http.StatusOK, fmt.Sprintf(
					`{"items":[{"name":%q,"generation":"1","metageneration":"1",`+
						`"timeCreated":"2026-01-01T00:00:00Z","metadata":{"lease-expiration":%q}}]}`,
					active, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
			case queuedPrefix:
				return http.StatusOK, listPageJSON("", queued)
			case deadLetterPrefix:
				return http.StatusOK, listPageJSON("", deadObject)
			default:
				return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
			}
		},
	}
	wq := NewWorkQueue(newTestClient(t, f), 1)
	bounded, ok := wq.(workqueue.CapacityAware)
	if !ok {
		t.Fatal("GCS workqueue does not implement CapacityAware")
	}

	wip, next, dead, err := bounded.EnumerateWithCapacity(t.Context(), 1)
	if err != nil {
		t.Fatalf("EnumerateWithCapacity() = %v", err)
	}
	if len(wip) != 1 {
		t.Fatalf("in-progress keys = %d, want 1", len(wip))
	}
	if len(next) != 0 || len(dead) != 1 || dead[0].Name() != "dead" {
		t.Fatalf("full queue returned backlog: queued=%d dead=%v", len(next), dead)
	}

	for _, call := range f.recorded() {
		if got := call.query.Get("prefix"); got == "" {
			t.Errorf("full enumeration made an unscoped listing: %v", call.query)
		}
	}
}

func TestEnumerateWithCapacityRefreshesBoundedBacklogMetrics(t *testing.T) {
	const queueName = "capacity-metrics-test"
	full := false
	f := &fakeGCS{
		handler: func(call gcsCall) (int, string) {
			switch call.query.Get("prefix") {
			case inProgressPrefix:
				if !full {
					return http.StatusOK, listPageJSON("")
				}
				return http.StatusOK, fmt.Sprintf(
					`{"items":[{"name":"in-progress/active","generation":"1","metageneration":"1",`+
						`"timeCreated":"2026-01-01T00:00:00Z","metadata":{"lease-expiration":%q}}]}`,
					time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
			case queuedPrefix:
				if full {
					return http.StatusOK, listPageJSON("", "queued/a", "queued/b", "queued/c")
				}
				return http.StatusOK, fmt.Sprintf(
					`{"items":[`+
						`{"name":"queued/a","generation":"1","metageneration":"1","timeCreated":"2026-01-01T00:00:00Z"},`+
						`{"name":"queued/b","generation":"1","metageneration":"1","timeCreated":"2026-01-01T00:00:00Z"},`+
						`{"name":"queued/later","generation":"1","metageneration":"1","timeCreated":"2026-01-01T00:00:00Z",`+
						`"metadata":{"not-before":%q}}]}`,
					time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
			case deadLetterPrefix:
				if full {
					return http.StatusOK, listPageJSON("", "dead-letter/a", "dead-letter/b")
				}
				return http.StatusOK, listPageJSON("", "dead-letter/a")
			default:
				return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
			}
		},
	}
	wq := NewWorkQueue(newTestClient(t, f), 1, WithName(queueName))
	bounded := wq.(workqueue.CapacityAware)

	if _, _, _, err := bounded.EnumerateWithCapacity(t.Context(), 1); err != nil {
		t.Fatalf("open-slot EnumerateWithCapacity() = %v", err)
	}
	labels := prometheus.Labels{
		"service_name":  baseServiceName,
		"revision_name": baseRevisionName,
		"queue_name":    queueName,
	}
	if got := testutil.ToFloat64(mQueuedKeys.With(labels)); got != 2 {
		t.Fatalf("queued keys after open-slot enumeration = %v, want 2", got)
	}
	if got := testutil.ToFloat64(mDeadLetteredKeys.With(labels)); got != 1 {
		t.Fatalf("dead-lettered keys after open-slot enumeration = %v, want 1", got)
	}

	full = true
	if _, _, _, err := bounded.EnumerateWithCapacity(t.Context(), 1); err != nil {
		t.Fatalf("full EnumerateWithCapacity() = %v", err)
	}
	// The exact queued count is intentionally last-known at capacity; the
	// bounded gauge is refreshed instead and reports at least one queued key.
	if got := testutil.ToFloat64(mQueuedKeys.With(labels)); got != 2 {
		t.Errorf("queued keys at capacity = %v, want last-known 2", got)
	}
	if got := testutil.ToFloat64(mQueuedKeysLowerBound.With(labels)); got != 1 {
		t.Errorf("queued keys lower bound at capacity = %v, want 1", got)
	}
	if got := testutil.ToFloat64(mDeadLetteredKeys.With(labels)); got != 2 {
		t.Errorf("dead-lettered keys at capacity = %v, want refreshed 2", got)
	}

	full = false
	if _, _, _, err := bounded.EnumerateWithCapacity(t.Context(), 1); err != nil {
		t.Fatalf("open-slot re-enumeration = %v", err)
	}
	if got := testutil.ToFloat64(mQueuedKeysLowerBound.With(labels)); got != 3 {
		t.Errorf("queued keys lower bound after capacity opens = %v, want exact 3", got)
	}
}

func TestEnumerateWithCapacityReadsBacklogAfterOrphanReleasesCapacity(t *testing.T) {
	const (
		orphan = "in-progress/orphan"
		queued = "queued/reclaimable"
		dead   = "dead-letter/old"
	)
	f := &fakeGCS{
		handler: func(call gcsCall) (int, string) {
			switch call.query.Get("prefix") {
			case inProgressPrefix:
				return http.StatusOK, fmt.Sprintf(
					`{"items":[{"name":%q,"generation":"1","metageneration":"1",`+
						`"timeCreated":"2026-01-01T00:00:00Z","metadata":{"lease-expiration":%q}}]}`,
					orphan, time.Now().Add(-time.Hour).UTC().Format(time.RFC3339))
			case queuedPrefix:
				return http.StatusOK, listPageJSON("", queued)
			case deadLetterPrefix:
				return http.StatusOK, listPageJSON("", dead)
			default:
				return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
			}
		},
	}
	wq := NewWorkQueue(newTestClient(t, f), 1)
	bounded := wq.(workqueue.CapacityAware)

	wip, next, deadKeys, err := bounded.EnumerateWithCapacity(t.Context(), 1)
	if err != nil {
		t.Fatalf("EnumerateWithCapacity() = %v", err)
	}
	if len(wip) != 1 || !wip[0].IsOrphaned() {
		t.Fatalf("in-progress keys = %v, want one orphan", wip)
	}
	if len(next) != 1 || next[0].Name() != "reclaimable" {
		t.Fatalf("queued keys = %v, want [reclaimable]", next)
	}
	if len(deadKeys) != 1 || deadKeys[0].Name() != "old" {
		t.Fatalf("dead-lettered keys = %v, want [old]", deadKeys)
	}

	seen := make(map[string]struct{}, 3)
	for _, call := range f.recorded() {
		seen[call.query.Get("prefix")] = struct{}{}
	}
	for _, prefix := range []string{inProgressPrefix, queuedPrefix, deadLetterPrefix} {
		if _, ok := seen[prefix]; !ok {
			t.Errorf("orphan recovery did not list prefix %q", prefix)
		}
	}
}

func TestEnumerateWithCapacityCountsBoundedReadErrors(t *testing.T) {
	const queueName = "capacity-error-metrics-test"
	f := &fakeGCS{
		handler: func(call gcsCall) (int, string) {
			switch call.query.Get("prefix") {
			case inProgressPrefix:
				return http.StatusOK, fmt.Sprintf(
					`{"items":[{"name":"in-progress/active","generation":"1","metageneration":"1",`+
						`"timeCreated":"2026-01-01T00:00:00Z","metadata":{"lease-expiration":%q}}]}`,
					time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
			case queuedPrefix, deadLetterPrefix:
				return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
			default:
				return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
			}
		},
	}
	wq := NewWorkQueue(newTestClient(t, f), 1, WithName(queueName))
	bounded := wq.(workqueue.CapacityAware)
	labels := func(operation string) prometheus.Labels {
		return prometheus.Labels{
			"service_name":  baseServiceName,
			"revision_name": baseRevisionName,
			"queue_name":    queueName,
			"operation":     operation,
		}
	}
	deadBefore := testutil.ToFloat64(mCapacityAwareEnumerationErrors.With(labels("dead-letter")))
	depthBefore := testutil.ToFloat64(mCapacityAwareEnumerationErrors.With(labels("queued-depth")))

	if _, _, _, err := bounded.EnumerateWithCapacity(t.Context(), 1); err != nil {
		t.Fatalf("EnumerateWithCapacity() = %v, want bounded reads to be best effort", err)
	}
	if got := testutil.ToFloat64(mCapacityAwareEnumerationErrors.With(labels("dead-letter"))); got != deadBefore+1 {
		t.Errorf("dead-letter bounded read errors = %v, want %v", got, deadBefore+1)
	}
	if got := testutil.ToFloat64(mCapacityAwareEnumerationErrors.With(labels("queued-depth"))); got != depthBefore+1 {
		t.Errorf("queued-depth bounded read errors = %v, want %v", got, depthBefore+1)
	}
}

func TestEnumerateWithCapacityReadsBacklogWhenSlotIsOpen(t *testing.T) {
	f := &fakeGCS{
		handler: func(call gcsCall) (int, string) {
			switch call.query.Get("prefix") {
			case inProgressPrefix:
				return http.StatusOK, listPageJSON("")
			case queuedPrefix:
				return http.StatusOK, fmt.Sprintf(
					`{"items":[{"name":"queued/next","generation":"1","metageneration":"1",` +
						`"timeCreated":"2026-01-01T00:00:00Z","metadata":{"priority":"00000001"}}]}`)
			case deadLetterPrefix:
				return http.StatusOK, listPageJSON("", "dead-letter/old")
			default:
				return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
			}
		},
	}
	wq := NewWorkQueue(newTestClient(t, f), 1)
	bounded := wq.(workqueue.CapacityAware)
	_, next, dead, err := bounded.EnumerateWithCapacity(t.Context(), 1)
	if err != nil {
		t.Fatalf("EnumerateWithCapacity() = %v", err)
	}
	if len(next) != 1 || next[0].Name() != "next" {
		t.Fatalf("queued keys = %v, want [next]", next)
	}
	if len(dead) != 1 || dead[0].Name() != "old" {
		t.Fatalf("dead-lettered keys = %v, want [old]", dead)
	}

	seen := make(map[string]struct{}, 3)
	for _, call := range f.recorded() {
		seen[call.query.Get("prefix")] = struct{}{}
	}
	for _, prefix := range []string{inProgressPrefix, queuedPrefix, deadLetterPrefix} {
		if _, ok := seen[prefix]; !ok {
			t.Errorf("open-slot enumeration did not list prefix %q", prefix)
		}
	}
}

// TestObservedKeyMalformedAttemptsReturnsZero: a key observed via Enumerate
// has no owner context; a malformed attempts value must log and read as 0
// rather than dereference a nil context.
func TestObservedKeyMalformedAttemptsReturnsZero(t *testing.T) {
	observed := newObservedKey(newTestClient(t, &fakeGCS{}), "orphan", 1234, 7)
	observed.attrs.Metadata[attemptsMetadataKey] = "abc"

	if got := observed.GetAttempts(); got != 0 {
		t.Errorf("GetAttempts() = %d, want 0", got)
	}
}

// TestEnumeratedObservedKeyMalformedAttemptsRequeues: the orphan sweep reads
// attempts on every orphan it lists, so a malformed value must still let the
// key be requeued.
func TestEnumeratedObservedKeyMalformedAttemptsRequeues(t *testing.T) {
	const (
		key     = "orphan"
		gen     = int64(1234)
		metagen = int64(7)
	)
	expired := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)

	f := &fakeGCS{}
	f.handler = func(call gcsCall) (int, string) {
		switch {
		case call.method == http.MethodGet && strings.HasSuffix(call.path, "/b/test-bucket/o"):
			return http.StatusOK, fmt.Sprintf(`{"items":[{"name":%q,"generation":%q,"metageneration":%q,"timeCreated":%q,"metadata":{"lease-expiration":%q,"attempts":"abc"}}]}`,
				inProgressPrefix+key, strconv.FormatInt(gen, 10), strconv.FormatInt(metagen, 10), time.Now().Add(-2*time.Hour).UTC().Format(time.RFC3339), expired)
		case call.method == http.MethodGet && strings.Contains(call.path, "/o/"+inProgressPrefix+key):
			return http.StatusOK, objectJSON(inProgressPrefix+key, gen, metagen)
		case call.method == http.MethodPost && strings.Contains(call.path, "/rewriteTo/"):
			return http.StatusOK, rewriteJSON(queuedPrefix+key, 4321)
		case call.method == http.MethodDelete && strings.Contains(call.path, "/o/"+inProgressPrefix+key):
			return http.StatusNoContent, ""
		}
		return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
	}
	wq := NewWorkQueue(newTestClient(t, f), 10)

	wip, _, _, err := wq.Enumerate(t.Context())
	if err != nil {
		t.Fatalf("Enumerate() = %v", err)
	}
	if len(wip) != 1 || !wip[0].IsOrphaned() {
		t.Fatalf("Enumerate() = %d in-progress keys, want one orphan", len(wip))
	}
	observed, ok := wip[0].(*inProgressKey)
	if !ok {
		t.Fatalf("Enumerate() key type = %T, want *inProgressKey", wip[0])
	}
	if got := observed.GetAttempts(); got != 0 {
		t.Errorf("GetAttempts() = %d, want 0", got)
	}
	if err := observed.Requeue(t.Context()); err != nil {
		t.Fatalf("Requeue() = %v", err)
	}

	calls := f.recorded()
	rewrite, ok := findCall(calls, http.MethodPost, "/rewriteTo/")
	if !ok {
		t.Fatal("Requeue() made no rewrite request")
	}
	if !strings.Contains(rewrite.path, queuedPrefix) {
		t.Errorf("rewrite destination path %q is not under the queued prefix", rewrite.path)
	}
	if _, ok := findCall(calls, http.MethodDelete, "/o/"+inProgressPrefix+key); !ok {
		t.Error("Requeue() made no delete request")
	}
}

func TestEnumerateWithOwnerCapacitySkipsBacklogWhenOwnerIsFull(t *testing.T) {
	const (
		self  = "us-east4"
		other = "us-west1"
	)
	inProgress := func(owners ...string) string {
		items := make([]string, 0, len(owners))
		for i, owner := range owners {
			items = append(items, fmt.Sprintf(
				`{"name":"in-progress/key-%d","generation":"1","metageneration":"1",`+
					`"timeCreated":"2026-01-01T00:00:00Z","metadata":{"lease-expiration":%q,%q:%q}}`,
				i, time.Now().Add(time.Hour).UTC().Format(time.RFC3339), ownerMetadataKey, owner))
		}
		return `{"items":[` + strings.Join(items, ",") + `]}`
	}
	for _, tc := range []struct {
		name       string
		owners     []string
		wantListed bool
	}{
		{name: "owner at its cap", owners: []string{self, self, other}, wantListed: false},
		{name: "owner below its cap", owners: []string{self, other, other}, wantListed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeGCS{
				handler: func(call gcsCall) (int, string) {
					switch call.query.Get("prefix") {
					case inProgressPrefix:
						return http.StatusOK, inProgress(tc.owners...)
					case queuedPrefix:
						return http.StatusOK, listPageJSON("", "queued/waiting")
					case deadLetterPrefix:
						return http.StatusOK, listPageJSON("")
					default:
						return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
					}
				},
			}
			wq := NewWorkQueue(newTestClient(t, f), 10, WithIdentity(self))
			owned, ok := wq.(workqueue.OwnerCapacityAware)
			if !ok {
				t.Fatal("GCS workqueue does not implement OwnerCapacityAware")
			}
			// Total capacity is free; only the owner's share decides.
			wip, next, _, err := owned.EnumerateWithOwnerCapacity(t.Context(), 10, 2)
			if err != nil {
				t.Fatalf("EnumerateWithOwnerCapacity() = %v", err)
			}
			if len(wip) != len(tc.owners) {
				t.Fatalf("in-progress keys = %d, want %d", len(wip), len(tc.owners))
			}
			if got := len(next) > 0; got != tc.wantListed {
				t.Errorf("returned queued keys = %v, want %v", got, tc.wantListed)
			}
			listedFull := false
			for _, call := range f.recorded() {
				if call.query.Get("prefix") == queuedPrefix && call.query.Get("maxResults") != "10" {
					listedFull = true
				}
			}
			if listedFull != tc.wantListed {
				t.Errorf("full queued listing made = %v, want %v", listedFull, tc.wantListed)
			}
		})
	}
}

// TestGetReturnsReadErrors answers each of Get's object reads with the given
// statuses, in progress, queued and dead-lettered in turn. Get must report
// NotFound only when every object is missing, and return any other read
// error, with the code the storage client gives it, rather than read it as
// an absent key.
func TestGetReturnsReadErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		// codes answers the reads of in-progress/, queued/ and dead-letter/.
		codes      map[string]int
		wantStatus workqueue.KeyState_Status
		wantCode   codes.Code
		wantErr    bool
	}{
		{name: "queued", codes: map[string]int{inProgressPrefix: http.StatusNotFound, queuedPrefix: http.StatusOK}, wantStatus: workqueue.KeyState_QUEUED},
		{name: "absent", codes: map[string]int{inProgressPrefix: http.StatusNotFound, queuedPrefix: http.StatusNotFound, deadLetterPrefix: http.StatusNotFound}, wantCode: codes.NotFound, wantErr: true},
		{name: "in-progress read fails", codes: map[string]int{inProgressPrefix: http.StatusInternalServerError}, wantCode: codes.Internal, wantErr: true},
		{name: "queued read forbidden", codes: map[string]int{inProgressPrefix: http.StatusNotFound, queuedPrefix: http.StatusForbidden}, wantCode: codes.PermissionDenied, wantErr: true},
		{name: "dead-letter read fails", codes: map[string]int{inProgressPrefix: http.StatusNotFound, queuedPrefix: http.StatusNotFound, deadLetterPrefix: http.StatusServiceUnavailable}, wantCode: codes.Unavailable, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeGCS{handler: func(c gcsCall) (int, string) {
				for prefix, code := range tc.codes {
					if strings.HasSuffix(c.path, "/o/"+prefix+"k") {
						if code != http.StatusOK {
							return code, errorJSON(code)
						}
						return code, objectJSON(prefix+"k", 1, 1)
					}
				}
				t.Errorf("unexpected call %s %s", c.method, c.path)
				return http.StatusInternalServerError, errorJSON(http.StatusInternalServerError)
			}}
			wq := NewWorkQueue(newTestClient(t, f), 1)

			state, err := wq.Get(t.Context(), "k")
			if (err != nil) != tc.wantErr {
				t.Fatalf("Get() = %v, %v, want an error: %v", state, err, tc.wantErr)
			}
			if err != nil {
				if got := status.Code(err); got != tc.wantCode {
					t.Errorf("Get() error code: got = %v, want = %v (%v)", got, tc.wantCode, err)
				}
				return
			}
			if got := state.GetStatus(); got != tc.wantStatus {
				t.Errorf("Get() status: got = %v, want = %v", got, tc.wantStatus)
			}
		})
	}
}

// TestEnumerateKeysOffersOnlyTheNamedDueKeys asks for a queued key, one not
// due yet, one that is gone and one already in progress. Only the first may be
// offered, every in-progress key must be returned, and queued/ and
// dead-letter/ must not be listed.
func TestEnumerateKeysOffersOnlyTheNamedDueKeys(t *testing.T) {
	object := func(name, metadata string) string {
		return fmt.Sprintf(`{"name":%q,"generation":"1","metageneration":"1","timeCreated":"2026-01-01T00:00:00Z","metadata":{%s}}`, name, metadata)
	}
	notBefore := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	f := &fakeGCS{handler: func(call gcsCall) (int, string) {
		if call.query.Has("prefix") {
			if got := call.query.Get("prefix"); got != inProgressPrefix {
				t.Errorf("listed prefix: got = %q, want only %q", got, inProgressPrefix)
			}
			return http.StatusOK, listPageJSON("", "in-progress/running", "in-progress/other")
		}
		switch {
		case strings.HasSuffix(call.path, "/queued/org/due"):
			return http.StatusOK, object("queued/org/due", `"priority":"00000001"`)
		case strings.HasSuffix(call.path, "/queued/later"):
			return http.StatusOK, object("queued/later", fmt.Sprintf(`"priority":"00000001","not-before":%q`, notBefore))
		default:
			return http.StatusNotFound, errorJSON(http.StatusNotFound)
		}
	}}
	q := NewWorkQueue(newTestClient(t, f), 5).(*wq)
	timed := func() uint64 {
		var m dto.Metric
		if err := mEnumerateLatency.With(q.baseLabels()).(prometheus.Metric).Write(&m); err != nil {
			t.Fatal(err)
		}
		return m.GetHistogram().GetSampleCount()
	}
	before := timed()
	wip, next, err := q.EnumerateKeys(t.Context(), []string{"org/due", "later", "gone", "running"})
	if err != nil {
		t.Fatalf("EnumerateKeys() = %v", err)
	}
	if got := timed() - before; got != 1 {
		t.Errorf("latency samples: got = %d, want = 1", got)
	}
	names := make([]string, 0, len(next))
	for _, k := range next {
		names = append(names, k.Name())
	}
	if diff := cmp.Diff([]string{"org/due"}, names); diff != "" {
		t.Errorf("queued keys (-want, +got):\n%s", diff)
	}
	names = names[:0]
	for _, k := range wip {
		names = append(names, k.Name())
	}
	slices.Sort(names)
	if diff := cmp.Diff([]string{"other", "running"}, names); diff != "" {
		t.Errorf("in-progress keys (-want, +got):\n%s", diff)
	}
}

// TestEnumerateKeysReturnsAtMostTheLimit names more due keys than the queue's
// limit. The first by the queue's order must be returned, in that order, and no
// more than the limit read at once.
func TestEnumerateKeysReturnsAtMostTheLimit(t *testing.T) {
	const limit = 2
	priorities := map[string]string{"low": "00000001", "high": "00000003", "middle": "00000002", "lowest": "00000000"}
	var reading, most atomic.Int64
	f := &fakeGCS{handler: func(call gcsCall) (int, string) {
		if call.query.Has("prefix") {
			return http.StatusOK, listPageJSON("")
		}
		n := reading.Add(1)
		defer reading.Add(-1)
		for old := most.Load(); n > old && !most.CompareAndSwap(old, n); old = most.Load() {
		}
		// Time for a read beyond the limit to arrive.
		time.Sleep(20 * time.Millisecond)
		_, key, _ := strings.Cut(call.path, "/queued/")
		return http.StatusOK, fmt.Sprintf(`{"name":"queued/%s","generation":"1","metageneration":"1","timeCreated":"2026-01-01T00:00:00Z","metadata":{"priority":%q}}`, key, priorities[key])
	}}
	_, next, err := NewWorkQueue(newTestClient(t, f), limit).(workqueue.KeyEnumerator).
		EnumerateKeys(t.Context(), slices.Collect(maps.Keys(priorities)))
	if err != nil {
		t.Fatalf("EnumerateKeys() = %v", err)
	}
	names := make([]string, 0, len(next))
	for _, k := range next {
		names = append(names, k.Name())
	}
	if diff := cmp.Diff([]string{"high", "middle"}, names); diff != "" {
		t.Errorf("queued keys (-want, +got):\n%s", diff)
	}
	if got := most.Load(); got > limit {
		t.Errorf("reads at once: got = %d, want at most %d", got, limit)
	}
}

// TestEnumerateKeysReadsItsKeysAtOnce holds every key's answer until each
// key's read has arrived, so it finishes only if they overlap.
func TestEnumerateKeysReadsItsKeysAtOnce(t *testing.T) {
	const calls = 2
	var arrived atomic.Int64
	all := make(chan struct{})
	f := &fakeGCS{handler: func(call gcsCall) (int, string) {
		if call.query.Has("prefix") {
			return http.StatusOK, listPageJSON("")
		}
		if arrived.Add(1) == calls {
			close(all)
		}
		select {
		case <-all:
		case <-t.Context().Done():
		case <-time.After(10 * time.Second):
			t.Error("a read waited for another to finish")
		}
		return http.StatusNotFound, errorJSON(http.StatusNotFound)
	}}
	if _, _, err := NewWorkQueue(newTestClient(t, f), 5).(workqueue.KeyEnumerator).EnumerateKeys(t.Context(), []string{"a", "b"}); err != nil {
		t.Fatalf("EnumerateKeys() = %v", err)
	}
}

// TestEnumerateKeysSeesTheDelayOfARequeue has a running attempt requeue its key
// with a delay while the key's lease is listed. The queued object from before
// the requeue is due, so the key would be offered at once if it had been read
// before the listing was answered.
func TestEnumerateKeysSeesTheDelayOfARequeue(t *testing.T) {
	delayed := time.Now().UTC().Add(20 * time.Minute).Format(time.RFC3339)
	var requeued atomic.Bool
	f := &fakeGCS{handler: func(call gcsCall) (int, string) {
		if call.query.Has("prefix") {
			// Time for a read of the key that does not wait for this answer.
			time.Sleep(50 * time.Millisecond)
			requeued.Store(true)
			return http.StatusOK, listPageJSON("")
		}
		metadata := `"priority":"00000001"`
		if requeued.Load() {
			metadata += fmt.Sprintf(`,"not-before":%q`, delayed)
		}
		return http.StatusOK, fmt.Sprintf(`{"name":"queued/a","generation":"1","metageneration":"1","timeCreated":"2026-01-01T00:00:00Z","metadata":{%s}}`, metadata)
	}}
	_, next, err := NewWorkQueue(newTestClient(t, f), 5).(workqueue.KeyEnumerator).EnumerateKeys(t.Context(), []string{"a"})
	if err != nil {
		t.Fatalf("EnumerateKeys() = %v", err)
	}
	if len(next) != 0 {
		t.Errorf("queued keys: got = %d, want none before the requeue's delay ends", len(next))
	}
}

// TestEnumerateKeysReturnsAReadError: a key whose read failed is not known to
// be gone, and a claim needs the full in-progress count, so either failure
// fails the call.
func TestEnumerateKeysReturnsAReadError(t *testing.T) {
	for _, failing := range []string{"listing", "key"} {
		t.Run(failing, func(t *testing.T) {
			f := &fakeGCS{handler: func(call gcsCall) (int, string) {
				if call.query.Has("prefix") == (failing == "listing") {
					return http.StatusForbidden, errorJSON(http.StatusForbidden)
				}
				if call.query.Has("prefix") {
					return http.StatusOK, listPageJSON("")
				}
				return http.StatusNotFound, errorJSON(http.StatusNotFound)
			}}
			wip, next, err := NewWorkQueue(newTestClient(t, f), 5).(workqueue.KeyEnumerator).EnumerateKeys(t.Context(), []string{"a"})
			if err == nil {
				t.Fatalf("EnumerateKeys() = %v, %v, nil, want an error", wip, next)
			}
		})
	}
}
