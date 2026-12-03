/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package runtimecontrol

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"cloud.google.com/go/storage"
	"google.golang.org/api/iterator"
)

// State is what a Read observed. Fields other than Control and Missing are
// zero when Missing.
type State struct {
	Control string
	Enabled bool
	// Missing is true when the object does not exist; absent is off, not
	// unknown.
	Missing    bool
	Record     *Record
	Generation int64
	// ChangedAt is when the observed generation was written, from GCS metadata.
	ChangedAt time.Time
}

// Reader reads one fixed control from one fixed bucket.
type Reader struct {
	bucket  *storage.BucketHandle
	control string
}

// NewReader returns a Reader for control in bucket.
func NewReader(client *storage.Client, bucket, control string) *Reader {
	return &Reader{
		bucket:  client.Bucket(bucket),
		control: control,
	}
}

// Read returns State{Missing: true}, nil for an absent object; a read or
// decode failure returns an error with State as the zero value.
func (r *Reader) Read(ctx context.Context) (State, error) {
	rd, err := r.bucket.Object(objectName(r.control)).NewReader(ctx)
	if err != nil {
		if errors.Is(err, storage.ErrObjectNotExist) {
			return r.confirmMissing(ctx)
		}
		return State{}, fmt.Errorf("runtimecontrol: reading control %q: %w", r.control, err)
	}
	defer rd.Close()

	if rd.Attrs.Size > maxBodyBytes {
		return State{}, fmt.Errorf("runtimecontrol: control %q body of %d bytes exceeds the %d byte limit", r.control, rd.Attrs.Size, maxBodyBytes)
	}

	data, err := io.ReadAll(io.LimitReader(rd, maxBodyBytes+1))
	if err != nil {
		return State{}, fmt.Errorf("runtimecontrol: reading control %q: %w", r.control, err)
	}

	rec, err := decodeRecord(data, r.control)
	if err != nil {
		return State{}, fmt.Errorf("runtimecontrol: control %q: %w", r.control, err)
	}

	return State{
		Control:    r.control,
		Enabled:    rec.Enabled,
		Record:     &rec,
		Generation: rd.Attrs.Generation,
		ChangedAt:  rd.Attrs.LastModified,
	}, nil
}

// confirmMissing tells a missing object apart from a missing bucket, which
// GCS reports identically from NewReader; a missing bucket is a read error,
// never permission to treat the control as off.
func (r *Reader) confirmMissing(ctx context.Context) (State, error) {
	_, err := r.bucket.Objects(ctx, &storage.Query{Prefix: objectName(r.control)}).Next()
	switch {
	case err == nil, errors.Is(err, iterator.Done):
		return State{Control: r.control, Missing: true}, nil
	case errors.Is(err, storage.ErrBucketNotExist):
		return State{}, fmt.Errorf("runtimecontrol: reading control %q: %w", r.control, err)
	default:
		return State{}, fmt.Errorf("runtimecontrol: confirming control %q is absent: %w", r.control, err)
	}
}

// objectName returns the object basename for control: "<control>.json".
func objectName(control string) string {
	return control + ".json"
}
