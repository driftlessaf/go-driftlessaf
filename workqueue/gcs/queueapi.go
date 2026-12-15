/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package gcs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/storage"
	"github.com/chainguard-dev/clog"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"

	"chainguard.dev/driftlessaf/workqueue"
)

var _ workqueue.QueueServiceBackend = (*wq)(nil)

// defaultListPageSize is the page size of a ListKeys that asks for none.
const defaultListPageSize = 100

// Enqueue implements workqueue.QueueServiceBackend.
func (w *wq) Enqueue(ctx context.Context, key string, opts workqueue.Options) (workqueue.EnqueueResponse_Result, error) {
	writer := w.client.Object(fmt.Sprintf("%s%s", queuedPrefix, key)).If(storage.Conditions{
		DoesNotExist: true,
	}).NewWriter(ctx)
	// The object is empty. The default ChunkSize makes every Writer allocate a
	// 16 MiB upload buffer up front, which a busy ingress multiplies by its
	// request concurrency. The minimum still buffers the payload, which the
	// client needs to retry a transient failure; zero would turn those off.
	writer.ChunkSize = googleapi.MinUploadChunkSize

	writer.Metadata = map[string]string{
		priorityMetadataKey: formatPriority(opts.Priority),
	}
	writer.Metadata[notBeforeMetadataKey] = opts.NotBefore.UTC().Format(time.RFC3339)
	if opts.NotBeforeFloor {
		writer.Metadata[notBeforeFloorMetadataKey] = notBeforeFloorValue
	}

	mAddedKeys.With(w.baseLabels()).Add(1)

	if _, err := writer.Write([]byte("")); err != nil {
		clog.WarnContextf(ctx, "Queue: Write failed for key %q: %v", key, err)
		return workqueue.EnqueueResponse_RESULT_UNSPECIFIED, fmt.Errorf("Write() = %w", err)
	}
	exists, err := checkPreconditionFailedOk(writer.Close())
	switch {
	case err != nil:
		clog.WarnContextf(ctx, "Queue: Close failed for key %q: %v", key, err)
		return workqueue.EnqueueResponse_RESULT_UNSPECIFIED, fmt.Errorf("Close() = %w", err)
	case !exists:
		return workqueue.EnqueueResponse_QUEUED, nil
	}

	clog.DebugContextf(ctx, "Key %q already exists", key)
	mDedupedKeys.With(w.baseLabels()).Add(1)
	if err := updateMetadata(ctx, w.client, key, writer.Metadata, true); err != nil {
		if errors.Is(err, storage.ErrObjectNotExist) {
			clog.InfoContextf(ctx, "Key %q was deleted before we could fetch the duplicate, recursing.", key)
			return w.Enqueue(ctx, key, opts)
		}
		return workqueue.EnqueueResponse_RESULT_UNSPECIFIED, fmt.Errorf("updateMetadata() = %w", err)
	}
	return workqueue.EnqueueResponse_MERGED, nil
}

// ListKeys implements workqueue.QueueServiceBackend.
//
// Each requested state is listed separately, in name order after the page
// token, with at most a page of keys from each. The page is the first page
// size of the keys they hold together, so a key that a state didn't list yet
// sorts after it and comes on a later page. A key in several states takes the
// first of them in the order Get looks it up in.
func (w *wq) ListKeys(ctx context.Context, req *workqueue.ListKeysRequest) (*workqueue.ListKeysResponse, error) {
	// QueueServer refuses sizes outside 0 to 1000, but a direct caller may not.
	pageSize := min(cmp.Or(max(int(req.GetPageSize()), 0), defaultListPageSize), maxPageSize)

	states := make(map[string]*workqueue.KeyState, pageSize)
	more := false
	for _, prefix := range requestedPrefixes(req.GetStates()) {
		page, truncated, err := w.listPage(ctx, prefix, req.GetKeyPrefix(), req.GetPageToken(), pageSize)
		if err != nil {
			return nil, err
		}
		more = more || truncated
		for _, attrs := range page {
			key := strings.TrimPrefix(attrs.Name, prefix)
			if _, ok := states[key]; !ok {
				states[key] = keyState(key, prefix, objectAttrsOf(attrs))
			}
		}
	}

	keys := slices.Sorted(maps.Keys(states))
	resp := &workqueue.ListKeysResponse{}
	if len(keys) > pageSize {
		keys = keys[:pageSize]
		more = true
	}
	if more {
		resp.NextPageToken = keys[len(keys)-1]
	}
	resp.Keys = make([]*workqueue.KeyState, 0, len(keys))
	for _, key := range keys {
		resp.Keys = append(resp.Keys, states[key])
	}
	return resp, nil
}

// requestedPrefixes returns the object prefixes of states in the order Get
// looks a key up in, or every prefix when states is empty.
func requestedPrefixes(states []workqueue.KeyState_Status) []string {
	if len(states) == 0 {
		return statePrefixes
	}
	prefixes := make([]string, 0, len(statePrefixes))
	for _, prefix := range statePrefixes {
		if slices.Contains(states, prefixStatus[prefix]) {
			prefixes = append(prefixes, prefix)
		}
	}
	return prefixes
}

// prefixStatus is the status of a key with an object under each prefix.
var prefixStatus = map[string]workqueue.KeyState_Status{
	inProgressPrefix: workqueue.KeyState_IN_PROGRESS,
	queuedPrefix:     workqueue.KeyState_QUEUED,
	deadLetterPrefix: workqueue.KeyState_DEAD_LETTER,
}

// listPage lists up to n objects under prefix whose key starts with keyPrefix
// and sorts after after, and reports whether there are more.
func (w *wq) listPage(ctx context.Context, prefix, keyPrefix, after string, n int) ([]*storage.ObjectAttrs, bool, error) {
	q := &storage.Query{Prefix: prefix + keyPrefix}
	if after != "" {
		q.StartOffset = prefix + after
	}
	if err := q.SetAttrSelection([]string{"Name", "Created", "Metadata"}); err != nil {
		return nil, false, fmt.Errorf("SetAttrSelection() = %w", err)
	}
	iter := w.client.Objects(ctx, q)
	iter.PageInfo().MaxSize = min(n+1, maxPageSize)

	page := make([]*storage.ObjectAttrs, 0, n)
	for {
		attrs, err := iter.Next()
		switch {
		case errors.Is(err, iterator.Done):
			return page, false, nil
		case err != nil:
			return nil, false, fmt.Errorf("listing %s: %w", prefix, err)
		}
		if after != "" && attrs.Name == prefix+after {
			// StartOffset is inclusive, and the previous page ended here.
			continue
		}
		if len(page) == n {
			return page, true, nil
		}
		page = append(page, attrs)
	}
}
