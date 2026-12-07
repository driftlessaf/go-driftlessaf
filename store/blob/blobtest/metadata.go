/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package blobtest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"chainguard.dev/driftlessaf/store/blob"
)

// MetadataStore adds writes with custom metadata to [VersionStore].
type MetadataStore interface {
	VersionStore
	PutWithMetadata(ctx context.Context, name string, data []byte, metadata map[string]string, cond blob.Cond) (blob.Gen, error)
}

// RunMetadataConformance checks that writes store custom metadata with the
// bytes and that rejected writes preserve the stored version. It uses a unique
// object prefix and deletes the object it creates so tests can share a bucket.
func RunMetadataConformance(t *testing.T, newStore func() MetadataStore) {
	t.Helper()
	ctx := t.Context()
	store := newStore()
	name := fmt.Sprintf("blobtest/%d/metadata", time.Now().UnixNano())

	originalBody := []byte("request")
	originalMetadata := map[string]string{"submission": "original"}
	metadata := maps.Clone(originalMetadata)
	create := blob.Cond{DoesNotExist: true}

	gen, err := store.PutWithMetadata(ctx, name, originalBody, metadata, create)
	if err != nil {
		t.Fatalf("PutWithMetadata(create): %v", err)
	}
	t.Cleanup(func() { _ = store.Delete(context.WithoutCancel(ctx), name, 0) })
	metadata["submission"] = "retry"

	first := getVersion(t, store, name)
	want := blob.Version{Data: originalBody, Gen: gen, Created: first.Created, Metadata: originalMetadata}
	if diff := cmp.Diff(want, first); diff != "" {
		t.Fatalf("first version (-want, +got):\n%s", diff)
	}
	first.Metadata["submission"] = "local edit"

	if _, err := store.PutWithMetadata(ctx, name, originalBody, metadata, create); !errors.Is(err, blob.ErrPreconditionFailed) {
		t.Fatalf("create retry: got %v, want ErrPreconditionFailed", err)
	}
	if _, err := store.PutWithMetadata(ctx, name, originalBody, metadata, blob.Cond{GenerationMatch: gen + 1000}); !errors.Is(err, blob.ErrPreconditionFailed) {
		t.Fatalf("stale generation: got %v, want ErrPreconditionFailed", err)
	}
	if diff := cmp.Diff(want, getVersion(t, store, name)); diff != "" {
		t.Errorf("version after rejected writes (-want, +got):\n%s", diff)
	}

	secondBody := []byte("replacement")
	secondMetadata := map[string]string{"submission": "replacement"}
	replacement, err := store.PutWithMetadata(ctx, name, secondBody, secondMetadata, blob.Cond{GenerationMatch: gen})
	if err != nil {
		t.Fatalf("PutWithMetadata(match generation): %v", err)
	}
	second := getVersion(t, store, name)
	if diff := cmp.Diff(blob.Version{Data: secondBody, Gen: replacement, Created: second.Created, Metadata: secondMetadata}, second); diff != "" {
		t.Errorf("replacement version (-want, +got):\n%s", diff)
	}

	cleared, err := store.Put(ctx, name, secondBody, blob.Cond{GenerationMatch: replacement})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	third := getVersion(t, store, name)
	if diff := cmp.Diff(blob.Version{Data: secondBody, Gen: cleared, Created: third.Created}, third); diff != "" {
		t.Errorf("version written by Put (-want, +got):\n%s", diff)
	}

	empty, err := store.PutWithMetadata(ctx, name, secondBody, map[string]string{}, blob.Cond{})
	if err != nil {
		t.Fatalf("PutWithMetadata(empty map): %v", err)
	}
	last := getVersion(t, store, name)
	if diff := cmp.Diff(blob.Version{Data: secondBody, Gen: empty, Created: last.Created}, last); diff != "" {
		t.Errorf("version written with an empty map (-want, +got):\n%s", diff)
	}
}
