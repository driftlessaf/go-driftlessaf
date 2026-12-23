/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package changemanager

import (
	"strings"
)

// WithReviewerOwnedCompletion leaves reviewer-authored threads open for the
// originating reviewer to reassess. Resolution requests publish fix replies only
// after a finished push; evidence without a push uses Reply. It applies only
// to owner/repo and reviewer, a GitHub App login, and enables finding replies.
// Other feedback is unchanged.
func WithReviewerOwnedCompletion[T any](owner, repo, reviewer string) Option[T] {
	return func(cm *CM[T]) {
		cm.reviewerCompletion = &reviewerCompletion{owner: owner, repo: repo, reviewer: reviewer}
		cm.findingReplies = true
	}
}

type reviewerCompletion struct {
	owner, repo, reviewer string
}

func (p *reviewerCompletion) threads(owner, repo string, threads gqlReviewThreadsConnection) map[string]struct{} {
	if p == nil || p.owner != owner || p.repo != repo {
		return nil
	}
	owned := make(map[string]struct{})
	for _, thread := range threads.Nodes {
		if len(thread.Comments.Nodes) == 0 {
			continue
		}
		first := thread.Comments.Nodes[0]
		if first.Author.Typename == "Bot" && displayReviewAuthor(first.Author.Login, first.Author.Typename) == p.reviewer && strings.HasPrefix(first.Body, "**reviewer/") {
			owned[thread.Id] = struct{}{}
		}
	}
	return owned
}
