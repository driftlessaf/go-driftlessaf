/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpeventsreconciler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"chainguard.dev/driftlessaf/agents/toolcall/mcpevents"
	"chainguard.dev/driftlessaf/store/blob"
	"github.com/chainguard-dev/clog"
)

// Store keeps the state of subscriptions. The backends of
// [chainguard.dev/driftlessaf/store/blob] implement it: [blob.Mem] for tests,
// and the one in its gcs subpackage.
//
// The reconciler stores each subscription in an object named
// "mcpevents/<key>". Reconcilers that share a bucket need different keys.
type Store interface {
	Get(ctx context.Context, name string) (data []byte, gen blob.Gen, ok bool, err error)
	Put(ctx context.Context, name string, data []byte, cond blob.Cond) (blob.Gen, error)
}

var _ Store = (*blob.Mem)(nil)

const (
	// maxSeen is how many event IDs the state of a subscription keeps.
	maxSeen = 256
	// maxCursorBytes bounds the cursor, which the server chooses.
	maxCursorBytes = 16 << 10
)

// state is what the store keeps for one subscription.
type state struct {
	// Subscription is the digest of the event type and arguments that the
	// rest belongs to.
	Subscription string `json:"subscription"`
	// Cursor is the position of the next poll. It is nil for an event type
	// that has no replay.
	Cursor *string `json:"cursor,omitempty"`
	// Seen holds hashes of the last event IDs, oldest first.
	Seen []string `json:"seen,omitempty"`
}

// saved is a state and the generation of the object it was read from or
// written to. The generation is zero when there is no object.
type saved struct {
	state
	gen blob.Gen
}

func objectName(key string) string { return "mcpevents/" + key }

// load reads the state of the subscription key, whose digest is digest. It
// reports fresh when there is no state for that digest: on the first run, when
// the configuration changed, or when the object is not readable.
func (r *Reconciler) load(ctx context.Context, key, digest string) (s saved, fresh bool, err error) {
	data, gen, ok, err := r.store.Get(ctx, objectName(key))
	if err != nil {
		return saved{}, false, fmt.Errorf("load state: %w", err)
	}
	if !ok {
		return saved{Subscription: digest}, true, nil
	}
	if err := json.Unmarshal(data, &s.state); err != nil {
		clog.WarnContextf(ctx, "State of subscription %q is not readable, starting over: %v", key, err)
	} else if s.Subscription == digest {
		s.gen = gen
		return s, false, nil
	}
	return saved{Subscription: digest, gen: gen}, true, nil
}

// save replaces the state that prev was read from. It fails if another attempt
// replaced it first, so an attempt that lost its lease cannot move the cursor
// back.
func (r *Reconciler) save(ctx context.Context, key string, prev blob.Gen, next state) (saved, error) {
	data, err := json.Marshal(next)
	if err != nil {
		return saved{}, fmt.Errorf("encode state: %w", err)
	}
	gen, err := r.store.Put(ctx, objectName(key), data, blob.Cond{DoesNotExist: prev == 0, GenerationMatch: prev})
	if errors.Is(err, blob.ErrPreconditionFailed) {
		return saved{}, fmt.Errorf("save state: another attempt saved it first: %w", err)
	}
	if err != nil {
		return saved{}, fmt.Errorf("save state: %w", err)
	}
	return saved{state: next, gen: gen}, nil
}

// digest identifies the subscription to event with args. A cursor is valid for
// that subscription only.
func digest(event string, args map[string]any) (string, error) {
	data, err := json.Marshal(struct {
		Event     string         `json:"event"`
		Arguments map[string]any `json:"arguments,omitempty"`
	}{event, args})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// unseen returns the events whose ID is not in seen, and seen with their IDs
// added. It keeps an event without an ID. seen holds hashes, because the server
// chooses the length of an ID.
func unseen(events []*mcpevents.Occurrence, seen []string) ([]*mcpevents.Occurrence, []string) {
	known := make(map[string]struct{}, len(seen)+len(events))
	for _, h := range seen {
		known[h] = struct{}{}
	}
	fresh := make([]*mcpevents.Occurrence, 0, len(events))
	seen = slices.Clone(seen)
	for _, e := range events {
		if e.EventID == "" {
			fresh = append(fresh, e)
			continue
		}
		sum := sha256.Sum256([]byte(e.EventID))
		h := hex.EncodeToString(sum[:16])
		if _, ok := known[h]; ok {
			continue
		}
		known[h] = struct{}{}
		fresh = append(fresh, e)
		seen = append(seen, h)
	}
	return fresh, seen[max(0, len(seen)-maxSeen):]
}
