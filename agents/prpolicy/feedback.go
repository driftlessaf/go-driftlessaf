/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package prpolicy

import (
	"slices"
	"strings"

	"github.com/shurcooL/githubv4"
)

// Review holds the relevant fields from a PR review.
type Review struct {
	// NodeID is the review's GraphQL global ID. Thread.ReviewIDs uses it
	// to attribute thread comments to their reviews.
	NodeID   githubv4.ID
	Author   string // login of the reviewer
	State    string // PENDING, COMMENTED, APPROVED, CHANGES_REQUESTED, DISMISSED
	CommitID string // OID of the commit the review was submitted against ("" if unknown)
	// Body is the review's top-level comment text — a COMMENTED review can
	// carry feedback here with no inline thread at all.
	Body string
	// SubmittedAt orders reviews explicitly for HasHumanFeedback's "latest
	// decision wins" reduction, rather than relying on the reviews
	// connection's unspecified default order.
	SubmittedAt githubv4.DateTime
	// AuthorCanPushToRepository is GitHub's direct repository-permission signal.
	// Only approvals from authors with push access may clear another reviewer's
	// outstanding feedback.
	AuthorCanPushToRepository bool
	// DismissedFromState and DismissedByAuthor come from the matching
	// ReviewDismissedEvent. GitHub mutates the review itself to DISMISSED, so
	// the event is the only source of the prior state and dismissing actor.
	DismissedFromState string
	DismissedByAuthor  string
}

// Thread holds the resolution state of a PR review-comment thread.
type Thread struct {
	// ReviewIDs are the GraphQL node IDs of every review that commented in
	// this thread (root and replies), not just whoever started it.
	ReviewIDs  []githubv4.ID
	IsResolved bool
	// ResolvedByAuthor is the login of whoever resolved the thread, or "" if
	// unresolved. HasHumanFeedback ignores the PR author's own resolutions
	// unless botAuthorResolves permits them.
	ResolvedByAuthor string
	// CommentsTruncated is true when the thread has more comments than the
	// fetch's page cap, so a review's absence from ReviewIDs here is not
	// proof it didn't comment in this thread — see commentedReviewBlocks.
	CommentsTruncated bool
}

// HasHumanFeedback reports whether the PR has unaddressed feedback from a
// human (non-bot, non-author) reviewer: an active CHANGES_REQUESTED, or a
// COMMENTED review (body text or an unresolved thread) not superseded by a
// later APPROVED review from any reviewer with push access, not just the same
// one — approval is a property of the PR, not a per-reviewer negotiation,
// matching GitHub's own review model.
//
// The PR's own author is skipped: replying to a review, including one of the
// bot's own findings, files a COMMENTED review under your own name, so
// without this exemption answering feedback on your own PR disqualified it.
//
// botAuthorResolves lets a bot PR author's own thread resolutions count as
// addressed. It applies only when author ends in "[bot]".
func HasHumanFeedback(reviews []Review, threads []Thread, author string, botAuthorResolves bool) bool {
	// Order explicitly by submission time rather than trusting the reviews
	// connection's fetch order: "latest decision wins" below depends on it.
	// Stable so reviews with an equal (e.g. unset) timestamp keep the fetch
	// order rather than an arbitrary one.
	ordered := slices.Clone(reviews)
	slices.SortStableFunc(ordered, func(a, b Review) int {
		return a.SubmittedAt.Compare(b.SubmittedAt.Time)
	})

	var changesRequested bool
	sinceDecision := make([]Review, 0, 1)
	for _, r := range ordered {
		if r.Author == "" || strings.EqualFold(r.Author, author) || strings.HasSuffix(r.Author, "[bot]") {
			continue
		}
		switch r.State {
		case "CHANGES_REQUESTED":
			changesRequested = true
			sinceDecision = nil
		case "APPROVED":
			// GitHub accepts reviews from read-only users, but only a reviewer
			// with push access may clear someone else's outstanding feedback.
			if r.AuthorCanPushToRepository {
				changesRequested = false
				sinceDecision = nil
			}
		case "DISMISSED":
			// GitHub mutates the original review to DISMISSED. Preserve a change
			// request when the PR author dismissed it, or when the matching event
			// is unavailable; a later trusted approval can still supersede it.
			if r.DismissedFromState == "APPROVED" {
				continue
			}
			if r.DismissedFromState == "CHANGES_REQUESTED" &&
				r.DismissedByAuthor != "" &&
				!strings.EqualFold(r.DismissedByAuthor, author) {
				continue
			}
			changesRequested = true
			sinceDecision = nil
		case "COMMENTED":
			sinceDecision = append(sinceDecision, r)
		case "PENDING":
			// A draft review, not yet submitted; not a decision or feedback.
		default:
			// An unrecognized review state must fail the whole check closed,
			// not silently read as if nothing happened.
			return true
		}
	}

	if changesRequested {
		return true
	}
	authorResolves := botAuthorResolves && strings.HasSuffix(author, "[bot]")
	for _, c := range sinceDecision {
		if commentedReviewBlocks(c, threads, author, authorResolves) {
			return true
		}
	}
	return false
}

// commentedReviewBlocks reports whether a COMMENTED review still has
// unaddressed feedback: non-empty body text, or a thread it commented in
// that is unresolved or was resolved by the PR author. The author is this
// gate's adversary, and letting them self-resolve would defeat the gate,
// unless authorResolves says the author is a bot the caller trusts to address
// review feedback and resolve the thread itself.
func commentedReviewBlocks(review Review, threads []Thread, prAuthor string, authorResolves bool) bool {
	if strings.TrimSpace(review.Body) != "" {
		return true
	}
	// A truncated thread anywhere means ReviewIDs could be incomplete for any
	// thread, not just the truncated one: this review's absence from a
	// resolved thread's list doesn't rule out an unresolved comment sitting
	// beyond another truncated thread's cap. Fail closed rather than risk it.
	if slices.ContainsFunc(threads, func(t Thread) bool { return t.CommentsTruncated }) {
		return true
	}
	hasThread := false
	for _, t := range threads {
		if !slices.Contains(t.ReviewIDs, review.NodeID) {
			continue
		}
		hasThread = true
		if !t.IsResolved || (!authorResolves && strings.EqualFold(t.ResolvedByAuthor, prAuthor)) {
			return true
		}
	}
	// No thread at all (e.g. a deleted comment) fails closed too.
	return !hasThread
}
