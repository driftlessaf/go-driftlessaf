//go:build withauth

/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package agenttrace_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"golang.org/x/oauth2/google"
)

type costViewTurn struct {
	input, output, cacheRead, cacheCreation int64
}

// costViewRow is one row of the cost view. A nil cost is a NULL column.
type costViewRow struct {
	PricingModel  string
	Input         *float64
	Output        *float64
	CacheRead     *float64
	CacheCreation *float64
	Total         *float64
}

// TestCostViewPricesTurns runs the cost view's SQL in BigQuery over inline
// traces, so the expected costs check the query that is deployed. The query
// reads no tables, so it scans no data.
//
// It needs application default credentials that can run BigQuery jobs in
// the project named in AGENTTRACE_COST_VIEW_PROJECT:
//
//	AGENTTRACE_COST_VIEW_PROJECT=<project> go test -tags withauth -run TestCostViewPricesTurns ./agents/agenttrace
func TestCostViewPricesTurns(t *testing.T) {
	project := os.Getenv("AGENTTRACE_COST_VIEW_PROJECT")
	if project == "" {
		t.Skip("set AGENTTRACE_COST_VIEW_PROJECT to a project that can run BigQuery jobs to check the cost view")
	}

	tests := []struct {
		name  string
		model string
		turns []costViewTurn
		want  costViewRow
	}{{
		name:  "gemini subtracts cached input",
		model: "gemini-2.5-pro",
		turns: []costViewTurn{{input: 1000, output: 100, cacheRead: 800, cacheCreation: 500}},
		want:  costs("gemini-2.5-pro", 0.00025, 0.001, 0.0001, 0.000625),
	}, {
		name:  "gemini generation selects its tier from the reported input",
		model: "gemini-2.5-pro",
		turns: []costViewTurn{{input: 250001, output: 100, cacheRead: 200000, cacheCreation: 1000}},
		want:  costs("gemini-2.5-pro", 0.1250025, 0.0015, 0.05, 0.00125),
	}, {
		name:  "gemini cache creation selects its tier from the tokens written",
		model: "gemini-2.5-pro",
		turns: []costViewTurn{{input: 200000, output: 100, cacheRead: 150000, cacheCreation: 250001}},
		want:  costs("gemini-2.5-pro", 0.0625, 0.001, 0.01875, 0.6250025),
	}, {
		name:  "a turn that only writes the cache is priced at the input rate",
		model: "gemini-2.5-pro",
		turns: []costViewTurn{{cacheCreation: 1000}},
		want:  costs("gemini-2.5-pro", 0, 0, 0, 0.00125),
	}, {
		name:  "gemini cached input never makes uncached input negative",
		model: "gemini-2.5-pro",
		turns: []costViewTurn{{input: 100, cacheRead: 200}},
		want:  costs("gemini-2.5-pro", 0, 0, 0.000025, 0),
	}, {
		name:  "claude selects its tier from all input categories",
		model: "claude-sonnet-4-5",
		turns: []costViewTurn{{input: 100000, output: 100, cacheRead: 100000, cacheCreation: 1}},
		want:  costs("claude-sonnet-4-5", 0.6, 0.00225, 0.06, 0.0000075),
	}, {
		name:  "claude below the large context tier",
		model: "claude-sonnet-4-5",
		turns: []costViewTurn{{input: 1000, output: 100, cacheRead: 2000, cacheCreation: 400}},
		want:  costs("claude-sonnet-4-5", 0.003, 0.0015, 0.0006, 0.0015),
	}, {
		name:  "turns are priced per call and summed",
		model: "gemini-2.5-flash",
		turns: []costViewTurn{{input: 1000, output: 10, cacheRead: 600}, {input: 2000, output: 20}},
		want:  costs("gemini-2.5-flash", 0.00072, 0.000075, 0.000018, 0),
	}, {
		name:  "gemini 3.5 flash-lite",
		model: "gemini-3.5-flash-lite",
		turns: []costViewTurn{{input: 1000, output: 100, cacheRead: 800, cacheCreation: 500}},
		want:  costs("gemini-3.5-flash-lite", 0.00006, 0.00025, 0.000024, 0.00015),
	}, {
		name:  "gemini 3.6 flash",
		model: "gemini-3.6-flash",
		turns: []costViewTurn{{input: 1000, output: 100, cacheRead: 800, cacheCreation: 500}},
		want:  costs("gemini-3.6-flash", 0.0003, 0.00075, 0.00012, 0.00075),
	}, {
		name:  "gemini 4 writes to the cache at 1.25x input",
		model: "gemini-4-hydrogen",
		turns: []costViewTurn{{input: 1000, output: 100, cacheRead: 800, cacheCreation: 500}},
		want:  costs("gemini-4-hydrogen", 0.0003, 0.00075, 0.00006, 0.0009375),
	}, {
		name:  "a trace without turns has no cost",
		model: "gemini-2.5-pro",
		want:  costViewRow{PricingModel: "gemini-2.5-pro"},
	}}

	query, err := os.ReadFile("cost-view/iac/sql/agent_trace_costs.sql")
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	sources := make([]string, 0, len(tests))
	for _, tt := range tests {
		sources = append(sources, costViewSource(tt.name, tt.model, tt.turns))
	}
	view := strings.Replace(string(query), "`${project_id}.${dataset_id}.${source_table_id}`",
		"(SELECT * FROM UNNEST(["+strings.Join(sources, ",\n")+"]))", 1)

	got := runCostViewQuery(t, project, "SELECT case_name, pricing_model, input_cost_usd, output_cost_usd, cache_read_cost_usd, cache_creation_cost_usd, total_cost_usd FROM ("+view+")")

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if diff := cmp.Diff(tt.want, got[tt.name], cmpopts.EquateApprox(0, 1e-12)); diff != "" {
				t.Errorf("cost view row (-want +got):\n%s", diff)
			}
		})
	}
}

// runCostViewQuery runs query through BigQuery's jobs.query REST method and
// returns its rows keyed by case name. The columns must be selected in
// costViewRow's order, after case_name.
func runCostViewQuery(t *testing.T, project, query string) map[string]costViewRow {
	t.Helper()

	client, err := google.DefaultClient(t.Context(), "https://www.googleapis.com/auth/bigquery")
	if err != nil {
		t.Fatalf("google.DefaultClient: %v", err)
	}

	body, err := json.Marshal(map[string]any{"query": query, "useLegacySql": false, "timeoutMs": 120000})
	if err != nil {
		t.Fatalf("encoding the query: %v", err)
	}
	endpoint := "https://bigquery.googleapis.com/bigquery/v2/projects/" + url.PathEscape(project) + "/queries"
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("building the request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("running the cost view: %v", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading the response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("running the cost view: %s: %s", resp.Status, data)
	}

	var result struct {
		JobComplete bool `json:"jobComplete"`
		Rows        []struct {
			F []struct {
				V *string `json:"v"`
			} `json:"f"`
		} `json:"rows"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("decoding the response: %v", err)
	}
	if !result.JobComplete {
		t.Fatal("the cost view query did not complete within the timeout")
	}

	rows := make(map[string]costViewRow, len(result.Rows))
	for _, r := range result.Rows {
		if len(r.F) != 7 || r.F[0].V == nil {
			t.Fatalf("unexpected row shape: %+v", r)
		}
		cost := func(i int) *float64 {
			if r.F[i].V == nil {
				return nil
			}
			v, err := strconv.ParseFloat(*r.F[i].V, 64)
			if err != nil {
				t.Fatalf("parsing column %d %q: %v", i, *r.F[i].V, err)
			}
			return &v
		}
		row := costViewRow{Input: cost(2), Output: cost(3), CacheRead: cost(4), CacheCreation: cost(5), Total: cost(6)}
		if r.F[1].V != nil {
			row.PricingModel = *r.F[1].V
		}
		rows[*r.F[0].V] = row
	}

	return rows
}

// costs returns the expected row for a priced trace. The total is the sum of
// the four components.
func costs(pricingModel string, input, output, cacheRead, cacheCreation float64) costViewRow {
	total := input + output + cacheRead + cacheCreation
	return costViewRow{
		PricingModel:  pricingModel,
		Input:         &input,
		Output:        &output,
		CacheRead:     &cacheRead,
		CacheCreation: &cacheCreation,
		Total:         &total,
	}
}

// costViewSource returns one source-table row as a SQL literal, with the turn
// fields the view reads.
func costViewSource(name, model string, turns []costViewTurn) string {
	provider := "gcp.vertex_ai"
	if strings.HasPrefix(model, "claude-") {
		provider = "anthropic"
	}

	literals := make([]string, 0, len(turns))
	for _, turn := range turns {
		literals = append(literals, fmt.Sprintf(
			"STRUCT(%d AS input_tokens, %d AS output_tokens, %d AS cache_read_tokens, %d AS cache_creation_tokens, CAST(NULL AS INT64) AS cache_ttl_seconds, '' AS system, %q AS provider, '' AS logical_model)",
			turn.input, turn.output, turn.cacheRead, turn.cacheCreation, provider))
	}

	return fmt.Sprintf(
		"STRUCT(%q AS case_name, %q AS model, ARRAY<STRUCT<input_tokens INT64, output_tokens INT64, cache_read_tokens INT64, cache_creation_tokens INT64, cache_ttl_seconds INT64, system STRING, provider STRING, logical_model STRING>>[%s] AS turns)",
		name, model, strings.Join(literals, ", "))
}
