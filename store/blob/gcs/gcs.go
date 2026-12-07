/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package gcs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"chainguard.dev/driftlessaf/store/blob"
)

// Store is a GCS-backed blob store over a single bucket. The zero value is not
// usable; call New. It is safe for concurrent use — all state lives in GCS.
type Store struct {
	bucket *storage.BucketHandle
}

// New returns a Store backed by bucket.
func New(bucket *storage.BucketHandle) *Store {
	return &Store{bucket: bucket}
}

// Put writes data at name subject to cond, returning the object's new
// generation. A failed precondition (DoesNotExist against an existing object,
// or a stale GenerationMatch) is reported as blob.ErrPreconditionFailed.
func (s *Store) Put(ctx context.Context, name string, data []byte, cond blob.Cond) (blob.Gen, error) {
	return s.PutWithMetadata(ctx, name, data, nil, cond)
}

// PutWithMetadata writes a generation's bytes and custom metadata subject to
// cond. A rejected precondition preserves the existing generation.
func (s *Store) PutWithMetadata(ctx context.Context, name string, data []byte, metadata map[string]string, cond blob.Cond) (blob.Gen, error) {
	obj := s.bucket.Object(name)
	if conds, ok := conditions(cond); ok {
		obj = obj.If(conds)
	}
	w := obj.NewWriter(ctx)
	w.ContentType = "application/octet-stream"
	w.Metadata = metadata
	// The writer allocates a ChunkSize buffer up front, 16 MiB by default. A
	// chunk one byte longer than data holds all of it, so the upload is a
	// single request that the client can retry and that carries the CRC32C
	// the client computes, for GCS to check. A chunk exactly len(data) long
	// fills before the writer sees EOF and opens a resumable session instead.
	// Zero would upload in one request with no retry and no checksum sent.
	w.ChunkSize = min(len(data)+1, w.ChunkSize)
	_, writeErr := w.Write(data)
	// Always Close, and prefer its error: storage.Writer uploads asynchronously,
	// so Close carries the authoritative server response (e.g. a 412 on a failed
	// precondition) even when Write already returned a pipe-level error.
	closeErr := w.Close()
	if err := putErr(name, writeErr, closeErr); err != nil {
		return 0, err
	}
	return blob.Gen(w.Attrs().Generation), nil
}

// putErr selects the authoritative error from a Write/Close pair and wraps it:
// Close (the server's response) wins when non-nil, Write is the fallback, and
// nil means the upload committed.
func putErr(name string, writeErr, closeErr error) error {
	switch {
	case closeErr != nil:
		return fmt.Errorf("blob put %q: %w", name, mapErr(closeErr))
	case writeErr != nil:
		return fmt.Errorf("blob put %q: %w", name, mapErr(writeErr))
	default:
		return nil
	}
}

// Get returns the object's bytes and generation; ok is false (nil data, zero
// Gen, nil error) when no object exists at name.
func (s *Store) Get(ctx context.Context, name string) ([]byte, blob.Gen, bool, error) {
	r, err := s.bucket.Object(name).NewReader(ctx)
	if err != nil {
		if errors.Is(err, storage.ErrObjectNotExist) {
			return nil, 0, false, nil
		}
		return nil, 0, false, fmt.Errorf("blob get %q: %w", name, mapErr(err))
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, 0, false, fmt.Errorf("blob get %q: %w", name, mapErr(err))
	}
	return data, blob.Gen(r.Attrs.Generation), true, nil
}

// maxVersionAttempts bounds how many times GetVersion starts again when the
// object is replaced between reading its attributes and reading its bytes.
const maxVersionAttempts = 3

// GetVersion returns the object's current generation with its bytes, creation
// time and custom metadata. It reports absence as a zero Version, false and a
// nil error. It reads the attributes first and uses their generation to pin the
// download. If the generation disappears before the download, GetVersion starts
// again, up to maxVersionAttempts times. A generation without a creation time
// is an error.
func (s *Store) GetVersion(ctx context.Context, name string) (blob.Version, bool, error) {
	obj := s.bucket.Object(name)
	for range maxVersionAttempts {
		attrs, err := obj.Attrs(ctx)
		if errors.Is(err, storage.ErrObjectNotExist) {
			return blob.Version{}, false, nil
		}
		if err != nil {
			return blob.Version{}, false, fmt.Errorf("blob get version %q: %w", name, mapErr(err))
		}
		if attrs.Created.IsZero() {
			return blob.Version{}, false, fmt.Errorf("blob get version %q: generation %d has no creation time", name, attrs.Generation)
		}

		data, ok, err := readGeneration(ctx, obj, attrs.Generation)
		if err != nil {
			return blob.Version{}, false, fmt.Errorf("blob get version %q: %w", name, err)
		}
		if !ok {
			continue
		}
		metadata := attrs.Metadata
		if len(metadata) == 0 {
			metadata = nil
		}
		return blob.Version{Data: data, Gen: blob.Gen(attrs.Generation), Created: attrs.Created, Metadata: metadata}, true, nil
	}
	return blob.Version{}, false, fmt.Errorf("blob get version %q: replaced before each of %d reads", name, maxVersionAttempts)
}

// readGeneration returns the bytes of one generation of obj; ok is false when
// that generation no longer exists.
func readGeneration(ctx context.Context, obj *storage.ObjectHandle, gen int64) ([]byte, bool, error) {
	r, err := obj.Generation(gen).NewReader(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, mapErr(err)
	}
	defer r.Close()

	data, err := io.ReadAll(r)
	if err != nil {
		return nil, false, mapErr(err)
	}
	return data, true, nil
}

// Delete removes name. With ifGen == 0 the delete is unconditional; with
// ifGen > 0 it removes the object only if its generation matches. An
// unconditional delete of an absent object is reported as blob.ErrNotExist; a
// generation-conditional delete against an absent object or a differing
// generation is reported as blob.ErrPreconditionFailed.
func (s *Store) Delete(ctx context.Context, name string, ifGen blob.Gen) error {
	obj := s.bucket.Object(name)
	if ifGen != 0 {
		obj = obj.If(storage.Conditions{GenerationMatch: int64(ifGen)})
	}
	if err := mapErr(obj.Delete(ctx)); err != nil {
		// GCS returns 404 for an absent object even with GenerationMatch.
		// Its missing generation cannot satisfy the blob precondition.
		if ifGen != 0 && errors.Is(err, blob.ErrNotExist) {
			err = blob.ErrPreconditionFailed
		}
		return fmt.Errorf("blob delete %q: %w", name, err)
	}
	return nil
}

// defaultListLimit caps a List that does not set a positive limit, so a listing
// over a wide prefix never enumerates an unbounded bucket in one call.
const defaultListLimit = 100

// List returns a bounded Page of the objects whose name has the given prefix. It
// caps at limit (or defaultListLimit when limit <= 0) and sets Page.Cursor (the
// GCS page token) when more objects remain; pass that cursor back for the next
// page. Bodies are not fetched; callers read them lazily with Get.
func (s *Store) List(ctx context.Context, prefix string, limit int, cursor string) (blob.Page, error) {
	if limit <= 0 {
		limit = defaultListLimit
	}
	it := s.bucket.Objects(ctx, &storage.Query{Prefix: prefix})
	pager := iterator.NewPager(it, limit, cursor)

	var attrs []*storage.ObjectAttrs
	next, err := pager.NextPage(&attrs)
	if err != nil {
		return blob.Page{}, fmt.Errorf("blob list %q: %w", prefix, mapErr(err))
	}
	page := blob.Page{Objects: make([]blob.Object, len(attrs)), Cursor: next}
	for i, a := range attrs {
		page.Objects[i] = blob.Object{Name: a.Name, Gen: blob.Gen(a.Generation)}
	}
	return page, nil
}

// conditions translates a blob.Cond into storage.Conditions. ok is false for the
// zero Cond, so the caller skips Object.If — GCS rejects an all-zero Conditions.
// DoesNotExist takes precedence over GenerationMatch, matching blob.Cond.
func conditions(cond blob.Cond) (storage.Conditions, bool) {
	switch {
	case cond.DoesNotExist:
		return storage.Conditions{DoesNotExist: true}, true
	case cond.GenerationMatch != 0:
		return storage.Conditions{GenerationMatch: int64(cond.GenerationMatch)}, true
	default:
		return storage.Conditions{}, false
	}
}

// mapErr translates GCS client errors into the blob sentinels: not-found →
// blob.ErrNotExist, precondition-failed (a stale generation or a failed
// DoesNotExist) → blob.ErrPreconditionFailed. Other errors pass through so
// callers can retry transient failures.
//
// mapErr, isNotFound, and isPreconditionFailed duplicate the GCS error mapping
// in agents/checkpoint/gcsstore (backend.go); store/blob is the natural home to
// consolidate the copies.
func mapErr(err error) error {
	switch {
	case err == nil:
		return nil
	case isNotFound(err):
		return blob.ErrNotExist
	case isPreconditionFailed(err):
		return blob.ErrPreconditionFailed
	default:
		return err
	}
}

// isNotFound and isPreconditionFailed recognize both the HTTP client's
// googleapi.Error codes and the gRPC client's status codes, so a bucket handle
// from either storage.NewClient or storage.NewGRPCClient maps correctly.
func isNotFound(err error) bool {
	if errors.Is(err, storage.ErrObjectNotExist) {
		return true
	}
	var gerr *googleapi.Error
	if errors.As(err, &gerr) && gerr.Code == http.StatusNotFound {
		return true
	}
	return status.Code(err) == codes.NotFound
}

func isPreconditionFailed(err error) bool {
	var gerr *googleapi.Error
	if errors.As(err, &gerr) && gerr.Code == http.StatusPreconditionFailed {
		return true
	}
	return status.Code(err) == codes.FailedPrecondition
}
