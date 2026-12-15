/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package changemanager

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"strings"

	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/graphqlclient"
	"github.com/google/go-github/v88/github"
	"github.com/shurcooL/githubv4"
)

// Review edits need another answer, even when GitHub keeps their database ID.
// The namespace is separate from conversation comment IDs, which may collide.
func reviewBodyReplyMarker(identity string, r gqlReviewBodyNode) string {
	// GitHub Apps may be shared by independent ChangeManager consumers.
	sum := sha256.Sum256([]byte(identity + "\x00" + r.Body))
	return fmt.Sprintf("<!-- changemanager:reply-to-review:%d:%x -->", r.DatabaseId, sum)
}

func unansweredReviewBodies(identity string, findings []callbacks.Finding, reviews gqlReviewBodiesConnection, comments []gqlConversationComment) ([]callbacks.Finding, map[string]gqlReviewBodyNode) {
	answered := make(map[string]struct{})
	for _, c := range comments {
		if c.ViewerDidAuthor {
			first, _, _ := strings.Cut(c.Body, "\n")
			answered[first] = struct{}{}
		}
	}

	byID := make(map[string]gqlReviewBodyNode, len(reviews.Nodes))
	for _, r := range reviews.Nodes {
		byID[fmt.Sprintf("%s%d", reviewBodyIdentifierPrefix, r.DatabaseId)] = r
	}
	pending := make(map[string]gqlReviewBodyNode)
	kept := make([]callbacks.Finding, 0, len(findings))
	for _, f := range findings {
		if r, ok := byID[f.Identifier]; ok {
			if _, handled := answered[reviewBodyReplyMarker(identity, r)]; handled {
				continue
			}
			pending[f.Identifier] = r
		}
		kept = append(kept, f)
	}
	return kept, pending
}

func (s *Session[T]) postReviewBodyReply(ctx context.Context, reply threadReply) error {
	r, ok := s.reviewBodyByID[reply.threadID]
	if !ok {
		return fmt.Errorf("no review body for %s", reply.threadID)
	}
	// This is an answer for reassessment, never a resolution or clearance.
	body := fmt.Sprintf("%s\nIn reply to %s\n\n%s\n", reviewBodyReplyMarker(s.manager.identity, r), r.Url,
		dropSlashCommandLines(neutralizeReplyMarkers(reply.body)))
	_, _, err := s.client.Issues.CreateComment(ctx, s.owner, s.repo, s.prNumber, &github.IssueComment{Body: &body})
	return err
}

var errReviewBodyReplyHistoryLimit = errors.New("review body reply page limit of 10 reached; listing is incomplete")

// Missing history cannot mean an unanswered review: its reply may be on an
// older page. Bound requests and reject incomplete or moving snapshots.
func queryReviewBodyReplies(ctx context.Context, client *graphqlclient.GraphQLClient, owner, repo string, number int, head string) ([]gqlConversationComment, error) {
	if number < 0 || number > math.MaxInt32 {
		return nil, fmt.Errorf("pull request number %d outside int32", number)
	}
	const maxPages = 10
	var comments []gqlConversationComment
	var cursor *githubv4.String
	seen := make(map[string]struct{})
	for range maxPages {
		var q struct {
			Repository struct {
				PullRequest *struct {
					HeadRefOid string
					Comments   struct {
						Nodes    []gqlConversationComment
						PageInfo struct {
							HasPreviousPage bool
							StartCursor     string
						}
					} `graphql:"comments(last: 100, before: $cursor)"`
				} `graphql:"pullRequest(number: $number)"`
			} `graphql:"repository(owner: $owner, name: $repo)"`
		}
		if err := client.Query(ctx, "GetReviewBodyReplies", &q, map[string]any{"owner": githubv4.String(owner), "repo": githubv4.String(repo), "number": githubv4.Int(number), "cursor": cursor}); err != nil {
			return nil, fmt.Errorf("querying review body replies: %w", err)
		}
		pr := q.Repository.PullRequest
		if pr == nil || pr.HeadRefOid != head {
			return nil, errors.New("pull request unavailable or head changed while reading review body replies")
		}
		comments = append(comments, pr.Comments.Nodes...)
		page := pr.Comments.PageInfo
		if !page.HasPreviousPage {
			return comments, nil
		}
		if _, repeated := seen[page.StartCursor]; page.StartCursor == "" || repeated {
			return nil, errors.New("review body reply pagination cursor is missing or repeated")
		}
		seen[page.StartCursor] = struct{}{}
		cursor = new(githubv4.String(page.StartCursor))
	}
	return nil, errReviewBodyReplyHistoryLimit
}
