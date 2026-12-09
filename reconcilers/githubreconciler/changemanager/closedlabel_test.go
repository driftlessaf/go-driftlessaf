/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package changemanager

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"text/template"
	"time"

	"chainguard.dev/driftlessaf/reconcilers/githubreconciler"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-github/v88/github"
)

// TestCloseAnyOutstandingClosedLabel verifies the order of GitHub writes when
// a PR closes. With WithClosedLabel, the label goes on before the comment and
// the close, so a reader that sees the PR closed without the label knows this
// bot did not close it; when the label cannot be added, nothing else is
// written, so the PR never closes unlabelled. When the comment or the close
// fails, the label comes off again, so a PR left open does not carry it into
// a later close by someone else; but a close that failed after GitHub closed
// the PR keeps it, because that close was this bot's. Without the option, a
// close writes exactly what it wrote before the option existed, so other bots
// see no change.
func TestCloseAnyOutstandingClosedLabel(t *testing.T) {
	titleTmpl := template.Must(template.New("title").Parse("{{.PackageName}}"))
	bodyTmpl := template.Must(template.New("body").Parse("Update {{.PackageName}}"))

	const branch = "test-bot/packages/foo.yaml"

	tests := []struct {
		name        string
		cmOpts      []Option[testData]
		prLabels    []string // labels the session read when it found the PR
		failLabel   bool
		failComment bool
		// cancelOnComment cancels the reconcile's context while the comment
		// is posted, as a deadline that runs out mid-close does.
		cancelOnComment bool
		// closeStatus is the status GitHub answers the close with; 0 closes
		// the PR.
		closeStatus int
		// rateLimited marks the close's answer as GitHub's rate limit.
		rateLimited bool
		failUnlabel bool
		wantErr     string
		wantCalls   []string
	}{{
		name:      "labels the PR before commenting and closing",
		cmOpts:    []Option[testData]{WithClosedLabel[testData]()},
		wantCalls: []string{"label test-bot/closed-by-bot", "comment", "close", "delete"},
	}, {
		name:      "a label the session saw is added again, in case someone removed it since",
		cmOpts:    []Option[testData]{WithClosedLabel[testData]()},
		prLabels:  []string{"test-bot/closed-by-bot"},
		wantCalls: []string{"label test-bot/closed-by-bot", "comment", "close", "delete"},
	}, {
		name:      "a failed label leaves the PR open with no comment, and takes off a label GitHub may have added anyway",
		cmOpts:    []Option[testData]{WithClosedLabel[testData]()},
		failLabel: true,
		wantErr:   "labeling pull request as closed by this bot",
		wantCalls: []string{"label test-bot/closed-by-bot", "unlabel test-bot/closed-by-bot"},
	}, {
		name:      "without the option a close writes what it wrote before, so other bots see no change",
		wantCalls: []string{"comment", "close", "delete"},
	}, {
		name:        "a failed comment takes the label off the PR it leaves open",
		cmOpts:      []Option[testData]{WithClosedLabel[testData]()},
		failComment: true,
		wantErr:     "posting comment",
		wantCalls:   []string{"label test-bot/closed-by-bot", "comment", "unlabel test-bot/closed-by-bot"},
	}, {
		name:            "a failed comment takes the label off even when the reconcile's context is canceled, since its deadline may be why the comment failed",
		cmOpts:          []Option[testData]{WithClosedLabel[testData]()},
		failComment:     true,
		cancelOnComment: true,
		wantErr:         "posting comment",
		wantCalls:       []string{"label test-bot/closed-by-bot", "comment", "unlabel test-bot/closed-by-bot"},
	}, {
		name:        "a close GitHub refused takes the label off the PR it left open",
		cmOpts:      []Option[testData]{WithClosedLabel[testData]()},
		closeStatus: http.StatusUnprocessableEntity,
		wantErr:     "closing pull request",
		wantCalls:   []string{"label test-bot/closed-by-bot", "comment", "close", "unlabel test-bot/closed-by-bot"},
	}, {
		name:        "a rate-limited close keeps the label, since the client would refuse its removal until the limit resets",
		cmOpts:      []Option[testData]{WithClosedLabel[testData]()},
		closeStatus: http.StatusForbidden,
		rateLimited: true,
		wantErr:     "closing pull request",
		wantCalls:   []string{"label test-bot/closed-by-bot", "comment", "close"},
	}, {
		name:        "a close that failed on GitHub's side keeps the label, since GitHub may have closed the PR and nothing could put the label back",
		cmOpts:      []Option[testData]{WithClosedLabel[testData]()},
		closeStatus: http.StatusBadGateway,
		wantErr:     "closing pull request",
		wantCalls:   []string{"label test-bot/closed-by-bot", "comment", "close"},
	}, {
		name:        "a failed label removal still reports the close's error",
		cmOpts:      []Option[testData]{WithClosedLabel[testData]()},
		closeStatus: http.StatusUnprocessableEntity,
		failUnlabel: true,
		wantErr:     "closing pull request",
		wantCalls:   []string{"label test-bot/closed-by-bot", "comment", "close", "unlabel test-bot/closed-by-bot"},
	}, {
		name:        "without the option a failed close removes nothing",
		closeStatus: http.StatusUnprocessableEntity,
		wantErr:     "closing pull request",
		wantCalls:   []string{"comment", "close"},
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls []string
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			mux := http.NewServeMux()
			mux.HandleFunc("POST /api/v3/repos/test-owner/test-repo/issues/99/labels", func(w http.ResponseWriter, r *http.Request) {
				var labels []string
				if err := json.NewDecoder(r.Body).Decode(&labels); err != nil {
					t.Errorf("decoding labels: %v", err)
				}
				calls = append(calls, "label "+strings.Join(labels, ","))
				if tt.failLabel {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				writeJSON(t, w, []*github.Label{})
			})
			mux.HandleFunc("DELETE /api/v3/repos/test-owner/test-repo/issues/99/labels/{label...}", func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, "unlabel "+r.PathValue("label"))
				if tt.failUnlabel {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				writeJSON(t, w, []*github.Label{})
			})
			mux.HandleFunc("POST /api/v3/repos/test-owner/test-repo/issues/99/comments", func(w http.ResponseWriter, _ *http.Request) {
				calls = append(calls, "comment")
				if tt.cancelOnComment {
					cancel()
				}
				if tt.failComment {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				writeJSON(t, w, &github.IssueComment{})
			})
			mux.HandleFunc("PATCH /api/v3/repos/test-owner/test-repo/pulls/99", func(w http.ResponseWriter, _ *http.Request) {
				calls = append(calls, "close")
				if tt.rateLimited {
					w.Header().Set("X-RateLimit-Remaining", "0")
					w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
				}
				if tt.closeStatus != 0 {
					w.WriteHeader(tt.closeStatus)
					return
				}
				writeJSON(t, w, closedPR(branch, "test-owner/test-repo"))
			})
			mux.HandleFunc("DELETE /api/v3/repos/test-owner/test-repo/git/refs/{ref...}", func(w http.ResponseWriter, _ *http.Request) {
				calls = append(calls, "delete")
				w.WriteHeader(http.StatusNoContent)
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()

			client, err := github.NewClient(github.WithEnterpriseURLs(srv.URL, srv.URL))
			if err != nil {
				t.Fatalf("creating client: %v", err)
			}
			cm, err := New[testData]("test-bot", titleTmpl, bodyTmpl, tt.cmOpts...)
			if err != nil {
				t.Fatalf("creating CM: %v", err)
			}
			session := &Session[testData]{
				manager:    cm,
				client:     client,
				owner:      "test-owner",
				repo:       "test-repo",
				branchName: branch,
				prNumber:   99,
				prLabels:   tt.prLabels,
			}

			err = session.CloseAnyOutstanding(ctx, "Closing.")
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("CloseAnyOutstanding: got error = %v, wanted nil", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("CloseAnyOutstanding: got error = %v, want error containing %q", err, tt.wantErr)
			}
			if diff := cmp.Diff(tt.wantCalls, calls); diff != "" {
				t.Errorf("GitHub writes (-want, +got):\n%s", diff)
			}
		})
	}
}

// TestClosedLabel verifies the name readers match against. The name is fixed
// per identity so a reader without a session (a handler for an already closed
// PR) computes the same label the closing session wrote, and a long identity
// is shortened the way every label the change manager writes is, because
// GitHub refuses labels over 50 characters.
func TestClosedLabel(t *testing.T) {
	titleTmpl := template.Must(template.New("title").Parse("{{.PackageName}}"))
	bodyTmpl := template.Must(template.New("body").Parse("Update {{.PackageName}}"))

	tests := []struct {
		identity string
		want     string
	}{{
		identity: "cve-remediation",
		want:     "cve-remediation/closed-by-bot",
	}, {
		identity: "a-very-long-reconciler-identity-name-here",
		want:     "a-very-long-reconciler-identity-name-her" + "e6c594f6b5",
	}}

	for _, tt := range tests {
		t.Run(tt.identity, func(t *testing.T) {
			cm, err := New[testData](tt.identity, titleTmpl, bodyTmpl)
			if err != nil {
				t.Fatalf("creating CM: %v", err)
			}
			if got := cm.ClosedLabel(); got != tt.want {
				t.Errorf("ClosedLabel(): got = %q, want = %q", got, tt.want)
			}
			if got := cm.ClosedLabel(); len(got) > maxGitHubLabelLength {
				t.Errorf("ClosedLabel(): got %d characters, GitHub allows %d", len(got), maxGitHubLabelLength)
			}
		})
	}
}

// TestNewSessionTakesClosedLabelOffAnOpenPR verifies that a session clears the
// closed label from an open PR. The label is right only on a PR this bot
// closed. An open PR carries it after a close that failed without GitHub
// refusing it, or after a person reopened a PR the bot closed. Left on, it
// would make a later close by someone else read as this bot's. Without the
// option, a session writes nothing, so other bots see no change.
func TestNewSessionTakesClosedLabelOffAnOpenPR(t *testing.T) {
	titleTmpl := template.Must(template.New("title").Parse("{{.PackageName}}"))
	bodyTmpl := template.Must(template.New("body").Parse("Update {{.PackageName}}"))

	tests := []struct {
		name        string
		cmOpts      []Option[testData]
		prLabels    []string
		failUnlabel bool
		wantCalls   []string
		wantLabels  []string
	}{{
		name:       "an open PR with the label loses it",
		cmOpts:     []Option[testData]{WithClosedLabel[testData]()},
		prLabels:   []string{"keep-me", "test-bot/closed-by-bot"},
		wantCalls:  []string{"unlabel test-bot/closed-by-bot"},
		wantLabels: []string{"keep-me"},
	}, {
		name:       "an open PR without the label gets no write",
		cmOpts:     []Option[testData]{WithClosedLabel[testData]()},
		prLabels:   []string{"keep-me"},
		wantLabels: []string{"keep-me"},
	}, {
		name:       "without the option the label is left alone, so other bots see no change",
		prLabels:   []string{"test-bot/closed-by-bot"},
		wantLabels: []string{"test-bot/closed-by-bot"},
	}, {
		name:        "a failed removal still starts the session, because the label only misattributes a later close",
		cmOpts:      []Option[testData]{WithClosedLabel[testData]()},
		prLabels:    []string{"test-bot/closed-by-bot"},
		failUnlabel: true,
		wantCalls:   []string{"unlabel test-bot/closed-by-bot"},
		wantLabels:  []string{"test-bot/closed-by-bot"},
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cm, err := New[testData]("test-bot", titleTmpl, bodyTmpl, tt.cmOpts...)
			if err != nil {
				t.Fatalf("creating CM: %v", err)
			}

			labelNodes := make([]any, 0, len(tt.prLabels))
			for _, l := range tt.prLabels {
				labelNodes = append(labelNodes, map[string]any{"name": l})
			}
			prInfo, err := json.Marshal(map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequests": map[string]any{"nodes": []any{map[string]any{
				"number": 42, "url": "https://github.com/test-owner/test-repo/pull/42", "body": "",
				"mergeable": "MERGEABLE", "isDraft": false, "headRefOid": "abc123",
				"labels":        map[string]any{"nodes": labelNodes},
				"commits":       map[string]any{"totalCount": 1, "nodes": []any{map[string]any{"commit": map[string]any{"statusCheckRollup": map[string]any{"contexts": map[string]any{"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""}, "nodes": []any{}}}}}}},
				"assignees":     map[string]any{"nodes": []any{}},
				"reviewThreads": map[string]any{"nodes": []any{}},
				"reviews":       map[string]any{"nodes": []any{}},
			}}}}}})
			if err != nil {
				t.Fatalf("marshaling pull request info: %v", err)
			}

			var calls []string
			mux := http.NewServeMux()
			mux.HandleFunc("POST /graphql", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(prInfo)
			})
			mux.HandleFunc("DELETE /repos/test-owner/test-repo/issues/42/labels/{label...}", func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, "unlabel "+r.PathValue("label"))
				if tt.failUnlabel {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				writeJSON(t, w, []*github.Label{})
			})
			gh, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: handlerRoundTripper{handler: mux}}))
			if err != nil {
				t.Fatalf("creating GitHub client: %v", err)
			}

			session, err := cm.NewSession(t.Context(), gh, &githubreconciler.Resource{
				Owner: "test-owner",
				Repo:  "test-repo",
				Ref:   "main",
				Path:  "packages/foo.yaml",
				Type:  githubreconciler.ResourceTypePath,
			})
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			if diff := cmp.Diff(tt.wantCalls, calls); diff != "" {
				t.Errorf("GitHub writes (-want, +got):\n%s", diff)
			}
			if diff := cmp.Diff(tt.wantLabels, session.Labels()); diff != "" {
				t.Errorf("session labels (-want, +got):\n%s", diff)
			}
		})
	}
}
