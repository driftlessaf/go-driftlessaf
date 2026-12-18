/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package filesink

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"chainguard.dev/driftlessaf/agents/modelrouter"
)

// The summary and its run record share a name after these prefixes. The run
// record's prefix must not start with summaryPrefix, because every summary
// reader globs eval-results-*.json and expects only summaries.
const (
	summaryPrefix   = "eval-results-"
	runRecordPrefix = "eval-run-"
)

// RunRecord is when one experiment ran and the route its agent under test
// called. [WriteSummary] writes it next to the experiment's summary, and
// [ReadRunRecord] reads it back. The route fields are empty when the writer had
// no [RouteResolver], or the resolver could not tell the route.
type RunRecord struct {
	// StartTime is when the experiment started: the summary's Timestamp.
	StartTime time.Time `json:"start_time"`
	// EndTime is when the summary was written, after the last case.
	EndTime time.Time `json:"end_time"`
	// Provider serves the agent under test, such as vertex or bedrock.
	Provider modelrouter.Provider `json:"provider,omitempty"`
	// Region is the region the agent under test called.
	Region string `json:"region,omitempty"`
	// ProviderModelID is the model ID sent to the provider, such as an
	// inference profile ARN or the provider's ID for the summary's model.
	ProviderModelID string `json:"provider_model_id,omitempty"`
}

// Route is the route that served the agent under test: the route fields of a
// [RunRecord].
type Route struct {
	Provider        modelrouter.Provider
	Region          string
	ProviderModelID string
}

// RouteResolver reports the route that served the agent under test, whose
// logical model is model. It returns false when it cannot tell, and the run
// record then leaves the route out. [WriteSummary] calls it once, after the
// last case, and only for a summary that names a model.
type RouteResolver func(model string) (Route, bool)

// newRunRecord returns the record of the experiment s summarizes, ending now,
// with the route that resolve reports.
func newRunRecord(s Summary, resolve RouteResolver, now time.Time) RunRecord {
	rec := RunRecord{StartTime: s.Timestamp, EndTime: now}
	if resolve == nil || s.Model == "" {
		return rec
	}
	if route, ok := resolve(s.Model); ok {
		rec.Provider = route.Provider
		rec.Region = route.Region
		rec.ProviderModelID = route.ProviderModelID
	}
	return rec
}

// writeRunRecord writes rec next to the summary at summaryPath.
func writeRunRecord(summaryPath string, rec RunRecord) error {
	path, err := runRecordPath(summaryPath)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal run record: %w", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write run record %q: %w", path, err)
	}
	return nil
}

// ReadRunRecord reads the run record [WriteSummary] wrote next to the summary
// at summaryPath. It returns false and no error when the summary has no run
// record, as for a summary written before run records existed.
func ReadRunRecord(summaryPath string) (RunRecord, bool, error) {
	path, err := runRecordPath(summaryPath)
	if err != nil {
		return RunRecord{}, false, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return RunRecord{}, false, nil
	}
	if err != nil {
		return RunRecord{}, false, fmt.Errorf("read run record %q: %w", path, err)
	}
	var rec RunRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return RunRecord{}, false, fmt.Errorf("parse run record %q: %w", path, err)
	}
	return rec, true, nil
}

// runRecordPath returns the path of the run record for the summary at
// summaryPath.
func runRecordPath(summaryPath string) (string, error) {
	dir, name := filepath.Split(summaryPath)
	rest, ok := strings.CutPrefix(name, summaryPrefix)
	if !ok {
		return "", fmt.Errorf("%q is not an eval summary: its name does not start with %q", summaryPath, summaryPrefix)
	}
	return filepath.Join(dir, runRecordPrefix+rest), nil
}
