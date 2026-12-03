/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package runtimecontrol

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
)

const (
	// schemaV1 is the only Record.Schema value this package understands.
	schemaV1 = 1

	// maxBodyBytes bounds a control object's JSON body, read or written.
	maxBodyBytes = 4 * 1024

	// maxReasonBytes bounds Record.Reason.
	maxReasonBytes = 512
)

// Record is a control object's body. GCS's object generation is the
// concurrency authority and is deliberately not a field here; when a
// generation was written is State.ChangedAt, from the object's own GCS
// metadata, not this body.
type Record struct {
	Schema  int    `json:"schema"`
	Control string `json:"control"`
	Enabled bool   `json:"enabled"`
	Reason  string `json:"reason"`
	// ChangedBy is display-only: GCS Data Access audit logs are the
	// authoritative record of who wrote a generation.
	ChangedBy string `json:"changed_by"`
}

// wireRecord mirrors Record for JSON decoding, with Enabled as a pointer so
// a strict decode can tell "false" from "absent".
type wireRecord struct {
	Schema    int    `json:"schema"`
	Control   string `json:"control"`
	Enabled   *bool  `json:"enabled"`
	Reason    string `json:"reason"`
	ChangedBy string `json:"changed_by"`
}

// decodeRecord strictly decodes a control object's body for wantControl.
func decodeRecord(data []byte, wantControl string) (Record, error) {
	if len(data) > maxBodyBytes {
		return Record{}, fmt.Errorf("runtimecontrol: record body of %d bytes exceeds the %d byte limit", len(data), maxBodyBytes)
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()

	var wire wireRecord
	if err := dec.Decode(&wire); err != nil {
		return Record{}, fmt.Errorf("runtimecontrol: decoding record: %w", err)
	}
	// dec.More misreads a trailing '}' or ']' as end-of-input; check the
	// raw remaining bytes instead.
	if rest := data[dec.InputOffset():]; len(bytes.TrimSpace(rest)) > 0 {
		return Record{}, errors.New("runtimecontrol: record body has trailing data after the JSON object")
	}

	if wire.Schema != schemaV1 {
		return Record{}, fmt.Errorf("runtimecontrol: unknown schema %d", wire.Schema)
	}
	if wire.Enabled == nil {
		return Record{}, fmt.Errorf("runtimecontrol: record is missing required field %q", "enabled")
	}
	if wire.Reason == "" {
		return Record{}, errors.New("runtimecontrol: reason is required")
	}
	if wire.Control != wantControl {
		return Record{}, fmt.Errorf("runtimecontrol: record control %q does not match expected control %q", wire.Control, wantControl)
	}

	return Record{
		Schema:    wire.Schema,
		Control:   wire.Control,
		Enabled:   *wire.Enabled,
		Reason:    wire.Reason,
		ChangedBy: wire.ChangedBy,
	}, nil
}

// normalizeRecord fills in rec's Control and Schema defaults and validates it.
func normalizeRecord(rec Record, control string) (Record, error) {
	rec.Control = cmp.Or(rec.Control, control)
	if rec.Control != control {
		return Record{}, fmt.Errorf("runtimecontrol: record control %q does not match writer control %q", rec.Control, control)
	}

	rec.Schema = cmp.Or(rec.Schema, schemaV1)
	if rec.Schema != schemaV1 {
		return Record{}, fmt.Errorf("runtimecontrol: unknown schema %d", rec.Schema)
	}

	if rec.Reason == "" {
		return Record{}, errors.New("runtimecontrol: reason is required on write")
	}
	if len(rec.Reason) > maxReasonBytes {
		return Record{}, fmt.Errorf("runtimecontrol: reason of %d bytes exceeds the %d byte limit", len(rec.Reason), maxReasonBytes)
	}

	return rec, nil
}

// encodeRecord marshals an already-normalized Record.
func encodeRecord(rec Record) ([]byte, error) {
	data, err := json.Marshal(wireRecord{
		Schema:    rec.Schema,
		Control:   rec.Control,
		Enabled:   &rec.Enabled,
		Reason:    rec.Reason,
		ChangedBy: rec.ChangedBy,
	})
	if err != nil {
		return nil, fmt.Errorf("runtimecontrol: marshaling record: %w", err)
	}
	if len(data) > maxBodyBytes {
		return nil, fmt.Errorf("runtimecontrol: encoded record of %d bytes exceeds the %d byte limit", len(data), maxBodyBytes)
	}
	return data, nil
}
