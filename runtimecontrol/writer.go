/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package runtimecontrol

import (
	"context"
	"errors"
	"fmt"

	"cloud.google.com/go/storage"
	"github.com/googleapis/gax-go/v2/apierror"
	"google.golang.org/grpc/codes"
)

// ErrConflict is returned when the generation precondition does not hold.
var ErrConflict = errors.New("runtimecontrol: generation precondition failed")

// Writer writes one fixed control in one fixed bucket.
type Writer struct {
	bucket  *storage.BucketHandle
	control string
}

// NewWriter returns a Writer for control in bucket.
func NewWriter(client *storage.Client, bucket, control string) *Writer {
	return &Writer{
		bucket:  client.Bucket(bucket),
		control: control,
	}
}

// Write writes rec subject to the generation precondition (ifGeneration 0
// means the object must not exist); a precondition failure returns
// ErrConflict.
func (w *Writer) Write(ctx context.Context, rec Record, ifGeneration int64) (State, error) {
	final, err := normalizeRecord(rec, w.control)
	if err != nil {
		return State{}, err
	}

	data, err := encodeRecord(final)
	if err != nil {
		return State{}, err
	}

	conds := storage.Conditions{}
	if ifGeneration == 0 {
		conds.DoesNotExist = true
	} else {
		conds.GenerationMatch = ifGeneration
	}

	ww := w.bucket.Object(objectName(w.control)).If(conds).NewWriter(ctx)
	ww.ContentType = "application/json"

	if _, err := ww.Write(data); err != nil {
		_ = ww.Close() // release the request before reporting the failure
		return State{}, writeError(w.control, err)
	}
	if err := ww.Close(); err != nil {
		return State{}, writeError(w.control, err)
	}

	return State{
		Control:    w.control,
		Enabled:    final.Enabled,
		Record:     &final,
		Generation: ww.Attrs().Generation,
		ChangedAt:  ww.Attrs().Updated,
	}, nil
}

// writeError maps an HTTP 412 or gRPC FailedPrecondition onto ErrConflict.
func writeError(control string, err error) error {
	if ae, ok := apierror.FromError(err); ok && ae.GRPCStatus().Code() == codes.FailedPrecondition {
		return fmt.Errorf("runtimecontrol: writing control %q: %w", control, ErrConflict)
	}
	return fmt.Errorf("runtimecontrol: writing control %q: %w", control, err)
}
