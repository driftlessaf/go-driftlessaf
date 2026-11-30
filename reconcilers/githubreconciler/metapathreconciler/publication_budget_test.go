/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metapathreconciler

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"text/template"
	"time"

	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/changemanager"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/clonemanager"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/commitscope"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/gitsign"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/gitsign/gitsigntest"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/runbudget"
	gogit "github.com/go-git/go-git/v5"
	"github.com/google/go-github/v88/github"
	"golang.org/x/oauth2"
)

type filteredBudgetRequest struct{ fanReq }

func (*filteredBudgetRequest) ReconcileMargin() time.Duration { return 10 * time.Minute }

type filteredBudgetAgent struct {
	calls       int
	scope       *commitscope.Scope
	filename    string
	content     string
	noop        bool
	explanation string
}

func (a *filteredBudgetAgent) Execute(ctx context.Context, _ *filteredBudgetRequest, cb callbacks.WorktreeCallbacks) (*fanResult, error) {
	a.calls++
	a.scope, _ = commitscope.ScopeFromContext(ctx)
	if !a.noop {
		if err := cb.WriteFile(ctx, cmp.Or(a.filename, "app.test"), cmp.Or(a.content, "\x00binary"), 0o600); err != nil {
			return nil, err
		}
	}
	return &fanResult{msg: "fix: preserve completed work", expl: a.explanation}, nil
}

func newBudgetPathReconciler(t *testing.T, agent *filteredBudgetAgent, signer gogit.Signer) *PRReconciler[*filteredBudgetRequest, *fanResult, callbacks.WorktreeCallbacks] {
	t.Helper()
	cloneMeta := clonemanager.NewMeta(t.Context(), func(context.Context, string, string) (oauth2.TokenSource, error) {
		return clonemanager.StaticTokenSource(""), nil
	}, "test-identity", signer, clonemanager.WithCommitScopeGuard(commitscope.DefaultDenylist()))
	tmpl := template.Must(template.New("t").Parse("t"))
	cm, err := changemanager.New[PRData[*filteredBudgetRequest]]("test-identity", tmpl, template.Must(template.New("body").Parse("{{.ReasoningSummary}}")))
	if err != nil {
		t.Fatal(err)
	}
	return &PRReconciler[*filteredBudgetRequest, *fanResult, callbacks.WorktreeCallbacks]{
		identity:      "test-identity",
		mode:          ModeFix,
		cloneMeta:     cloneMeta,
		changeManager: cm,
		agent:         agent,
		analyzer: fixedAnalyzer{diags: []Diagnostic{
			{Path: "mod/go.mod", Rule: "first", Message: "first finding"},
			{Path: "mod/go.mod", Rule: "second", Message: "second finding"},
		}},
		buildRequest: func(_ context.Context, _ *changemanager.Session[PRData[*filteredBudgetRequest]], _ *gogit.Worktree, findings []callbacks.Finding) (*filteredBudgetRequest, error) {
			return &filteredBudgetRequest{fanReq{findings: findings, groups: []FanOutGroup{
				{Key: "skill/first", Findings: findings[:1]},
				{Key: "skill/second", Findings: findings[1:]},
			}}}, nil
		},
		buildCallbacks: func(ctx context.Context, _ *changemanager.Session[PRData[*filteredBudgetRequest]], lease *clonemanager.Lease) (callbacks.WorktreeCallbacks, error) {
			wt, err := lease.Repo().Worktree()
			if err != nil {
				return callbacks.WorktreeCallbacks{}, err
			}
			if scope, ok := commitscope.ScopeFromContext(ctx); ok {
				scope.MarkActive()
			}
			return clonemanager.WorktreeCallbacks(wt), nil
		},
	}
}

func TestReconcilePathWithoutPublishableChangesBudgetPolicy(t *testing.T) {
	for _, tc := range []struct {
		name       string
		noop       bool
		dropped    int
		unbudgeted bool
	}{
		{name: "completed pass made no changes", noop: true},
		{name: "commit guard filters the only change", dropped: 1},
		{name: "unbudgeted margin stop preserves no-change success", noop: true, unbudgeted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initDefaultBranchRepo(t)
			gh := newEmptyRepoGitHubClient(t)
			agent := &filteredBudgetAgent{noop: tc.noop}
			r := newBudgetPathReconciler(t, agent, nil)
			ctx := runbudget.Start(t.Context(), runbudget.Budget{Total: 55 * time.Minute, Reserve: 8 * time.Minute}, time.Now().Add(-38*time.Minute))
			if tc.unbudgeted {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(t.Context(), 5*time.Minute)
				defer cancel()
			}
			err := r.reconcilePath(ctx, pathResource("mod/go.mod"), gh)
			if agent.calls != 1 {
				t.Fatalf("agent calls: got=%d want=1", agent.calls)
			}
			if agent.scope == nil {
				t.Fatal("completed pass did not use the active commit scope")
			}
			if dropped := agent.scope.Dropped(); len(dropped) != tc.dropped {
				t.Errorf("commit guard drops: got=%+v want=%d", dropped, tc.dropped)
			}
			if tc.unbudgeted {
				if err != nil {
					t.Fatalf("unbudgeted no-change stop: got=%v want=nil", err)
				}
				return
			}
			if !errors.Is(err, changemanager.ErrNoChanges) {
				t.Fatalf("incomplete unpublished audit: got=%v, want retry preserving the Upsert no-change cause", err)
			}
			if githubreconciler.Reschedules(err) {
				t.Fatal("unfinished unpublished work bypasses the bounded failure budget")
			}
		})
	}
}

type delayedBudgetSigner struct {
	gogit.Signer
	delay time.Duration
	calls int
}

func (s *delayedBudgetSigner) Sign(r io.Reader) ([]byte, error) {
	s.calls++
	time.Sleep(s.delay)
	return s.Signer.Sign(r)
}

func TestReconcilePathBudgetPublishesCompletedPasses(t *testing.T) {
	for _, tc := range []struct {
		name         string
		waitFinalize bool
		commitDelay  time.Duration
		reserve      time.Duration
	}{
		{name: "immediate publication"},
		{name: "slow finalization and commit", waitFinalize: true, commitDelay: 2 * time.Minute},
		{name: "short reserve retains one minute", waitFinalize: true, commitDelay: 45 * time.Second, reserve: 90 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				assertBudgetPublication(t, tc.waitFinalize, tc.commitDelay, cmp.Or(tc.reserve, 8*time.Minute))
			})
		})
	}
}

func assertBudgetPublication(t *testing.T, waitFinalize bool, commitDelay, reserve time.Duration) {
	t.Helper()
	initDefaultBranchRepo(t)
	var created *github.NewPullRequest
	mux := http.NewServeMux()
	mux.HandleFunc("POST /graphql", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"data":{"repository":{"pullRequests":{"nodes":[]}}}}`)
	})
	mux.HandleFunc("GET /repos/{owner}/{repo}/issues", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `[]`)
	})
	mux.HandleFunc("GET /repos/{owner}/{repo}/compare/{ref...}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"files":[{"filename":"finished.txt"}]}`)
	})
	mux.HandleFunc("POST /repos/{owner}/{repo}/pulls", func(w http.ResponseWriter, req *http.Request) {
		if err := json.NewDecoder(req.Body).Decode(&created); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"number":42,"html_url":"https://github.com/test/repo/pull/42"}`)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
		t.Errorf("unexpected GitHub mutation: %s %s", req.Method, req.URL.Path)
		http.Error(w, "unexpected request", http.StatusNotFound)
	})
	gh, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: handlerTransport{handler: mux}}))
	if err != nil {
		t.Fatal(err)
	}
	agent := &filteredBudgetAgent{filename: "finished.txt", content: "finished\n"}
	signer := &delayedBudgetSigner{Signer: gitsigntest.New(t, "test-identity@chainguard.dev", gitsign.GoogleIssuer), delay: commitDelay}
	r := newBudgetPathReconciler(t, agent, signer)
	build := r.buildRequest
	r.buildRequest = func(ctx context.Context, session *changemanager.Session[PRData[*filteredBudgetRequest]], wt *gogit.Worktree, findings []callbacks.Finding) (*filteredBudgetRequest, error) {
		req, err := build(ctx, session, wt, findings)
		if err != nil {
			return nil, err
		}
		req.waitFinalize = waitFinalize
		return req, nil
	}
	ctx := runbudget.Start(t.Context(), runbudget.Budget{Total: 55 * time.Minute, Reserve: reserve}, time.Now().Add(-45*time.Minute))
	if err := r.reconcilePath(ctx, pathResource("mod/go.mod"), gh); err != nil {
		t.Fatalf("publish completed pass: %v", err)
	}
	if signer.calls != 1 {
		t.Errorf("commit signatures: got = %d, want = 1", signer.calls)
	}
	if created == nil {
		t.Fatal("completed work was not published")
	}
	if created.GetDraft() {
		t.Error("completed coherent passes changed the normal publication policy")
	}
	if !strings.Contains(created.GetBody(), "skill/second") || !strings.Contains(created.GetBody(), "Fixer passes left for a later iteration:") {
		t.Errorf("published body omits unfinished families: %s", created.GetBody())
	}
	if agent.calls != 1 {
		t.Errorf("agent calls: got=%d want=1", agent.calls)
	}
}

func TestReconcilePathLateNoOpDoesNotRetry(t *testing.T) {
	initDefaultBranchRepo(t)
	gh := newEmptyRepoGitHubClient(t)
	agent := &filteredBudgetAgent{noop: true, explanation: "No change needed."}
	r := newBudgetPathReconciler(t, agent, nil)
	build := r.buildRequest
	r.buildRequest = func(ctx context.Context, session *changemanager.Session[PRData[*filteredBudgetRequest]], wt *gogit.Worktree, findings []callbacks.Finding) (*filteredBudgetRequest, error) {
		req, err := build(ctx, session, wt, findings)
		if err != nil {
			return nil, err
		}
		req.groups = []FanOutGroup{{Key: "skill/first", Findings: findings}}
		req.rounds = 1
		return req, nil
	}
	ctx := runbudget.Start(t.Context(), runbudget.Budget{Total: 55 * time.Minute, Reserve: 8 * time.Minute}, time.Now().Add(-48*time.Minute))
	if err := r.reconcilePath(ctx, pathResource("mod/go.mod"), gh); err != nil {
		t.Errorf("completed no-op with inconclusive verification: got=%v want=nil", err)
	}
	if agent.calls != 1 {
		t.Errorf("agent calls: got=%d want=1", agent.calls)
	}
}
