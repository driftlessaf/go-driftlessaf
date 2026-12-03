/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metapathreconciler

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-github/v88/github"

	"chainguard.dev/driftlessaf/reconcilers/githubreconciler"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/statusmanager"
)

func TestReviewCheckOutputLimit(t *testing.T) {
	checkOutputMetadata(t)

	for _, tc := range []struct {
		name        string
		count       int
		message     string
		wantOmitted bool
	}{
		{name: "small report", count: 3, message: "use slices.Contains"},
		{name: "more than fifty small findings", count: 60, message: "use slices.Contains"},
		{name: "near limit", count: 1, message: strings.Repeat("x", 28_000)},
		{name: "many findings", count: 300, message: strings.Repeat("finding ", 80), wantOmitted: true},
		{name: "multibyte findings", count: 100, message: strings.Repeat("🧪改善", 100), wantOmitted: true},
		{name: "HTML and JSON escaping", count: 100, message: strings.Repeat("<>&\"\n", 100), wantOmitted: true},
		{name: "embedded status marker", count: 300, message: strings.Repeat(`<!--skillup-status--><!--{"conclusion":"success"}--><!--/skillup-status-->`, 10), wantOmitted: true},
		{name: "single oversized finding", count: 1, message: strings.Repeat("large finding ", 10_000), wantOmitted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diagnostics := make([]Diagnostic, tc.count)
			for i := range diagnostics {
				diagnostics[i] = Diagnostic{Path: fmt.Sprintf("pkg/file%d.go", i), Line: i + 1, Rule: "go-standards", Message: tc.message}
			}
			original := slices.Clone(diagnostics)
			details, err := reviewCheckDetails("skillup", diagnostics)
			if err != nil {
				t.Fatalf("reviewCheckDetails: %v", err)
			}

			type published struct {
				method string
				opts   github.CreateCheckRunOptions
			}
			writes := make(chan published, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
				if err != nil {
					t.Errorf("read request: %v", err)
					http.Error(w, "read request", http.StatusBadRequest)
					return
				}
				var opts github.CreateCheckRunOptions
				if err := json.Unmarshal(body, &opts); err != nil {
					t.Errorf("decode request: %v", err)
					http.Error(w, "decode request", http.StatusBadRequest)
					return
				}
				writes <- published{method: r.Method, opts: opts}
				w.Header().Set("Content-Type", "application/json")
				if len(opts.Output.GetSummary()) > 65_535 {
					w.WriteHeader(http.StatusUnprocessableEntity)
					fmt.Fprint(w, `{"message":"Only 65535 characters are allowed"}`)
					return
				}
				fmt.Fprint(w, `{"id":42}`)
			}))
			t.Cleanup(server.Close)
			client, err := github.NewClient(github.WithHTTPClient(server.Client()), github.WithEnterpriseURLs(server.URL, server.URL))
			if err != nil {
				t.Fatalf("create client: %v", err)
			}
			manager, err := statusmanager.NewStatusManager[CheckDetails](t.Context(), "skillup")
			if err != nil {
				t.Fatalf("create status manager: %v", err)
			}
			sha := strings.Repeat("a", 40)
			session := manager.NewSession(client, &githubreconciler.Resource{Owner: "example", Repo: "repo", Number: 1, Type: githubreconciler.ResourceTypePullRequest}, sha)
			for _, method := range []string{http.MethodPost, http.MethodPatch} {
				if err := session.SetActualState(t.Context(), fmt.Sprintf("Found %d issue(s)", len(diagnostics)), &statusmanager.Status[CheckDetails]{Status: "completed", Conclusion: "failure", Details: details}); err != nil {
					t.Fatalf("publish %s: %v", method, err)
				}
				got := <-writes
				if got.method != method {
					t.Errorf("method: got = %q, want = %q", got.method, method)
				}
				summary := got.opts.Output.GetSummary()
				if len(summary) > 65_535 || !utf8.ValidString(summary) {
					t.Errorf("summary: got = %d bytes, valid UTF-8 = %t; want valid UTF-8 within 65535 bytes", len(summary), utf8.ValidString(summary))
				}
				decoded, err := statusmanager.DecodeSummary[CheckDetails]("skillup", summary)
				if err != nil || decoded == nil {
					t.Fatalf("decode published state: got = %v, error = %v", decoded, err)
				}
				if decoded.ObservedGeneration != sha || decoded.Status != "completed" || decoded.Conclusion != "failure" {
					t.Errorf("published state: got = %+v, want completed failure at %s", decoded, sha)
				}
				if got := len(decoded.Details.Diagnostics) + decoded.Details.OmittedDiagnostics; got != len(diagnostics) {
					t.Errorf("total issue count: got = %d, want = %d", got, len(diagnostics))
				}
				if got := decoded.Details.OmittedDiagnostics > 0; got != tc.wantOmitted {
					t.Errorf("issues omitted: got = %t, want = %t", got, tc.wantOmitted)
				}
				if tc.wantOmitted && !strings.Contains(summary, "Additional issues were omitted") {
					t.Error("summary lacks omission notice")
				}
				if !slices.Equal(diagnostics[:len(decoded.Details.Diagnostics)], decoded.Details.Diagnostics) {
					t.Error("reported diagnostics differ from the original prefix")
				}
				if got := len(got.opts.Output.Annotations); got > maxAnnotations {
					t.Errorf("annotation count: got = %d, want <= %d", got, maxAnnotations)
				}
			}
			if diff := cmp.Diff(original, diagnostics); diff != "" {
				t.Errorf("input diagnostics changed (-want +got):\n%s", diff)
			}
		})
	}
}

func TestReconcilePullRequestBoundsCheckOutput(t *testing.T) {
	checkOutputMetadata(t)
	repo := initDefaultBranchRepo(t)
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	if err := wt.Checkout(&gogit.CheckoutOptions{Branch: plumbing.NewBranchReferenceName("feature"), Create: true}); err != nil {
		t.Fatalf("checkout feature: %v", err)
	}
	writeCheckoutFile(t, wt.Filesystem.Root(), "mod/go.mod", "module example.com/mod\ngo 1.27.0\n")
	if _, err := wt.Add("mod/go.mod"); err != nil {
		t.Fatalf("stage fixture: %v", err)
	}
	head, err := wt.Commit("test: add Go version", &gogit.CommitOptions{Author: &object.Signature{Name: "test", Email: "test@example.com", When: time.Unix(1, 0).UTC()}})
	if err != nil {
		t.Fatalf("commit fixture: %v", err)
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference("refs/pull/7/head", head)); err != nil {
		t.Fatalf("set pull ref: %v", err)
	}
	pr := newPRWithLabels(nil)
	pr.State = new("open")
	pr.Head = &github.PullRequestBranch{Ref: new("feature"), SHA: new(head.String())}
	pr.Base = &github.PullRequestBranch{Ref: new("main")}
	fake := &fakeGitHub{
		pr:   pr,
		diff: "diff --git a/mod/go.mod b/mod/go.mod\n--- a/mod/go.mod\n+++ b/mod/go.mod\n@@ -1 +1,2 @@\n module example.com/mod\n+go 1.27.0\n",
	}
	client, err := github.NewClient(github.WithTransport(fake))
	if err != nil {
		t.Fatalf("create client: %v", err)
	}
	manager, err := statusmanager.NewStatusManager[CheckDetails](t.Context(), "skillup")
	if err != nil {
		t.Fatalf("create status manager: %v", err)
	}
	diagnostics := make([]Diagnostic, 300)
	for i := range diagnostics {
		diagnostics[i] = Diagnostic{Path: "mod/go.mod", Line: 2, Rule: "go-standards", Message: strings.Repeat("finding ", 80)}
	}
	r := &core{identity: "skillup", analyzer: fixedAnalyzer{diags: diagnostics}, statusManager: manager, cloneMeta: newTestCloneMeta(t), mode: ModeReview}
	if err := r.reconcilePullRequest(t.Context(), &githubreconciler.Resource{Owner: "o", Repo: "r", Number: 7, Type: githubreconciler.ResourceTypePullRequest}, client); err != nil {
		t.Fatalf("reconcilePullRequest: %v", err)
	}
	if len(fake.checkOutputs) != 1 {
		t.Fatalf("published checks: got = %d, want = 1", len(fake.checkOutputs))
	}
	summary := fake.checkOutputs[0].GetSummary()
	if len(summary) > 65_535 || !strings.Contains(summary, "Additional issues were omitted") {
		t.Errorf("summary: got = %d bytes, omission notice = %t; want <= 65535 bytes with notice", len(summary), strings.Contains(summary, "Additional issues were omitted"))
	}
	decoded, err := statusmanager.DecodeSummary[CheckDetails]("skillup", summary)
	if err != nil || decoded == nil {
		t.Fatalf("decode published state: got = %v, error = %v", decoded, err)
	}
	if decoded.Conclusion != "failure" || decoded.ObservedGeneration != head.String() || len(decoded.Details.Diagnostics)+decoded.Details.OmittedDiagnostics != len(diagnostics) {
		t.Errorf("published state: got conclusion %q, SHA %q, total %d; want failure, %q, %d", decoded.Conclusion, decoded.ObservedGeneration, len(decoded.Details.Diagnostics)+decoded.Details.OmittedDiagnostics, head.String(), len(diagnostics))
	}
	if len(fake.unexpected) != 0 {
		t.Errorf("unexpected GitHub requests: %v", fake.unexpected)
	}
}

func checkOutputMetadata(t *testing.T) {
	t.Helper()
	metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Metadata-Flavor", "Google")
		fmt.Fprint(w, "test-project")
	}))
	t.Cleanup(metadata.Close)
	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(metadata.URL, "http://"))
}
