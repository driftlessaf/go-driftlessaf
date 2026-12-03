/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package runtimecontrol

import (
	"errors"
	"net/http"
	"testing"

	"google.golang.org/api/googleapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The gRPC path here is not reachable through the fake-GCS-backed tests
// elsewhere in this package, which only exercise the HTTP transport.
func TestWriteError_MapsBothTransports(t *testing.T) {
	tests := []struct {
		name         string
		err          error
		wantConflict bool
	}{
		{
			name:         "http precondition failed",
			err:          &googleapi.Error{Code: http.StatusPreconditionFailed},
			wantConflict: true,
		},
		{
			name:         "grpc failed precondition",
			err:          status.Error(codes.FailedPrecondition, "generation mismatch"),
			wantConflict: true,
		},
		{
			name: "other error is not a conflict",
			err:  errors.New("boom"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := writeError(testControl, tt.err)
			if is := errors.Is(got, ErrConflict); is != tt.wantConflict {
				t.Errorf("errors.Is(writeError(...), ErrConflict) = %v, want %v (err: %v)", is, tt.wantConflict, got)
			}
		})
	}
}
