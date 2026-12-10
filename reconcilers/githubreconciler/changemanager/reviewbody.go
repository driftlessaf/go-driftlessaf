/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package changemanager

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/graphqlclient"
	"github.com/shurcooL/githubv4"
)

// maxReviewBodyPages bounds review-list requests per session, including the
// initial page. An incomplete listing is an error, never a clean session.
const maxReviewBodyPages = 10

// completeReviewBodies reads backwards through the review history. A review of
// an older commit can be submitted after one of the current head, so stale
// commit associations are not safe stopping points.
func completeReviewBodies(ctx context.Context, client *graphqlclient.GraphQLClient, owner, repo string, number int, head string, reviews gqlReviewBodiesConnection) (gqlReviewBodiesConnection, error) {
	seen := make(map[string]struct{}, maxReviewBodyPages)
	for page := 1; reviews.PageInfo.HasPreviousPage; page++ {
		if page >= maxReviewBodyPages {
			return gqlReviewBodiesConnection{}, fmt.Errorf("review body page limit of %d reached; listing is incomplete", maxReviewBodyPages)
		}
		cursor := reviews.PageInfo.StartCursor
		if _, repeated := seen[cursor]; cursor == "" || repeated {
			return gqlReviewBodiesConnection{}, errors.New("review body pagination cursor is missing or repeated")
		}
		seen[cursor] = struct{}{}
		var q struct {
			Repository struct {
				PullRequest *struct {
					HeadRefOid string
					Reviews    gqlReviewBodiesConnection `graphql:"reviews(last: 100, before: $cursor)"`
				} `graphql:"pullRequest(number: $number)"`
			} `graphql:"repository(owner: $owner, name: $repo)"`
		}
		if err := client.Query(ctx, "PaginateReviewBodies", &q, map[string]any{
			"owner":  githubv4.String(owner),
			"repo":   githubv4.String(repo),
			"number": githubv4.Int(number),
			"cursor": githubv4.String(cursor),
		}); err != nil {
			return gqlReviewBodiesConnection{}, fmt.Errorf("paginating review bodies: %w", err)
		}
		pr := q.Repository.PullRequest
		if pr == nil {
			return gqlReviewBodiesConnection{}, errors.New("pull request unavailable while paginating review bodies")
		}
		if pr.HeadRefOid != head {
			return gqlReviewBodiesConnection{}, errors.New("pull request head changed while paginating review bodies")
		}
		reviews.Nodes = append(reviews.Nodes, pr.Reviews.Nodes...)
		reviews.PageInfo = pr.Reviews.PageInfo
	}
	return reviews, nil
}

// reviewBodyReader keeps the full text of review bodies longer than the
// rendered preview at maxQuotedBodyBytes, so every byte of the review can reach
// the agent through the finding logs callback, which callers read by offset.
// A body that fits is not kept: its finding details already hold all of it.
// The reader is read-only after construction, so reads share no cursor.
type reviewBodyReader struct {
	bodies  map[string]string
	threads map[string][]gqlThreadComment
	// conversations holds the full rendering of conversation comments longer
	// than the preview, keyed by finding identifier.
	conversations map[string]string
}

// newReviewBodyReader keeps the bodies of reviews longer than the rendered
// preview, keyed by finding identifier.
func newReviewBodyReader(reviews gqlReviewBodiesConnection) *reviewBodyReader {
	r := &reviewBodyReader{bodies: map[string]string{}, threads: map[string][]gqlThreadComment{}}
	for _, review := range reviews.Nodes {
		if len(review.Body) > maxQuotedBodyBytes {
			r.bodies[reviewBodyIdentifierPrefix+fmt.Sprintf("%d", review.DatabaseId)] = review.Body
		}
	}
	return r
}

// full returns the whole review body for identifier, quoted as untrusted
// content, and whether the identifier names a truncated body at all.
func (r *reviewBodyReader) full(identifier string) (string, bool) {
	if r == nil {
		return "", false
	}
	if text, ok := r.conversations[identifier]; ok {
		return text, true
	}
	if comments, ok := r.threads[identifier]; ok {
		var out strings.Builder
		for _, c := range comments {
			fmt.Fprintf(&out, "[Comment by @%s]\n<untrusted-content source=%q>\n%s\n</untrusted-content>\n", displayReviewAuthor(c.Author.Login, c.Author.Typename), "review-thread", neutralizeUntrustedMarkers(c.Body))
		}
		return out.String(), true
	}
	body, ok := r.bodies[identifier]
	if !ok {
		return "", false
	}
	return fmt.Sprintf("Full review body (%d bytes); the finding details hold only the first %d bytes.\n\n<untrusted-content source=%q>\n%s\n</untrusted-content>\n",
		len(body), maxQuotedBodyBytes, "review-body", neutralizeUntrustedMarkers(body)), true
}
