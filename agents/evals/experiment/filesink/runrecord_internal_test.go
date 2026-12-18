/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package filesink

import (
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"chainguard.dev/driftlessaf/agents/modelrouter"
)

func TestNewRunRecordRoute(t *testing.T) {
	model := strings.ToLower(rand.Text())
	route := Route{
		Provider:        modelrouter.Provider(strings.ToLower(rand.Text())),
		Region:          strings.ToLower(rand.Text()),
		ProviderModelID: strings.ToLower(rand.Text()),
	}
	// resolveFor reports route for model only, and records each model it was
	// asked about.
	resolveFor := func(asked *[]string) RouteResolver {
		return func(m string) (Route, bool) {
			*asked = append(*asked, m)
			return route, m == model
		}
	}

	tests := []struct {
		name      string
		model     string
		resolver  bool
		want      RunRecord
		wantAsked []string
	}{{
		name:      "a resolver that knows the model sets the route",
		model:     model,
		resolver:  true,
		want:      RunRecord{Provider: route.Provider, Region: route.Region, ProviderModelID: route.ProviderModelID},
		wantAsked: []string{model},
	}, {
		name:      "a resolver that cannot tell leaves the route out",
		model:     "another-model",
		resolver:  true,
		wantAsked: []string{"another-model"},
	}, {
		name:     "a summary with no model is not resolved",
		resolver: true,
	}, {
		name:  "no resolver leaves the route out",
		model: model,
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
			end := start.Add(7 * time.Minute)
			tc.want.StartTime, tc.want.EndTime = start, end

			var asked []string
			var resolve RouteResolver
			if tc.resolver {
				resolve = resolveFor(&asked)
			}
			got := newRunRecord(Summary{Experiment: "exp", Model: tc.model, Timestamp: start}, resolve, end)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("newRunRecord() mismatch (-want, +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantAsked, asked); diff != "" {
				t.Errorf("models resolved (-want, +got):\n%s", diff)
			}
		})
	}
}

func TestRunRecordPath(t *testing.T) {
	tests := []struct {
		name    string
		summary string
		want    string
		wantErr bool
	}{{
		name:    "summary",
		summary: "/out/eval-results-exp-20261130-120000.json",
		want:    "/out/eval-run-exp-20261130-120000.json",
	}, {
		name:    "relative summary",
		summary: "eval-results-exp-20261130-120000.json",
		want:    "eval-run-exp-20261130-120000.json",
	}, {
		name:    "not a summary",
		summary: "/out/report.json",
		wantErr: true,
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := runRecordPath(tc.summary)
			if (err != nil) != tc.wantErr {
				t.Fatalf("runRecordPath(%q) error = %v, wantErr %t", tc.summary, err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("runRecordPath(%q): got = %q, want = %q", tc.summary, got, tc.want)
			}
		})
	}
}
