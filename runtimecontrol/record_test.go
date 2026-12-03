/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package runtimecontrol

import (
	"strings"
	"testing"
)

const testControl = "approver-bot.stereo.auto_merge"

func TestDecodeRecord(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		control     string
		wantErr     string
		wantEnabled bool
		want        *Record // set to check the full decoded record, not just Enabled
	}{
		{
			name:    "valid",
			body:    `{"schema":1,"control":"` + testControl + `","enabled":true,"reason":"Pilot resumed","changed_by":"someone@chainguard.dev"}`,
			control: testControl,
			want: &Record{
				Schema:    schemaV1,
				Control:   testControl,
				Enabled:   true,
				Reason:    "Pilot resumed",
				ChangedBy: "someone@chainguard.dev",
			},
		},
		{
			name:    "malformed json",
			body:    `{"schema":1,`,
			control: testControl,
			wantErr: "decoding record",
		},
		{
			name:    "unknown field",
			body:    `{"schema":1,"control":"` + testControl + `","enabled":true,"reason":"x","bogus":"field"}`,
			control: testControl,
			wantErr: "decoding record",
		},
		{
			name:    "changed_at is now an unknown field",
			body:    `{"schema":1,"control":"` + testControl + `","enabled":true,"reason":"x","changed_at":"2026-09-29T09:14:00Z"}`,
			control: testControl,
			wantErr: "decoding record",
		},
		{
			name:    "unknown schema",
			body:    `{"schema":2,"control":"` + testControl + `","enabled":true,"reason":"x"}`,
			control: testControl,
			wantErr: "unknown schema",
		},
		{
			name:    "missing enabled",
			body:    `{"schema":1,"control":"` + testControl + `","reason":"x"}`,
			control: testControl,
			wantErr: `missing required field "enabled"`,
		},
		{
			name:    "empty reason",
			body:    `{"schema":1,"control":"` + testControl + `","enabled":true,"reason":""}`,
			control: testControl,
			wantErr: "reason is required",
		},
		{
			name:    "enabled explicit false is not missing",
			body:    `{"schema":1,"control":"` + testControl + `","enabled":false,"reason":"x"}`,
			control: testControl,
		},
		{
			name:    "control name mismatch",
			body:    `{"schema":1,"control":"some-other-control","enabled":true,"reason":"x"}`,
			control: testControl,
			wantErr: "does not match expected control",
		},
		{
			name:    "oversized body",
			body:    `{"schema":1,"control":"` + testControl + `","enabled":true,"reason":"` + strings.Repeat("x", maxBodyBytes) + `"}`,
			control: testControl,
			wantErr: "exceeds the",
		},
		{
			// A trailing '}' is the one input Decoder.More misreads as
			// end-of-input.
			name:    "trailing data",
			body:    `{"schema":1,"control":"` + testControl + `","enabled":true,"reason":"x"}}`,
			control: testControl,
			wantErr: "trailing data",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec, err := decodeRecord([]byte(tt.body), tt.control)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("decodeRecord() = %+v, nil, want error containing %q", rec, tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("decodeRecord() error = %q, want it to contain %q", err.Error(), tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("decodeRecord() = _, %v, want nil error", err)
			}
			if tt.want != nil {
				if rec != *tt.want {
					t.Errorf("decodeRecord() = %+v, want %+v", rec, *tt.want)
				}
				return
			}
			if rec.Enabled != tt.wantEnabled {
				t.Errorf("rec.Enabled = %v, want %v", rec.Enabled, tt.wantEnabled)
			}
		})
	}
}
