/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package linearreconciler

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// recordingServer answers each GraphQL request with the next of pages and
// records the variables each request carried.
func recordingServer(t *testing.T, pages ...string) (*Client, *[]map[string]any) {
	t.Helper()

	var gotVars []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Variables map[string]any `json:"variables"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("unmarshal request: %v", err)
		}
		gotVars = append(gotVars, req.Variables)
		if len(gotVars) > len(pages) {
			t.Errorf("request %d: only %d responses are scripted", len(gotVars), len(pages))
			http.Error(w, "unexpected request", http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		if _, err := io.WriteString(w, pages[len(gotVars)-1]); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	return NewClientWithAPIKey("lin_api_test").WithEndpoint(srv.URL), &gotVars
}

func TestSearchIssues_PaginatesEveryTeamAndState(t *testing.T) {
	c, gotVars := recordingServer(t,
		`{"data":{"issues":{"nodes":[
			{"id":"i1","identifier":"SEC-1","title":"a (Incident 7)","state":{"name":"Done","type":"completed"}}
		],"pageInfo":{"hasNextPage":true,"endCursor":"cursor-1"}}}}`,
		`{"data":{"issues":{"nodes":[
			{"id":"i2","identifier":"OPS-2","title":"b (Incident 7)","state":{"name":"Triage","type":"triage"}}
		],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}`,
	)

	issues, err := c.SearchIssues(t.Context(), SearchIssuesOptions{TitleContains: "(Incident 7)"})
	if err != nil {
		t.Fatalf("SearchIssues: %v", err)
	}

	got := make([]string, 0, len(issues))
	for _, i := range issues {
		got = append(got, i.Identifier)
	}
	if diff := cmp.Diff([]string{"SEC-1", "OPS-2"}, got); diff != "" {
		t.Errorf("identifiers (-want +got):\n%s", diff)
	}

	if got, want := len(*gotVars), 2; got != want {
		t.Fatalf("request count: got = %d, want = %d", got, want)
	}
	// A team or state clause would hide the moved and closed issues the
	// search exists to find, so the filter is the title clause alone.
	want := map[string]any{
		"filter": map[string]any{"title": map[string]any{"containsIgnoreCase": "(Incident 7)"}},
	}
	if diff := cmp.Diff(want, (*gotVars)[0]); diff != "" {
		t.Errorf("first request variables (-want +got):\n%s", diff)
	}
	if got, want := (*gotVars)[1]["after"], "cursor-1"; got != want {
		t.Errorf("second request after cursor: got = %v, want = %q", got, want)
	}
}

func TestSearchIssues_RequiresTitleContains(t *testing.T) {
	for _, tc := range []struct {
		name          string
		titleContains string
	}{
		{name: "empty", titleContains: ""},
		{name: "space", titleContains: " "},
		{name: "whitespace", titleContains: "\t\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, gotVars := recordingServer(t)

			if _, err := c.SearchIssues(t.Context(), SearchIssuesOptions{TitleContains: tc.titleContains}); err == nil {
				t.Fatalf("SearchIssues(TitleContains: %q): got nil error, want one", tc.titleContains)
			}
			if got := len(*gotVars); got != 0 {
				t.Errorf("requests sent: got = %d, want = 0", got)
			}
		})
	}
}

// A dedup caller would read a partial list as "not filed yet", so paging that
// never ends, or cannot continue, is an error with no issues.
func TestSearchIssues_StopsEndlessPaging(t *testing.T) {
	page := func(cursor string) string {
		return fmt.Sprintf(`{"data":{"issues":{"nodes":[{"id":"i-%s"}],"pageInfo":{"hasNextPage":true,"endCursor":%q}}}}`, cursor, cursor)
	}

	endless := make([]string, 0, searchIssuesMaxPages)
	for i := range searchIssuesMaxPages {
		endless = append(endless, page(fmt.Sprintf("cursor-%d", i)))
	}

	for _, tc := range []struct {
		name         string
		pages        []string
		wantRequests int
	}{
		{name: "more pages than the cap", pages: endless, wantRequests: searchIssuesMaxPages},
		{name: "repeated cursor", pages: []string{page("cursor-1"), page("cursor-1")}, wantRequests: 2},
		{name: "next page with no cursor", pages: []string{page("")}, wantRequests: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, gotVars := recordingServer(t, tc.pages...)

			issues, err := c.SearchIssues(t.Context(), SearchIssuesOptions{TitleContains: "x"})
			if err == nil {
				t.Fatal("SearchIssues: got nil error, want one")
			}
			if issues != nil {
				t.Errorf("issues: got = %d, want = nil", len(issues))
			}
			if got := len(*gotVars); got != tc.wantRequests {
				t.Errorf("request count: got = %d, want = %d", got, tc.wantRequests)
			}
		})
	}
}

func TestSearchIssues_GraphQLError(t *testing.T) {
	c, _ := recordingServer(t, `{"errors":[{"message":"boom"}]}`)

	if _, err := c.SearchIssues(t.Context(), SearchIssuesOptions{TitleContains: "x"}); err == nil {
		t.Fatal("SearchIssues: got nil error from a GraphQL error response, want one")
	}
}

// Linear omits archived issues unless the query sets includeArchived. The
// createdAt ordering is pinned for the reason ListTeamIssues gives.
func TestSearchIssues_Query(t *testing.T) {
	query := captureQuery(t, listIssuesResponse, func(c *Client) error {
		_, err := c.SearchIssues(t.Context(), SearchIssuesOptions{TitleContains: "x"})
		return err
	})
	if want := "orderBy: createdAt, includeArchived: true)"; !strings.Contains(query, want) {
		t.Errorf("search query does not contain %q\n---\n%s", want, query)
	}
}
