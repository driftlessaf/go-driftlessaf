/*
Copyright 2024 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package gcs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/storage"
	"github.com/chainguard-dev/clog"
	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sync/errgroup"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"chainguard.dev/driftlessaf/workqueue"
)

// ClientInterface is an interface that abstracts the GCS client.
//
// Objects must forward q, including its attribute selection, to the underlying
// listing. Enumerate selects exactly the attributes it reads (see keyAttrs). An
// implementation that substitutes its own query lists the full projection. One
// that narrows the selection further lists observed keys with a zero Generation
// and Metageneration, and their requeue then skips orphan recovery.
type ClientInterface interface {
	Object(name string) *storage.ObjectHandle
	Objects(ctx context.Context, q *storage.Query) *storage.ObjectIterator
}

// Option configures a GCS-backed workqueue created by NewWorkQueue.
type Option func(*wq)

// WithName sets the queue_name label applied to every Prometheus metric this
// workqueue emits. Use it to disambiguate multiple workqueues running in the
// same Cloud Run service (which share K_SERVICE / K_REVISION). Defaults to "".
func WithName(name string) Option {
	return func(w *wq) { w.name = name }
}

// WithIdentity sets the identity recorded on each in-progress object this queue
// starts, e.g. the region of the dispatcher claiming the key. Because the
// owner rides on the object, every process enumerating the queue sees who
// holds what, surfaced via the workqueue_in_progress_keys_by_owner metric.
// Defaults to "", which records nothing.
func WithIdentity(identity string) Option {
	return func(w *wq) { w.identity = identity }
}

// WithScheduledWaitWarningThreshold emits a bounded structured warning when a
// key is successfully claimed after waiting at least threshold from its
// scheduled eligibility time. Non-positive values disable the warning.
func WithScheduledWaitWarningThreshold(threshold time.Duration) Option {
	return func(w *wq) { w.scheduledWaitWarningThreshold = threshold }
}

// WithTenant orders the keys of each priority fairly across the tenants fn
// assigns them to (see workqueue.TenantSelector), and makes the keys this
// queue enumerates implement workqueue.TenantKey. It also emits
// workqueue_queued_keys_by_tenant for the tenants with the largest backlog.
func WithTenant(fn workqueue.TenantFunc) Option {
	return func(w *wq) { w.tenant = fn }
}

// NewWorkQueue creates a new GCS-backed workqueue.
func NewWorkQueue(client ClientInterface, limit int, opts ...Option) workqueue.Interface {
	w := &wq{
		client: client,
		limit:  limit,
	}
	for _, o := range opts {
		o(w)
	}
	// A series that first appears at 1 has no earlier sample, so a rate over it
	// would miss the first dead-lettered key.
	for _, status := range []string{statusSuccess, statusDeadLettered} {
		mCompletions.With(completionLabels(w.baseLabels(), status))
	}
	return w
}

type wq struct {
	client ClientInterface
	limit  int
	// name is the queue_name label value applied to all metrics emitted by
	// this queue; "" if WithName was not provided.
	name string
	// identity is recorded as the owner of in-progress objects this queue starts.
	identity string
	// scheduledWaitWarningThreshold controls the durable high-wait log emitted
	// after a queued key is successfully claimed. Non-positive means disabled.
	scheduledWaitWarningThreshold time.Duration
	// tenant assigns keys to tenants; nil disables tenant-fair ordering.
	tenant workqueue.TenantFunc

	// reportedClasses holds every priority class this queue has reported a
	// queued count for, so a drained class reads 0 rather than vanishing.
	reportedClasses   map[string]struct{}
	reportedClassesMu sync.Mutex
}

// tenantOf returns the tenant of key, or "" when no TenantFunc is configured.
func (w *wq) tenantOf(key string) string {
	if w.tenant == nil {
		return ""
	}
	return w.tenant(key)
}

// baseLabels returns the {service_name, revision_name, queue_name} labels that
// every workqueue metric carries.
func (w *wq) baseLabels() prometheus.Labels {
	return prometheus.Labels{
		"service_name":  baseServiceName,
		"revision_name": baseRevisionName,
		"queue_name":    w.name,
	}
}

var (
	_ workqueue.Interface     = (*wq)(nil)
	_ workqueue.KeyEnumerator = (*wq)(nil)
)

// Identity implements workqueue.Interface.
func (w *wq) Identity() string {
	return w.identity
}

// RefreshInterval is the period on which we refresh the lease of owned objects
// It is surfaced as a global, so that it can be mutated by tests and exposed as
// a flag by binaries wrapping this library.  However, binary authors should use
// caution to pass consistent values to the key ingress and dispatchers, or they
// may see unexpected behavior.
//
// Start reads it, and the claimed key's heartbeat keeps that value. Changing it
// races only with a concurrent Start, not with heartbeats still running.
// TODO(mattmoor): What's the right balance here?
var RefreshInterval = 5 * time.Minute

// heartbeatRetryInterval is the period on which the lease heartbeat retries
// after a transient storage error, until half a refresh interval before the
// lease lapses (see refreshLease). It is a variable so tests can shorten it.
var heartbeatRetryInterval = 30 * time.Second

// TrackWorkAttemptMinThreshold was the threshold for the removed per-task
// attempts metric.
//
// Deprecated: per-task retry metrics are no longer emitted. This variable is
// retained for source compatibility and has no effect.
var TrackWorkAttemptMinThreshold = 20

const (
	queuedPrefix              = "queued/"
	inProgressPrefix          = "in-progress/"
	deadLetterPrefix          = "dead-letter/"
	expirationMetadataKey     = "lease-expiration"
	attemptsMetadataKey       = "attempts"
	priorityMetadataKey       = "priority"
	notBeforeMetadataKey      = "not-before"
	notBeforeFloorMetadataKey = "not-before-floor"
	notBeforeFloorValue       = "true"
	failedTimeMetadataKey     = "failed-time"
	lastAttemptedKey          = "last-attempted"
	// notBeforeCutAtKey records when an enqueue cut a pending not-before
	// short, by the enqueuer's clock. Only the scheduled wait reads it, so a
	// skewed clock can skew that metric but never when the key is claimable.
	notBeforeCutAtKey = "not-before-cut-at"
	ownerMetadataKey  = "owner"
)

var noPriority = formatPriority(0)
var noNotBefore = time.Time{}.UTC().Format(time.RFC3339)

// formatPriority renders a priority for object metadata, zero-padded to 8
// digits so that every value we write has the same width. Always write
// priorities through this, never through strconv: a mix of padded and unpadded
// values in the same bucket makes a string compare of two priorities disagree
// with a numeric one.
func formatPriority(priority int64) string {
	return fmt.Sprintf("%08d", priority)
}

// parsePriority reads a priority from object metadata, tolerating the unpadded
// values written by older versions of this package. A missing or malformed
// value reads as 0, the lowest priority.
func parsePriority(s string) int64 {
	priority, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0
	}
	return priority
}

// Queue implements workqueue.Interface.
func (w *wq) Queue(ctx context.Context, key string, opts workqueue.Options) error {
	_, err := w.Enqueue(ctx, key, opts)
	return err
}

// updateMetadataAttempts bounds updateMetadata's read-merge-write loop.
const updateMetadataAttempts = 5

// updateMetadataRetryInterval is the base of the linear, jittered wait between
// updateMetadata attempts. GCS allows about one metadata mutation per second
// per object, so the waits approach that. It is a variable so tests can
// shorten it.
var updateMetadataRetryInterval = 250 * time.Millisecond

// updateMetadata merges metadata (priority and not-before) into the queued
// object for key. newInput marks a producer enqueue, as opposed to a requeue
// merging into a queued twin: one that cuts a pending not-before short resets
// the attempt count. Concurrent enqueues of one hot key race on the same object,
// so each write is pinned to the generation and metageneration it merged
// against and is re-read and re-merged when it loses: the re-read usually
// finds the winner already applied the change, and the merge is then a no-op.
func updateMetadata(ctx context.Context, client ClientInterface, key string, metadata map[string]string, newInput bool) error {
	for attempt := 1; ; attempt++ {
		err := updateMetadataOnce(ctx, client, key, metadata, newInput)
		if err == nil || attempt == updateMetadataAttempts || !metadataContention(err) {
			// Every caller recovers from a vanished queued object by retrying,
			// so that case is routine; any other failure is not.
			if errors.Is(err, storage.ErrObjectNotExist) {
				clog.DebugContextf(ctx, "updateMetadata: queued object for key %q no longer exists: %v", key, err)
			} else if err != nil {
				clog.WarnContextf(ctx, "updateMetadata failed for key %q: %v", key, err)
			}
			return err
		}
		delay := time.Duration(attempt) * updateMetadataRetryInterval
		delay += rand.N(delay) //nolint:gosec // G404: jitter, not security-sensitive
		clog.InfoContextf(ctx, "updateMetadata: lost a metadata race on key %q (attempt %d), retrying in %v: %v", key, attempt, delay, err)
		select {
		case <-ctx.Done():
			return fmt.Errorf("updateMetadata: %w (last error: %w)", ctx.Err(), err)
		case <-time.After(delay):
		}
	}
}

// metadataContention reports whether err is GCS rejecting a metadata write
// because another writer got there first (409 edited during the operation,
// 412 precondition) or because the object's mutation rate was exceeded (429).
func metadataContention(err error) bool {
	gerr, ok := errors.AsType[*googleapi.Error](err)
	if !ok {
		return false
	}
	switch gerr.Code {
	case http.StatusConflict, http.StatusPreconditionFailed, http.StatusTooManyRequests:
		return true
	}
	return false
}

// cutShort reports whether replacing the existing not-before with an earlier
// incoming one, given now, all as RFC3339 UTC timestamps, which compare as
// strings, makes a key that was waiting for its not-before claimable now.
func cutShort(existing, incoming, now string) bool {
	return existing > now && incoming <= now
}

func updateMetadataOnce(ctx context.Context, client ClientInterface, key string, metadata map[string]string, newInput bool) error {
	attrs, err := client.Object(fmt.Sprintf("%s%s", queuedPrefix, key)).Attrs(ctx)
	if err != nil {
		return fmt.Errorf("Attrs() = %w", err)
	}
	// Inialialize the metadata map if it's nil.
	if attrs.Metadata == nil {
		attrs.Metadata = make(map[string]string, 2)
	}
	update := false
	// Always choose the highest priority. Compare numerically rather than as
	// strings: buckets can still hold unpadded values written by older versions
	// of this package, and "50" > "00000100" as a string compare would both
	// block a legitimate escalation and let a requeue lower a queued twin.
	if p, ok := attrs.Metadata[priorityMetadataKey]; !ok || parsePriority(p) < parsePriority(metadata[priorityMetadataKey]) {
		clog.InfoContextf(ctx, "Updating %s priority from %q to %q", key, p, metadata[priorityMetadataKey])
		attrs.Metadata[priorityMetadataKey] = metadata[priorityMetadataKey]
		update = true
	}
	// not-before merge, following the floor semantics on Options.NotBeforeFloor.
	// RFC3339 UTC timestamps sort lexicographically by time, so string compares
	// stand in for time compares; an absent existing value ("") sorts earliest,
	// which is correct (there is no floor to honor yet).
	existingNB, hasNB := attrs.Metadata[notBeforeMetadataKey]
	incomingNB := metadata[notBeforeMetadataKey]
	existingFloor := attrs.Metadata[notBeforeFloorMetadataKey] == notBeforeFloorValue
	incomingFloor := metadata[notBeforeFloorMetadataKey] == notBeforeFloorValue
	switch {
	case incomingFloor && existingFloor:
		// Two floors: take the later (max) not-before.
		if existingNB < incomingNB {
			clog.InfoContextf(ctx, "Raising %s floor not-before from %q to %q", key, existingNB, incomingNB)
			attrs.Metadata[notBeforeMetadataKey] = incomingNB
			update = true
		}
	case incomingFloor:
		// Incoming floor over a non-floor entry: the floor wins outright,
		// replacing the (undercuttable) not-before in either direction.
		clog.InfoContextf(ctx, "Floor %q replaces %s non-floor not-before %q", incomingNB, key, existingNB)
		attrs.Metadata[notBeforeMetadataKey] = incomingNB
		attrs.Metadata[notBeforeFloorMetadataKey] = notBeforeFloorValue
		update = true
	case existingFloor:
		// Existing floor, non-floor incoming: keep it untouched (no undercut, no postpone).
	case hasNB && existingNB > incomingNB:
		// Neither is a floor: the earliest not-before wins.
		clog.InfoContextf(ctx, "Updating %s not-before from %q to %q", key, existingNB, incomingNB)
		attrs.Metadata[notBeforeMetadataKey] = incomingNB
		if now := time.Now().UTC().Format(time.RFC3339); cutShort(existingNB, incomingNB, now) {
			attrs.Metadata[notBeforeCutAtKey] = now
		}
		update = true
	}
	// A protected retry may meet a follow-up queued while its callback ran.
	// That event must not erase the failed attempt's retry budget.
	if !newInput && incomingFloor {
		if attempts := metadata[attemptsMetadataKey]; parsePriority(attempts) > parsePriority(attrs.Metadata[attemptsMetadataKey]) {
			attrs.Metadata[attemptsMetadataKey] = attempts
			update = true
		}
	}
	if newInput && attrs.Metadata[notBeforeMetadataKey] < existingNB && existingNB > time.Now().UTC().Format(time.RFC3339) {
		if a, ok := attrs.Metadata[attemptsMetadataKey]; ok && a != "0" {
			// New input cut a pending wait (a failure backoff) short: the key
			// starts a fresh retry budget. Keeping the count would let a key
			// whose events keep arriving spend every retry within seconds and
			// be dead-lettered.
			clog.InfoContextf(ctx, "Resetting %s attempts from %q: an enqueue cut its pending not-before %q short", key, a, existingNB)
			attrs.Metadata[attemptsMetadataKey] = "0"
			update = true
		}
	}
	if update {
		if _, err := client.Object(fmt.Sprintf("%s%s", queuedPrefix, key)).If(storage.Conditions{
			GenerationMatch:     attrs.Generation,
			MetagenerationMatch: attrs.Metageneration,
		}).Update(ctx, storage.ObjectAttrsToUpdate{
			Metadata: attrs.Metadata,
		}); err != nil {
			return fmt.Errorf("Update() = %w", err)
		}
	}
	return nil
}

// isNotFound reports whether err indicates the object (or the pinned
// generation of it) does not exist.
func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, storage.ErrObjectNotExist) {
		return true
	}
	var gerr *googleapi.Error
	return errors.As(err, &gerr) && gerr.Code == http.StatusNotFound
}

// lostOwnership reports whether err indicates that the in-progress object no
// longer matches the generation this process leased: either a precondition
// failed (the object was replaced or modified by another actor) or the object
// is gone entirely. Transient errors (rate limiting, server errors, network
// blips) are NOT ownership loss — the object still carries our lease.
func lostOwnership(err error) bool {
	if isNotFound(err) {
		return true
	}
	var gerr *googleapi.Error
	return errors.As(err, &gerr) && gerr.Code == http.StatusPreconditionFailed
}

func checkPreconditionFailedOk(err error) (bool, error) {
	// No error is OK.
	if err == nil {
		return false, nil
	}
	// If the error is a googleapi.Error, and it's a PreconditionFailed,
	// then it's OK.
	if gerr, ok := errors.AsType[*googleapi.Error](err); ok && gerr.Code == http.StatusPreconditionFailed {
		return true, nil
	}
	return false, err
}

// keyAttrs is the subset of storage.ObjectAttrs used by workqueue keys.
// Keeping the key implementations on this narrow type makes a new
// attribute dependency a compile-time change instead of a silent read of an
// attribute the listing did not request.
type keyAttrs struct {
	Name           string
	Created        time.Time
	Generation     int64
	Metageneration int64
	Metadata       map[string]string
}

func newKeyAttrs(attrs *storage.ObjectAttrs) *keyAttrs {
	return &keyAttrs{
		Name:           attrs.Name,
		Created:        attrs.Created,
		Generation:     attrs.Generation,
		Metageneration: attrs.Metageneration,
		Metadata:       attrs.Metadata,
	}
}

// enumerateAttrSelection lists exactly the fields represented by
// keyAttrs. A test keeps the selection and struct in sync.
var enumerateAttrSelection = []string{"Name", "Created", "Generation", "Metageneration", "Metadata"}

// Enumerate implements workqueue.Interface.
func (w *wq) Enumerate(ctx context.Context) ([]workqueue.ObservedInProgressKey, []workqueue.QueuedKey, []workqueue.DeadLetteredKey, error) {
	return w.enumerate(ctx, nil, 0)
}

// EnumerateWithCapacity implements workqueue.CapacityAware. totalCapacity is
// the dispatcher's total worker capacity, before any per-owner limit. It always reads
// the in-progress set so an orphaned lease can be recovered. When all of the
// supplied capacity is occupied, it avoids the full queued listing, probes a
// bounded queued-depth lower bound, and refreshes the dead-letter gauge from
// its scoped prefix. When a slot is available, it reads those prefixes
// separately, preserving the existing ordering and metrics while avoiding a
// full bucket listing.
func (w *wq) EnumerateWithCapacity(ctx context.Context, totalCapacity int) ([]workqueue.ObservedInProgressKey, []workqueue.QueuedKey, []workqueue.DeadLetteredKey, error) {
	return w.enumerate(ctx, &totalCapacity, 0)
}

// EnumerateWithOwnerCapacity implements workqueue.OwnerCapacityAware. It
// behaves like EnumerateWithCapacity and also skips the full queued listing
// when this queue's identity already holds ownerCapacity live keys.
func (w *wq) EnumerateWithOwnerCapacity(ctx context.Context, totalCapacity, ownerCapacity int) ([]workqueue.ObservedInProgressKey, []workqueue.QueuedKey, []workqueue.DeadLetteredKey, error) {
	return w.enumerate(ctx, &totalCapacity, ownerCapacity)
}

type enumerationState struct {
	w            *wq
	labels       prometheus.Labels
	wip          []workqueue.ObservedInProgressKey
	qd           *workqueue.TenantSelector[*queuedKey]
	dl           []workqueue.DeadLetteredKey
	queued       int
	queuedClass  map[string]int
	notbefore    int
	deadlettered int
	ownerCounts  map[string]int
	maxAttempts  int
}

func (w *wq) enumerate(ctx context.Context, capacity *int, ownerCapacity int) ([]workqueue.ObservedInProgressKey, []workqueue.QueuedKey, []workqueue.DeadLetteredKey, error) {
	labels := w.baseLabels()
	start := time.Now()
	defer func() {
		mEnumerateLatency.With(labels).Observe(time.Since(start).Seconds())
	}()

	state := newEnumerationState(w, labels)
	readQueued := capacity == nil
	readDead := capacity == nil

	if capacity == nil {
		if err := w.enumeratePrefix(ctx, state, ""); err != nil {
			return nil, nil, nil, err
		}
	} else {
		// The in-progress set is bounded by the dispatcher's concurrency in the
		// healthy case, but list it completely so an arbitrary number of orphaned
		// leases cannot strand work.
		if err := w.enumeratePrefix(ctx, state, inProgressPrefix); err != nil {
			return nil, nil, nil, err
		}
		active, ownerActive := 0, 0
		for _, key := range state.wip {
			if !key.IsOrphaned() {
				active++
				if ownerCapacity > 0 && key.Owner() == w.identity {
					ownerActive++
				}
			}
		}
		if active < *capacity && (ownerCapacity <= 0 || ownerActive < ownerCapacity) {
			readQueued = true
			readDead = true
			if err := w.enumeratePrefix(ctx, state, queuedPrefix); err != nil {
				return nil, nil, nil, err
			}
			if err := w.enumeratePrefix(ctx, state, deadLetterPrefix); err != nil {
				return nil, nil, nil, err
			}
		} else {
			// Dead letters are the backing signal for an active alert, so keep
			// that scoped gauge current even while the dispatcher is saturated.
			// A failure here must not block orphan recovery or an already-full
			// dispatcher; the next pass will retry the metric read.
			readDead = true
			if err := w.enumeratePrefix(ctx, state, deadLetterPrefix); err != nil {
				readDead = false
				errorLabels := w.baseLabels()
				errorLabels["operation"] = "dead-letter"
				mCapacityAwareEnumerationErrors.With(errorLabels).Inc()
				clog.WarnContextf(ctx, "Failed to enumerate dead letters while at capacity: %v", err)
			}
			depthLimit := max(w.limit, 1)
			if depth, err := QueuedDepth(ctx, w.client, w.name, depthLimit); err != nil {
				errorLabels := w.baseLabels()
				errorLabels["operation"] = "queued-depth"
				mCapacityAwareEnumerationErrors.With(errorLabels).Inc()
				clog.WarnContextf(ctx, "Failed to measure queued depth while at capacity: %v", err)
			} else {
				mQueuedKeysLowerBound.With(labels).Set(float64(depth))
			}
		}
	}

	qk := state.selectQueued()

	// In-progress metrics are always current because that prefix is always read.
	// When the dispatcher is full, the exact queued/not-before/max-attempts
	// gauges intentionally retain their last complete values because queued
	// metadata was not read; the lower-bound gauge is the fresh depth signal.
	state.recordInProgress()
	if readQueued {
		mQueuedKeys.With(labels).Set(float64(state.queued))
		w.setQueuedKeysByPriorityClass(labels, state.queuedClass)
		mQueuedKeysLowerBound.With(labels).Set(float64(state.queued + state.notbefore))
		mNotBeforeKeys.With(labels).Set(float64(state.notbefore))
		mMaxAttempts.With(labels).Set(float64(state.maxAttempts))
		if w.tenant != nil {
			setQueuedKeysByTenant(labels, state.qd.Backlog())
		}
	}
	if readDead {
		mDeadLetteredKeys.With(labels).Set(float64(state.deadlettered))
	}
	return state.wip, qk, state.dl, nil
}

// EnumerateKeys implements workqueue.KeyEnumerator.
//
// It lists in-progress/ and then reads the queued/ objects of keys, and lists
// nothing else. The order is Enumerate's: a requeue updates a key's queued
// object before it releases the lease, so a key whose lease is gone from the
// listing is read with the delay that requeue gave it.
func (w *wq) EnumerateKeys(ctx context.Context, keys []string) ([]workqueue.ObservedInProgressKey, []workqueue.QueuedKey, error) {
	labels := w.baseLabels()
	start := time.Now()
	defer func() {
		mEnumerateLatency.With(labels).Observe(time.Since(start).Seconds())
	}()

	state := newEnumerationState(w, labels)
	if err := w.enumeratePrefix(ctx, state, inProgressPrefix); err != nil {
		return nil, nil, err
	}
	queued := make([]*keyAttrs, len(keys))
	g, gctx := errgroup.WithContext(ctx)
	// A caller has no use for more keys than the limit, so that many reads at
	// once never slow one down that asks for what it can claim.
	g.SetLimit(max(w.limit, 1))
	for i, key := range keys {
		g.Go(func() error {
			attrs, err := w.client.Object(queuedPrefix + key).Attrs(gctx)
			if errors.Is(err, storage.ErrObjectNotExist) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("getting queued key %q: %w", key, err)
			}
			queued[i] = newKeyAttrs(attrs)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, nil, err
	}
	for _, attrs := range queued {
		if attrs != nil {
			state.add(ctx, attrs)
		}
	}
	state.recordInProgress()
	return state.wip, state.selectQueued(), nil
}

func newEnumerationState(w *wq, labels prometheus.Labels) *enumerationState {
	return &enumerationState{
		w:           w,
		labels:      labels,
		wip:         make([]workqueue.ObservedInProgressKey, 0, w.limit),
		qd:          workqueue.NewTenantSelector[*queuedKey](w.limit),
		ownerCounts: map[string]int{},
		queuedClass: map[string]int{},
	}
}

// recordInProgress sets the in-progress gauges from a complete in-progress
// listing.
func (s *enumerationState) recordInProgress() {
	mInProgressKeys.With(s.labels).Set(float64(len(s.wip)))
	mInProgressKeysByOwner.DeletePartialMatch(s.labels)
	for owner, count := range s.ownerCounts {
		l := s.w.baseLabels()
		l["owner"] = owner
		mInProgressKeysByOwner.With(l).Set(float64(count))
	}
}

// selectQueued returns the queued keys to offer, in the order to claim them.
func (s *enumerationState) selectQueued() []workqueue.QueuedKey {
	selected := s.qd.Select()
	keys := make([]workqueue.QueuedKey, 0, len(selected))
	for _, k := range selected {
		if s.w.tenant != nil {
			keys = append(keys, tenantQueuedKey{k})
		} else {
			keys = append(keys, k)
		}
	}
	return keys
}

func (w *wq) enumeratePrefix(ctx context.Context, state *enumerationState, prefix string) error {
	q := &storage.Query{Prefix: prefix}
	if err := q.SetAttrSelection(enumerateAttrSelection); err != nil {
		return fmt.Errorf("SetAttrSelection() = %w", err)
	}
	iter := w.client.Objects(ctx, q)
	for {
		objAttrs, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("Next() = %w", err)
		}
		state.add(ctx, newKeyAttrs(objAttrs))
	}
}

func (s *enumerationState) add(ctx context.Context, attrs *keyAttrs) {
	w := s.w
	var priority int64
	if p, ok := attrs.Metadata[priorityMetadataKey]; ok {
		priority = parsePriority(p)
	}
	if !strings.HasPrefix(attrs.Name, deadLetterPrefix) {
		if att, ok := attrs.Metadata[attemptsMetadataKey]; ok && att != "" {
			attempts, err := strconv.Atoi(att)
			if err != nil {
				clog.WarnContextf(ctx, "Failed to parse attempts: %v", err)
			} else if attempts > s.maxAttempts {
				s.maxAttempts = attempts
			}
		}
	}

	switch {
	case strings.HasPrefix(attrs.Name, inProgressPrefix):
		ipk := &inProgressKey{client: w.client, attrs: attrs, priority: priority, queueName: w.name}
		if w.tenant != nil {
			tenant := w.tenant(strings.TrimPrefix(attrs.Name, inProgressPrefix))
			s.wip = append(s.wip, tenantInProgressKey{inProgressKey: ipk, tenant: tenant})
			if !ipk.IsOrphaned() {
				s.qd.InProgress(tenant)
			}
		} else {
			s.wip = append(s.wip, ipk)
		}
		if owner, ok := attrs.Metadata[ownerMetadataKey]; ok && owner != "" {
			s.ownerCounts[owner]++
		} else {
			s.ownerCounts["unknown"]++
		}
		if !ipk.IsOrphaned() {
			mLeaseAge.With(s.labels).Observe(time.Since(attrs.Created).Seconds())
		}

	case strings.HasPrefix(attrs.Name, queuedPrefix):
		timeUntilEligible := 0.0
		if nbf, ok := attrs.Metadata[notBeforeMetadataKey]; ok && nbf != "" && nbf != noNotBefore {
			if notBefore, err := time.Parse(time.RFC3339, nbf); err != nil {
				clog.WarnContextf(ctx, "Failed to parse not-before: %v", err)
			} else {
				timeUntilEligible = notBefore.Sub(time.Now().UTC()).Seconds()
				if time.Now().UTC().Before(notBefore) {
					clog.DebugContextf(ctx, "Skipping key %q until %v", attrs.Name, notBefore)
					s.notbefore++
					mTimeUntilEligible.With(s.labels).Observe(timeUntilEligible)
					return
				}
			}
		}
		mTimeUntilEligible.With(s.labels).Observe(timeUntilEligible)
		key := strings.TrimPrefix(attrs.Name, queuedPrefix)
		tenant := w.tenantOf(key)
		s.qd.Add(&queuedKey{
			client:                        w.client,
			attrs:                         attrs,
			priority:                      priority,
			queueName:                     w.name,
			identity:                      w.identity,
			scheduledWaitWarningThreshold: w.scheduledWaitWarningThreshold,
			tenant:                        tenant,
		}, tenant, key, priority, attrs.Created)
		s.queued++
		s.queuedClass[priorityClass(priority)]++

	case strings.HasPrefix(attrs.Name, deadLetterPrefix):
		s.dl = append(s.dl, &deadLetteredKey{attrs: attrs, priority: priority})
		s.deadlettered++
	}
}

type objectAttrs struct {
	attempts    int32
	priority    int64
	notBefore   time.Time
	createdTime time.Time
}

func (w *wq) getAttrs(ctx context.Context, objKey string) (objectAttrs, error) {
	attrs, err := w.client.Object(objKey).Attrs(ctx)
	if err != nil {
		return objectAttrs{}, err
	}
	return objectAttrsOf(attrs), nil
}

// objectAttrsOf reads the attributes a KeyState reports from a key's object.
func objectAttrsOf(attrs *storage.ObjectAttrs) objectAttrs {
	var attempts int
	if att, ok := attrs.Metadata[attemptsMetadataKey]; ok && att != "" {
		if parsedAttempts, err := strconv.Atoi(att); err == nil {
			attempts = parsedAttempts
		}
	}

	var priority int64
	if p, ok := attrs.Metadata[priorityMetadataKey]; ok {
		priority = parsePriority(p)
	}

	var notBefore time.Time
	if nb, ok := attrs.Metadata[notBeforeMetadataKey]; ok {
		if parsedTime, err := time.Parse(time.RFC3339, nb); err == nil {
			notBefore = parsedTime
		}
	}

	return objectAttrs{
		attempts:    int32(attempts), //nolint:gosec  // we're not worried about this overflowing
		priority:    priority,
		notBefore:   notBefore,
		createdTime: attrs.Created,
	}
}

// keyState returns the state Get reports for key, whose object under prefix
// has attrs.
func keyState(key, prefix string, attrs objectAttrs) *workqueue.KeyState {
	switch prefix {
	case inProgressPrefix:
		return &workqueue.KeyState{
			Key:           key,
			Status:        workqueue.KeyState_IN_PROGRESS,
			Attempts:      attrs.attempts,
			Priority:      attrs.priority,
			NotBeforeTime: attrs.notBefore.Unix(),
		}
	case queuedPrefix:
		return &workqueue.KeyState{
			Key:           key,
			Status:        workqueue.KeyState_QUEUED,
			Attempts:      attrs.attempts,
			Priority:      attrs.priority,
			QueuedTime:    attrs.createdTime.Unix(),
			NotBeforeTime: attrs.notBefore.Unix(),
		}
	default:
		return &workqueue.KeyState{
			Key:           key,
			Status:        workqueue.KeyState_DEAD_LETTER,
			Attempts:      attrs.attempts,
			Priority:      attrs.priority,
			QueuedTime:    attrs.createdTime.Unix(),
			NotBeforeTime: attrs.notBefore.Unix(),
		}
	}
}

// statePrefixes lists the state prefixes in the order Get looks a key up in.
var statePrefixes = []string{inProgressPrefix, queuedPrefix, deadLetterPrefix}

// Get implements workqueue.Interface.
//
// It looks for the key in progress, then queued, then dead-lettered, and
// returns NotFound only once none of the three objects exists. Any other
// read error is returned as it is, so a transient failure or a missing
// permission does not read as an absent key.
func (w *wq) Get(ctx context.Context, key string) (*workqueue.KeyState, error) {
	for _, prefix := range statePrefixes {
		attrs, err := w.getAttrs(ctx, prefix+key)
		if err == nil {
			return keyState(key, prefix, attrs), nil
		}
		if !errors.Is(err, storage.ErrObjectNotExist) {
			return nil, fmt.Errorf("getting key %q: %w", key, err)
		}
	}
	return nil, status.Errorf(codes.NotFound, "key %q not found", key)
}

type inProgressKey struct {
	client      ClientInterface
	ownerCtx    context.Context
	ownerCancel context.CancelFunc

	// heartbeatStopped is closed when the heartbeat goroutine exits; it is nil
	// for keys observed via Enumerate, which do not heartbeat.
	heartbeatStopped chan struct{}

	priority int64
	// queueName is the queue_name label value applied to all metrics emitted
	// from this key's lifecycle (Requeue, Complete, Deadletter).
	queueName string

	// Once we start to heartbeat things, then that thread may update attrs,
	// so use the RWMutex to protect it from concurrent access.
	rw    sync.RWMutex
	attrs *keyAttrs
}

// baseLabels returns the labels every metric emitted from this key carries.
func (o *inProgressKey) baseLabels() prometheus.Labels {
	return prometheus.Labels{
		"service_name":  baseServiceName,
		"revision_name": baseRevisionName,
		"queue_name":    o.queueName,
	}
}

var _ workqueue.ObservedInProgressKey = (*inProgressKey)(nil)
var _ workqueue.OwnedInProgressKey = (*inProgressKey)(nil)

// Name implements workqueue.Key.
func (o *inProgressKey) Name() string {
	o.rw.RLock()
	defer o.rw.RUnlock()
	return strings.TrimPrefix(o.attrs.Name, inProgressPrefix)
}

// Priority implements workqueue.Key.
func (o *inProgressKey) Priority() int64 {
	return o.priority
}

// Owner returns the identity recorded when this key was claimed.
func (o *inProgressKey) Owner() string {
	o.rw.RLock()
	defer o.rw.RUnlock()
	if o.attrs == nil {
		return ""
	}
	return o.attrs.Metadata[ownerMetadataKey]
}

// GetAttempts implements workqueue.OwnedInProgressKey.
func (o *inProgressKey) GetAttempts() int {
	o.rw.RLock()
	defer o.rw.RUnlock()
	return o.attemptsLocked()
}

// attemptsLocked returns the attempt count recorded on the object's metadata.
// Callers must hold o.rw; it must not acquire the lock itself (sync.RWMutex
// blocks new readers once a writer is pending, so a nested RLock can deadlock
// against the heartbeat's write lock).
func (o *inProgressKey) attemptsLocked() int {
	if o.attrs == nil || o.attrs.Metadata == nil {
		return 0
	}

	attempts, err := strconv.Atoi(o.attrs.Metadata[attemptsMetadataKey])
	if err != nil {
		// Keys observed via Enumerate carry no owner context, and the orphan
		// sweep reads attempts on every one of them.
		ctx := cmp.Or(o.ownerCtx, context.Background())
		clog.WarnContextf(ctx, "Malformed attempts on %s: %v",
			strings.TrimPrefix(o.attrs.Name, inProgressPrefix), err)
		return 0
	}
	return attempts
}

// stopHeartbeat cancels the lease heartbeat and waits for its goroutine to
// exit, so cleanup paths observe a stable attrs and can never race an
// in-flight refresh. It is a no-op for keys observed via Enumerate, which do
// not heartbeat.
func (o *inProgressKey) stopHeartbeat() {
	if o.ownerCancel != nil {
		o.ownerCancel()
	}
	if o.heartbeatStopped != nil {
		<-o.heartbeatStopped
	}
}

// Requeue implements workqueue.InProgressKey.
func (o *inProgressKey) Requeue(ctx context.Context) error {
	// Use RequeueWithOptions with an empty options struct to get default behavior
	return o.RequeueWithOptions(ctx, workqueue.Options{})
}

// RequeueWithOptions implements workqueue.InProgressKey.
func (o *inProgressKey) RequeueWithOptions(ctx context.Context, opts workqueue.Options) error {
	// The orphan sweep requeues floored keys with options, so count an
	// expired lease here rather than only in Requeue.
	if o.IsOrphaned() {
		mExpiredLeases.With(o.baseLabels()).Add(1)
	}
	o.stopHeartbeat()

	conds, skip, err := o.deleteConditions(ctx, "RequeueWithOptions", "requeue")
	if err != nil || skip {
		return err
	}

	for {
		retry, err := o.requeueOnce(ctx, opts, conds)
		if !retry {
			return err
		}
	}
}

// deleteConditions returns the preconditions that pin the in-progress object's
// delete to the lease this key holds or observed, so it can never remove an
// object another attempt owns. The delete is always pinned to the generation
// we leased. A key observed via Enumerate has no heartbeat keeping its view of
// the lease current: the owner may have refreshed it (which bumps only the
// metageneration, not the generation) since we listed it. The object is
// re-read and skip is reported unless it still carries exactly the lease we
// observed, and the delete is then also pinned to that metageneration so a
// refresh landing after this check is still caught. Owner-held keys
// deliberately do NOT pin the metageneration: a refresh aborted client-side by
// cancellation can still land server-side, leaving our recorded metageneration
// stale for an object we do own. op and verb only shape the log lines.
func (o *inProgressKey) deleteConditions(ctx context.Context, op, verb string) (conds storage.Conditions, skip bool, err error) {
	conds = storage.Conditions{GenerationMatch: o.attrs.Generation}
	if o.ownerCancel != nil {
		return conds, false, nil
	}
	attrs, err := o.client.Object(o.attrs.Name).Attrs(ctx)
	switch {
	case isNotFound(err):
		clog.WarnContextf(ctx, "%s: lost ownership of key %q, skipping %s: %v", op, o.Name(), verb, err)
		return conds, true, nil
	case err != nil:
		return conds, false, fmt.Errorf("Attrs() = %w", err)
	case attrs.Generation != o.attrs.Generation || attrs.Metageneration != o.attrs.Metageneration:
		clog.WarnContextf(ctx, "%s: lease on key %q changed since observation, skipping %s", op, o.Name(), verb)
		return conds, true, nil
	}
	conds.MetagenerationMatch = attrs.Metageneration
	return conds, false, nil
}

// requeueOnce performs a single requeue attempt: copy the in-progress object
// back to the queued prefix (or merge into an existing queued twin) and delete
// the in-progress object under deleteConds. It reports retry=true when the
// queued twin vanished mid-merge and the whole sequence should be re-run.
func (o *inProgressKey) requeueOnce(ctx context.Context, opts workqueue.Options, deleteConds storage.Conditions) (bool, error) {
	o.rw.RLock()
	defer o.rw.RUnlock()

	// We'll move from the in-progress to the queued prefix. The copy source is
	// pinned to the generation we leased: if the in-progress object has been
	// replaced by another attempt, we must not copy (or later delete) the new
	// owner's object.
	key := strings.TrimPrefix(o.attrs.Name, inProgressPrefix)
	copier := o.client.Object(fmt.Sprintf("%s%s", queuedPrefix, key)).If(storage.Conditions{
		DoesNotExist: true,
	}).CopierFrom(o.client.Object(o.attrs.Name).Generation(o.attrs.Generation))

	// Preserve metadata
	copier.Metadata = maps.Clone(o.attrs.Metadata)
	if copier.Metadata == nil {
		copier.Metadata = make(map[string]string)
	}
	// Clear the lease expiration and owner when copying the object back:
	// both only apply while the object is in progress.
	delete(copier.Metadata, expirationMetadataKey)
	delete(copier.Metadata, ownerMetadataKey)
	// Set the last attempted time as unix timestamp when requeuing
	copier.Metadata[lastAttemptedKey] = strconv.FormatInt(time.Now().UTC().Unix(), 10)

	if opts.RefundAttempt {
		copier.Metadata[attemptsMetadataKey] = strconv.Itoa(max(0, o.attemptsLocked()-1))
	}

	// Handle custom delay if specified
	if opts.BackoffDelay > 0 {
		// Failure-retry backoff: wait BackoffDelay before reprocessing WITHOUT
		// resetting the attempt count and regardless of priority, so the
		// dispatcher's attempts >= maxRetry dead-letter cutoff stays reachable.
		// The caller owns the backoff curve (e.g. decorrelated exponential
		// jitter); this only translates it into a not-before.
		notBefore := time.Now().UTC().Add(opts.BackoffDelay)
		copier.Metadata[notBeforeMetadataKey] = notBefore.Format(time.RFC3339)
	} else if opts.Delay > 0 {
		// Reset attempts when using custom delay, as this indicates periodic revisit pattern
		// rather than retry due to failure
		copier.Metadata[attemptsMetadataKey] = "0"
		notBefore := time.Now().UTC().Add(opts.Delay)
		copier.Metadata[notBeforeMetadataKey] = notBefore.Format(time.RFC3339)
	} else if p, ok := copier.Metadata[priorityMetadataKey]; ok && parsePriority(p) != 0 {
		// If no custom delay and priority is set, use the standard backoff
		attempts, err := strconv.Atoi(copier.Metadata[attemptsMetadataKey])
		if err != nil {
			clog.WarnContextf(ctx, "Malformed attempts on %s: %v", key, err)
			attempts = 1
		}
		backoffDelay := min(time.Duration(attempts*int(workqueue.BackoffPeriod)), workqueue.MaximumBackoffPeriod)
		copier.Metadata[notBeforeMetadataKey] = time.Now().UTC().Add(backoffDelay).Format(time.RFC3339)
	}

	// Apply this requeue's floor intent. Start clears any stale floor from the
	// in-progress object, so we only need to set it (never clear) here.
	if opts.NotBeforeFloor {
		copier.Metadata[notBeforeFloorMetadataKey] = notBeforeFloorValue
	}

	// Update priority if specified
	if opts.Priority != 0 {
		copier.Metadata[priorityMetadataKey] = formatPriority(opts.Priority)
	}

	_, err := copier.Run(ctx)
	if isNotFound(err) {
		// The source is pinned to the generation we leased, so not-found means
		// that generation is gone: another attempt owns the key now, and
		// requeueing is its responsibility, not ours. Touch nothing.
		clog.WarnContextf(ctx, "RequeueWithOptions: lost ownership of key %q, skipping requeue: %v", key, err)
		return false, nil
	}
	if exists, err := checkPreconditionFailedOk(err); err != nil {
		clog.WarnContextf(ctx, "RequeueWithOptions: copy to queued failed for key %q: %v", key, err)
		return false, fmt.Errorf("Run() = %w", err)
	} else if exists {
		if err := updateMetadata(ctx, o.client, key, copier.Metadata, false); err != nil {
			if errors.Is(err, storage.ErrObjectNotExist) {
				clog.InfoContextf(ctx, "Key %q was deleted before we could fetch the duplicate, recursing.", key)
				return true, nil
			}
			return false, fmt.Errorf("updateMetadata() = %w", err)
		}
	}
	if err := deleteWithRetry(ctx, o.client.Object(o.attrs.Name).If(deleteConds)); err != nil {
		if lostOwnership(err) {
			// The owner refreshed the lease (or another attempt replaced the
			// object, or it is already gone) between our copy and this pinned
			// delete, so leave the queued twin in place. We must NOT delete it: a
			// concurrent enqueue may have deduplicated into the twin without
			// bumping its metageneration (dedups are deliberately cheap no-ops),
			// so a pristine twin is indistinguishable from one now carrying a real
			// queued event, and deleting it could drop that event. A spurious
			// re-execution (the twin runs once the live attempt completes) is the
			// safe bias: workqueue receivers are idempotent, so at-least-once
			// reprocessing is acceptable where dropping a key is not.
			clog.WarnContextf(ctx, "RequeueWithOptions: lost ownership of key %q, leaving requeue twin intact: %v", key, err)
			return false, nil
		}
		clog.WarnContextf(ctx, "RequeueWithOptions: failed to delete in-progress object for key %q: %v", key, err)
		return false, err
	}
	return false, nil
}

// IsOrphaned implements workqueue.ObservedInProgressKey.
func (o *inProgressKey) IsOrphaned() bool {
	o.rw.RLock()
	defer o.rw.RUnlock()

	exp, ok := o.attrs.Metadata[expirationMetadataKey]
	if !ok {
		// No expiration metadata should be treated as orphaned.
		return true
	}
	expiry, err := time.Parse(time.RFC3339, exp)
	if err != nil {
		// Malformed expiration metadata should be treated as orphaned.
		return true
	}

	// If the expiration time is in the past, then this key is orphaned.
	return time.Now().UTC().After(expiry)
}

// deadLetterKey returns the dead letter key for this in-progress key
func (o *inProgressKey) deadLetterKey() string {
	key := strings.TrimPrefix(o.attrs.Name, inProgressPrefix)
	return fmt.Sprintf("%s%s", deadLetterPrefix, key)
}

// deleteWithRetry deletes a GCS object, retrying with jittered exponential
// backoff on transient errors (e.g., 429 rate limiting). It retries up to
// 10 times before giving up.
func deleteWithRetry(ctx context.Context, obj *storage.ObjectHandle) error {
	baseDelay := 500 * time.Millisecond
	maxDelay := 30 * time.Second

	for attempt := range 10 { // upper bound to prevent infinite loop
		err := obj.Delete(ctx)
		if err == nil {
			return nil
		}

		// Only retry on rate limit (429) errors.
		var gerr *googleapi.Error
		if !errors.As(err, &gerr) || gerr.Code != http.StatusTooManyRequests {
			return err
		}

		// Jittered exponential backoff: base * 2^attempt, capped at maxDelay.
		delay := min(baseDelay<<attempt, maxDelay)
		jitter := time.Duration(rand.Int64N(int64(delay))) //nolint:gosec // Weak random is fine for jitter
		sleep := delay + jitter

		clog.WarnContextf(ctx, "deleteWithRetry: 429 on attempt %d, retrying in %v: %v", attempt+1, sleep, err)

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(sleep):
		}
	}

	return obj.Delete(ctx) // final attempt
}

// Complete implements workqueue.OwnedInProgressKey.
func (o *inProgressKey) Complete(ctx context.Context) error {
	o.stopHeartbeat()
	o.rw.RLock()
	defer o.rw.RUnlock()

	workLabels := o.baseLabels()
	workLabels["priority_class"] = priorityClass(o.priority)
	mWorkLatency.With(workLabels).Observe(time.Now().UTC().Sub(o.attrs.Created).Seconds())

	// Record the number of attempts for this successful completion
	attempts := o.attemptsLocked()
	mCompletionAttempts.With(o.baseLabels()).Observe(float64(attempts))

	// Record time to completion
	ttcLabels := o.baseLabels()
	ttcLabels["priority_class"] = priorityClass(o.priority)
	ttcLabels["status"] = statusSuccess
	mTimeToCompletion.With(ttcLabels).Observe(time.Now().UTC().Sub(o.attrs.Created).Seconds())

	// Best-effort delete of the dead-letter object, if it exists.
	if err := o.client.Object(o.deadLetterKey()).Delete(ctx); err != nil {
		if !errors.Is(err, storage.ErrObjectNotExist) {
			clog.WarnContextf(ctx, "Complete: failed to delete dead-letter object for key %q: %v",
				strings.TrimPrefix(o.attrs.Name, inProgressPrefix), err)
		}
	}

	if err := deleteWithRetry(ctx, o.client.Object(o.attrs.Name).If(storage.Conditions{
		GenerationMatch: o.attrs.Generation,
	})); err != nil {
		if lostOwnership(err) {
			// The work completed, but another attempt owns the key now; its
			// lease object must be left intact.
			clog.WarnContextf(ctx, "Complete: lost ownership of key %q, skipping delete: %v",
				strings.TrimPrefix(o.attrs.Name, inProgressPrefix), err)
			mCompletions.With(completionLabels(o.baseLabels(), statusSuccess)).Inc()
			return nil
		}
		clog.ErrorContextf(ctx, "Complete: failed to delete in-progress object for key %q: %v",
			strings.TrimPrefix(o.attrs.Name, inProgressPrefix), err)
		return err
	}
	mCompletions.With(completionLabels(o.baseLabels(), statusSuccess)).Inc()
	return nil
}

// Deadletter implements workqueue.OwnedInProgressKey.
func (o *inProgressKey) Deadletter(ctx context.Context) error {
	return o.DeadletterWithOptions(ctx, workqueue.DeadletterOptions{})
}

var _ workqueue.OptionsDeadletterer = (*inProgressKey)(nil)

// DeadletterWithOptions implements workqueue.OptionsDeadletterer.
func (o *inProgressKey) DeadletterWithOptions(ctx context.Context, opts workqueue.DeadletterOptions) error {
	o.stopHeartbeat()

	// An orphan retired here counts as an expired lease exactly like one
	// Requeue retires.
	if o.IsOrphaned() {
		mExpiredLeases.With(o.baseLabels()).Add(1)
	}

	// The orphan sweep dead-letters keys it only observed. Like a requeue, the
	// move must not touch a lease a live owner refreshed after the listing.
	// This runs before taking o.rw, as RequeueWithOptions does: its warning
	// paths call o.Name(), which takes the read lock itself.
	conds, skip, err := o.deleteConditions(ctx, "Deadletter", "dead-letter")
	if err != nil {
		return err
	}
	if skip {
		return fmt.Errorf("Deadletter(%q): %w", o.Name(), workqueue.ErrDeadletterSkipped)
	}

	o.rw.RLock()
	defer o.rw.RUnlock()

	key := strings.TrimPrefix(o.attrs.Name, inProgressPrefix)
	deadLetterKey := o.deadLetterKey()

	clog.InfoContextf(ctx, "Moving key %q to dead letter queue as %q", key, deadLetterKey)

	// Read the queued copy's generation before the dead-letter copy, so the
	// delete below can absorb only a copy that existed during this attempt.
	// A copy created after this read is a real event that must survive.
	// Without AbsorbQueued nothing is read, so nothing is absorbed.
	var queuedAttrs *storage.ObjectAttrs
	if opts.AbsorbQueued {
		queuedAttrs, err = o.client.Object(queuedPrefix + key).Attrs(ctx)
		switch {
		case err == nil:
		case isNotFound(err):
			queuedAttrs = nil
		default:
			clog.WarnContextf(ctx, "Deadletter: failed to read queued copy of key %q: %v", key, err)
			return fmt.Errorf("failed to read queued copy: %w", err)
		}
	}

	// Copy the in-progress task to the dead letter queue. The copy source is
	// pinned to the generation we leased so that a replacement by another
	// attempt is observed as loss of ownership rather than dead-lettering the
	// new owner's object. For an observed key deleteConditions also pinned the
	// metageneration; the source carries the same pin so a lease refresh
	// landing between the re-read and this copy fails the copy instead of
	// leaving a dead-letter twin of an object whose delete then fails.
	source := o.client.Object(o.attrs.Name).Generation(o.attrs.Generation)
	if conds.MetagenerationMatch != 0 {
		source = source.If(storage.Conditions{MetagenerationMatch: conds.MetagenerationMatch})
	}
	copier := o.client.Object(deadLetterKey).CopierFrom(source)

	// Preserve metadata
	copier.Metadata = o.attrs.Metadata
	if copier.Metadata == nil {
		copier.Metadata = make(map[string]string)
	}

	// Clear the lease expiration and owner when copying the object: both only
	// apply while the object is in progress.
	delete(copier.Metadata, expirationMetadataKey)
	delete(copier.Metadata, ownerMetadataKey)

	// Add metadata about when the key was dead-lettered
	copier.Metadata[failedTimeMetadataKey] = time.Now().UTC().Format(time.RFC3339)

	// Record time to completion for dead-lettered task
	ttcLabels := o.baseLabels()
	ttcLabels["priority_class"] = priorityClass(o.priority)
	ttcLabels["status"] = statusDeadLettered
	mTimeToCompletion.With(ttcLabels).Observe(time.Now().UTC().Sub(o.attrs.Created).Seconds())

	// Create the dead letter entry. An entry left by an earlier move that was
	// cut off before its delete is overwritten, so a repeated sweep converges.
	_, err = copier.Run(ctx)
	if lostOwnership(err) {
		// The source is pinned to the generation we leased, so not-found means
		// that generation is gone: another attempt owns the key now. A
		// precondition failure means the observed metageneration moved: the
		// live owner refreshed its lease. Leave the key's state alone either
		// way rather than dead-lettering it. For an owner-held key no source
		// metageneration precondition is set, so a 412 cannot arise from our
		// own pin; if the API ever returned one the in-progress object stays
		// put and the next sweep heals it.
		clog.WarnContextf(ctx, "Deadletter: lost ownership of key %q, skipping dead-letter: %v", key, err)
		return fmt.Errorf("Deadletter(%q): %w", key, workqueue.ErrDeadletterSkipped)
	}
	if err != nil {
		clog.WarnContextf(ctx, "Deadletter: copy to dead-letter failed for key %q: %v", key, err)
		return fmt.Errorf("failed to create dead letter entry: %w", err)
	}

	// The dead letter absorbs a copy a producer queued during this attempt.
	// Left behind, that copy carries no attempts, so its claim would start a
	// fresh retry budget for a key that just spent one. Delete it while the
	// in-progress object still exists: Start cannot claim a queued copy past
	// it, so no other dispatcher can take the copy first. The delete is
	// pinned to the generation read above: producer merges into that copy
	// change only its metadata, so it is still absorbed, while a copy
	// enqueued after the read, for instance once a concurrent sweeper
	// finished this same move, has a new generation and survives. Not-found
	// or a failed precondition leaves nothing of this attempt's to absorb.
	absorbed := false
	if queuedAttrs != nil {
		queued := o.client.Object(queuedPrefix + key).If(storage.Conditions{GenerationMatch: queuedAttrs.Generation})
		switch err := deleteWithRetry(ctx, queued); {
		case err == nil:
			absorbed = true
		case !lostOwnership(err):
			clog.WarnContextf(ctx, "Deadletter: failed to delete queued copy of key %q: %v", key, err)
			return fmt.Errorf("failed to delete queued copy: %w", err)
		}
	}

	// Delete the in-progress task
	if err := deleteWithRetry(ctx, o.client.Object(o.attrs.Name).If(conds)); err != nil {
		if lostOwnership(err) {
			// The dead-letter entry already exists, so this is not a skip:
			// either the delete already landed, through the client's
			// idempotent retry or a concurrent sweeper finishing the same
			// move, or a live owner refreshed or replaced the object between
			// our copy and delete, in which case its lease object must be
			// left intact and a repeated sweep overwrites the entry. A live
			// owner's Complete would then remove that entry, so a queued copy
			// absorbed above would be the only record of the producer's
			// event: put it back. The restored copy keeps this attempt's
			// count, so when the delete did land its claim gets at most one
			// more attempt before the dispatcher's max-retry cutoff
			// dead-letters it again, while an event the remaining owner's
			// work may not cover survives.
			clog.WarnContextf(ctx, "Deadletter: lost ownership of key %q, skipping delete: %v", key, err)
			if absorbed {
				metadata := maps.Clone(queuedAttrs.Metadata)
				if metadata == nil {
					metadata = make(map[string]string, 1)
				}
				attempts := max(int64(o.attemptsLocked()), parsePriority(metadata[attemptsMetadataKey]))
				metadata[attemptsMetadataKey] = strconv.FormatInt(attempts, 10)
				if err := restoreQueued(ctx, o.client, key, metadata); err != nil {
					// BUG: a failed restore drops the producer's event,
					// and nothing retries it. A restored copy also keeps
					// the producer's non-floor not-before, so a later
					// enqueue that cuts it short can still reset attempts.
					clog.WarnContextf(ctx, "Deadletter: failed to restore queued copy of key %q: %v", key, err)
					return fmt.Errorf("failed to restore queued copy: %w", err)
				}
			}
			mCompletions.With(completionLabels(o.baseLabels(), statusDeadLettered)).Inc()
			return nil
		}
		clog.WarnContextf(ctx, "Deadletter: failed to delete in-progress object for key %q: %v", key, err)
		return err
	}
	mCompletions.With(completionLabels(o.baseLabels(), statusDeadLettered)).Inc()
	return nil
}

// restoreQueued re-creates an empty queued copy of key carrying metadata. A
// copy that already exists means a producer queued the key again, so its
// event is present and the failed precondition is not an error.
func restoreQueued(ctx context.Context, client ClientInterface, key string, metadata map[string]string) error {
	writer := client.Object(queuedPrefix + key).If(storage.Conditions{
		DoesNotExist: true,
	}).NewWriter(ctx)
	// The object is empty; see Enqueue for why the minimum chunk size.
	writer.ChunkSize = googleapi.MinUploadChunkSize
	writer.Metadata = metadata
	if _, err := writer.Write([]byte("")); err != nil {
		return fmt.Errorf("Write() = %w", err)
	}
	if _, err := checkPreconditionFailedOk(writer.Close()); err != nil {
		return fmt.Errorf("Close() = %w", err)
	}
	return nil
}

// Context implements workqueue.OwnedInProgressKey.
func (o *inProgressKey) Context() context.Context {
	return o.ownerCtx
}

// leaseIntervals are the values of RefreshInterval and heartbeatRetryInterval
// that one heartbeat runs on.
type leaseIntervals struct {
	refresh time.Duration
	retry   time.Duration
}

func currentLeaseIntervals() leaseIntervals {
	return leaseIntervals{refresh: RefreshInterval, retry: heartbeatRetryInterval}
}

func (o *inProgressKey) startHeartbeat(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	o.ownerCtx = ctx
	o.ownerCancel = cancel
	o.heartbeatStopped = make(chan struct{})
	// Read here, not in the goroutine: a caller that never finishes the key
	// cannot wait for the goroutine to exit, so it could not change
	// RefreshInterval without racing it.
	intervals := currentLeaseIntervals()

	go func() {
		defer close(o.heartbeatStopped)
		defer cancel()

		// Start stamped the object with a lease that expires 3x the refresh
		// interval from creation; each successful refresh pushes it out again.
		// Prefer the stamped expiration over recomputing it, so we never
		// believe the lease outlives what other dispatchers can observe.
		expiry := time.Now().UTC().Add(3 * intervals.refresh)
		if exp, err := time.Parse(time.RFC3339, o.attrs.Metadata[expirationMetadataKey]); err == nil {
			expiry = exp
		}

		timer := time.NewTimer(intervals.nextRenewal(expiry))
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return

			case <-timer.C:
				newExpiry, ok := o.refreshLease(ctx, intervals, expiry)
				if !ok {
					return
				}
				expiry = newExpiry
				timer.Reset(intervals.nextRenewal(expiry))
			}
		}
	}()
}

// nextRenewal is how long the heartbeat waits before renewing a lease that
// lapses at expiry: a refresh interval, or less once under two intervals of
// the lease are left. A claim slow enough to eat into its lease is renewed at
// once, rather than an interval later when it may be past the stop point.
func (i leaseIntervals) nextRenewal(expiry time.Time) time.Duration {
	return min(i.refresh, time.Until(expiry.Add(-2*i.refresh)))
}

// leaseExpiry rounds t up to the whole second the expiration metadata stores,
// so the owner's stop point derives from the same instant other consumers
// read, and a lease is never shorter than it was asked to be.
func leaseExpiry(t time.Time) time.Time {
	if r := t.Truncate(time.Second); !r.Equal(t) {
		return r.Add(time.Second)
	}
	return t
}

// refreshLease extends the lease on the in-progress object, retrying transient
// errors until half a refresh interval before the current lease lapses. It
// returns the new expiration and whether ownership is retained. On a
// definitive loss of ownership (the object was replaced or deleted out from
// under us), or once the lease can no longer be extended by that point, it
// returns false so the caller cancels the in-progress work before another
// consumer may claim the key.
func (o *inProgressKey) refreshLease(ctx context.Context, intervals leaseIntervals, expiry time.Time) (time.Time, bool) {
	// Others may claim the key once the lease lapses, so the work must have
	// stopped by then: give up half a refresh interval earlier, to leave it
	// time to wind down, and never let an attempt run past that point.
	stopBy := expiry.Add(-intervals.refresh / 2)
	// Pace retries at a third of the refresh interval at most, so that
	// shortening RefreshInterval (a public knob) still leaves several retries
	// before stopBy. Each attempt keeps the longer timeout it always had, so
	// a slow but working storage response still lands.
	retryInterval := min(intervals.retry, intervals.refresh/3)
	attemptTimeout := min(intervals.retry, intervals.refresh)

	for {
		// A canceled owner (cleanup underway) must not contend for the write
		// lock or log lease errors that are byproducts of shutdown.
		if ctx.Err() != nil {
			return time.Time{}, false
		}

		newExpiry := leaseExpiry(time.Now().UTC().Add(3 * intervals.refresh))

		// The function invocation is to scope the defers, and the lock is
		// released between retries so cleanup paths are not blocked while
		// we wait out a transient storage error. The per-attempt timeout
		// bounds the storage client's internal retrying so that a persistent
		// outage cannot pin a single attempt past stopBy.
		err := func() error {
			deadline := time.Now().Add(attemptTimeout)
			if stopBy.Before(deadline) {
				deadline = stopBy
			}
			uctx, ucancel := context.WithDeadline(ctx, deadline)
			defer ucancel()

			o.rw.Lock()
			defer o.rw.Unlock()

			attrs, err := o.client.Object(o.attrs.Name).If(storage.Conditions{
				// Pin the generation we leased: if the object is replaced by
				// another attempt it gets a NEW generation, so the refresh can
				// never adopt someone else's lease (a metageneration-only pin
				// could: fresh generations restart the metageneration counter).
				// The metageneration is deliberately NOT pinned. Only the owner
				// ever updates an in-progress generation's metadata, and one of
				// our own refreshes can land server-side while failing
				// client-side (timeout, lost response), leaving our recorded
				// metageneration stale; pinning it would 412 against our own
				// write and cancel healthy work.
				GenerationMatch: o.attrs.Generation,
			}).Update(uctx, storage.ObjectAttrsToUpdate{
				Metadata: map[string]string{
					expirationMetadataKey: newExpiry.Format(time.RFC3339),
				},
			})
			if err != nil {
				return err
			}
			// This is what we're guarding with the write lock.
			o.attrs = newKeyAttrs(attrs)
			return nil
		}()
		switch {
		case err == nil:
			return newExpiry, true

		case ctx.Err() != nil:
			// Shutting down: the failure is a byproduct of cancellation, not
			// a lease problem.
			return time.Time{}, false

		case lostOwnership(err):
			clog.ErrorContextf(ctx, "refreshLease: lost ownership of %q, terminating in-progress work: %v", o.Name(), err)
			return time.Time{}, false
		}

		// A transient error (rate limiting, server error, network blip) does
		// not mean we lost ownership: the object still carries our lease. Keep
		// retrying until stopBy, and only then give up.
		if !time.Now().Add(retryInterval).Before(stopBy) {
			clog.ErrorContextf(ctx, "refreshLease: failed to update expiration for %q in time, terminating in-progress work at least half a refresh interval before the lease lapses: %v", o.Name(), err)
			return time.Time{}, false
		}
		clog.WarnContextf(ctx, "refreshLease: failed to update expiration for %q (will retry): %v", o.Name(), err)

		select {
		case <-ctx.Done():
			return time.Time{}, false
		case <-time.After(retryInterval):
		}
	}
}

type queuedKey struct {
	client   ClientInterface
	attrs    *keyAttrs
	priority int64
	// queueName is the queue_name label value applied to all metrics emitted
	// when this key is started.
	queueName string
	// identity is recorded as the owner of the in-progress object when this key
	// is started; "" records nothing.
	identity string
	// scheduledWaitWarningThreshold is copied from the queue when enumerated.
	// Non-positive means disabled.
	scheduledWaitWarningThreshold time.Duration
	// tenant is the key's tenant, or "" when the queue has no TenantFunc.
	tenant string
}

// tenantQueuedKey is a queuedKey enumerated by a queue with a TenantFunc.
type tenantQueuedKey struct{ *queuedKey }

var _ workqueue.TenantKey = (*tenantQueuedKey)(nil)

// Tenant implements workqueue.TenantKey.
func (q tenantQueuedKey) Tenant() string { return q.tenant }

// tenantInProgressKey is an inProgressKey observed by a queue with a
// TenantFunc.
type tenantInProgressKey struct {
	*inProgressKey
	tenant string
}

var _ workqueue.TenantKey = (*tenantInProgressKey)(nil)

// Tenant implements workqueue.TenantKey.
func (o tenantInProgressKey) Tenant() string { return o.tenant }

// baseLabels returns the labels every metric emitted from this key carries.
func (q *queuedKey) baseLabels() prometheus.Labels {
	return prometheus.Labels{
		"service_name":  baseServiceName,
		"revision_name": baseRevisionName,
		"queue_name":    q.queueName,
	}
}

var _ workqueue.QueuedKey = (*queuedKey)(nil)

// waitStarts returns when a queued key's wait and its scheduled wait start,
// given the object's creation time and metadata. The wait starts at the last
// requeue if there was one, else at creation. The scheduled wait starts at the
// latest of that, the key's not-before and the time an enqueue cut a pending
// not-before short: a key enqueued with a not-before that had already passed
// was claimable only from its creation, and one whose not-before was cut
// short only from the cut.
func waitStarts(created time.Time, metadata map[string]string) (wait, scheduled time.Time) {
	wait = created
	if lastAttempted, ok := metadata[lastAttemptedKey]; ok && lastAttempted != "" {
		if lastAttemptedUnix, err := strconv.ParseInt(lastAttempted, 10, 64); err == nil {
			wait = time.Unix(lastAttemptedUnix, 0).UTC()
		}
	}
	scheduled = wait
	for _, k := range []string{notBeforeMetadataKey, notBeforeCutAtKey} {
		if v, ok := metadata[k]; ok && v != "" && v != noNotBefore {
			if t, err := time.Parse(time.RFC3339, v); err == nil && t.After(scheduled) {
				scheduled = t
			}
		}
	}
	return wait, scheduled
}

// Name implements workqueue.Key.
func (q *queuedKey) Name() string {
	return strings.TrimPrefix(q.attrs.Name, queuedPrefix)
}

// Priority implements workqueue.Key.
func (q *queuedKey) Priority() int64 {
	return q.priority
}

// Start implements workqueue.QueuedKey.
func (q *queuedKey) Start(ctx context.Context) (workqueue.OwnedInProgressKey, error) {
	claiming := time.Now()
	// We'll move from the in-progress to the queued prefix.
	srcObject := q.attrs.Name
	key := strings.TrimPrefix(srcObject, queuedPrefix)
	targetObject := fmt.Sprintf("%s%s", inProgressPrefix, key)

	waitStart, scheduledStart := waitStarts(q.attrs.Created, q.attrs.Metadata)
	waitLabels := q.baseLabels()
	waitLabels["priority_class"] = priorityClass(q.priority)
	mWaitLatency.With(waitLabels).Observe(time.Now().UTC().Sub(waitStart).Seconds())

	// The cut-short time comes from the enqueuer's clock, which may run ahead
	// of this one.
	scheduledWait := max(time.Now().UTC().Sub(scheduledStart), 0)
	schedLabels := q.baseLabels()
	schedLabels["priority_class"] = priorityClass(q.priority)
	mWaitLatencyFromScheduled.With(schedLabels).Observe(scheduledWait.Seconds())

	// Create a copier to copy the source object, and then we will delete it
	// upon success.
	copier := q.client.Object(targetObject).If(storage.Conditions{
		DoesNotExist: true,
	}).CopierFrom(q.client.Object(srcObject))

	// Preserve metadata
	copier.Metadata = q.attrs.Metadata
	if copier.Metadata == nil {
		copier.Metadata = make(map[string]string, 2)
	}
	// Set the expiration metadata to 3x the refresh interval.
	expiry := leaseExpiry(time.Now().UTC().Add(3 * RefreshInterval))
	copier.Metadata[expirationMetadataKey] = expiry.Format(time.RFC3339)
	// Record who claimed the key so observers of the queue can attribute
	// in-progress work (e.g. per-region accounting). Delete before setting so
	// an owner recorded by a previous attempt never survives a claim by a
	// queue configured without one.
	delete(copier.Metadata, ownerMetadataKey)
	if q.identity != "" {
		copier.Metadata[ownerMetadataKey] = q.identity
	}
	if att, ok := copier.Metadata[attemptsMetadataKey]; ok {
		prevAttempts, err := strconv.Atoi(att)
		if err != nil {
			clog.ErrorContextf(ctx, "Malformed attempts on %s: %v", srcObject, err)
			copier.Metadata[attemptsMetadataKey] = "1"
		} else {
			copier.Metadata[attemptsMetadataKey] = fmt.Sprint(prevAttempts + 1)
		}
	} else {
		copier.Metadata[attemptsMetadataKey] = "1"
	}
	// Never persist the not-before metadata to a running task.
	// We set it to the zero value instead of deleting it so that we can assume
	// the invariant that this key is always present and date-formatted.
	copier.Metadata[notBeforeMetadataKey] = noNotBefore
	// The not-before floor only applies to queued entries; clear it so it does
	// not leak onto the in-progress object (or, via Deadletter's verbatim copy,
	// onto dead-letter objects). RequeueWithOptions re-applies it on request.
	delete(copier.Metadata, notBeforeFloorMetadataKey)
	// Like the not-before, the time it was cut short only applies to the
	// queued entry it was measured for.
	delete(copier.Metadata, notBeforeCutAtKey)

	attrs, err := copier.Run(ctx)
	if err != nil {
		// A 412 means another dispatcher already holds in-progress/<key>; a 404
		// means it also already removed queued/<key>. Either way the key was
		// claimed by someone else and nothing is lost.
		if lostOwnership(err) {
			clog.DebugContextf(ctx, "Start: lost claim race for key %q: %v", key, err)
			mLostStartRaces.With(q.baseLabels()).Add(1)
			return nil, fmt.Errorf("%w: Run() = %w", workqueue.ErrClaimLost, err)
		}
		clog.WarnContextf(ctx, "Start: copy to in-progress failed for key %q: %v", key, err)
		return nil, fmt.Errorf("Run() = %w", err)
	}
	logHighScheduledWait(ctx, scheduledWait, q.scheduledWaitWarningThreshold, q.tenant)
	if err := q.client.Object(srcObject).Delete(ctx); err != nil {
		// The in-progress object was already created by the copy above,
		// so we proceed normally. The queued object will be cleaned up
		// on the next Enumerate when Start is called again, which will
		// fail the copy (DoesNotExist precondition) and the key will be
		// processed a second time as a result.
		clog.WarnContextf(ctx, "Failed to delete queued object %q after starting: %v (key will be processed multiple times)", srcObject, err)
	}

	oip := &inProgressKey{
		client:    q.client,
		attrs:     newKeyAttrs(attrs),
		priority:  q.priority,
		queueName: q.queueName,
	}

	// A claim that landed past its lease's stop point can't be held: the
	// heartbeat would cancel the work at once, and other consumers may
	// already see the key as orphaned. Hand the key back with the attempt
	// this claim counted refunded, so a refusal never spends its retry
	// budget. If that fails too, the orphan sweep requeues it.
	if stopBy := expiry.Add(-RefreshInterval / 2); !time.Now().Before(stopBy) {
		clog.WarnContextf(ctx, "Start: claim of key %q landed %v after its lease's stop point, requeueing it", key, time.Since(stopBy).Round(time.Millisecond))
		if err := oip.RequeueWithOptions(ctx, workqueue.Options{Priority: q.priority, RefundAttempt: true}); err != nil {
			clog.WarnContextf(ctx, "Start: requeueing key %q after a late claim failed, leaving it to the orphan sweep: %v", key, err)
		}
		return nil, fmt.Errorf("claim of key %q landed after its lease's stop point", key)
	}

	// A requeue records its time in whole seconds, before it copies the key
	// back, so the object it creates can be younger than scheduledStart.
	queued := scheduledStart
	if q.attrs.Created.After(queued) {
		queued = q.attrs.Created
	}

	// start a process to heartbeat things, and set up a context that we can
	// cancel if the heartbeat observes a loss in ownership.
	oip.startHeartbeat(workqueue.WithClaimTiming(ctx, workqueue.ClaimTiming{
		Queued: queued, Claiming: claiming, Claimed: time.Now(),
	}))

	return oip, nil
}

func logHighScheduledWait(ctx context.Context, wait, threshold time.Duration, tenant string) {
	if threshold <= 0 || wait < threshold {
		return
	}
	clog.WarnContext(ctx, "workqueue key exceeded its scheduled wait threshold",
		"event", "workqueue_scheduled_wait_high",
		"scheduled_wait_seconds", wait.Seconds(),
		"threshold_seconds", threshold.Seconds(),
		"tenant", tenant,
	)
}

type deadLetteredKey struct {
	attrs    *keyAttrs
	priority int64
}

var _ workqueue.DeadLetteredKey = (*deadLetteredKey)(nil)

// Name implements workqueue.Key.
func (d *deadLetteredKey) Name() string {
	return strings.TrimPrefix(d.attrs.Name, deadLetterPrefix)
}

// Priority implements workqueue.Key.
func (d *deadLetteredKey) Priority() int64 {
	return d.priority
}

// GetFailedTime implements workqueue.DeadLetteredKey.
func (d *deadLetteredKey) GetFailedTime() time.Time {
	if ft, ok := d.attrs.Metadata[failedTimeMetadataKey]; ok && ft != "" {
		if failedTime, err := time.Parse(time.RFC3339, ft); err == nil {
			return failedTime
		}
	}
	// Fall back to the object creation time if failed-time metadata is not available
	return d.attrs.Created
}

// GetAttempts implements workqueue.DeadLetteredKey.
func (d *deadLetteredKey) GetAttempts() int {
	if att, ok := d.attrs.Metadata[attemptsMetadataKey]; ok && att != "" {
		if attempts, err := strconv.Atoi(att); err == nil {
			return attempts
		}
	}
	return 0
}
