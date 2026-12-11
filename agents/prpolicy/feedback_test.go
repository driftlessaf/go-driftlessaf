/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package prpolicy

import (
	"testing"
	"time"

	"github.com/shurcooL/githubv4"
)

func TestHasHumanFeedback(t *testing.T) {
	now := githubv4.DateTime{Time: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)}
	for _, tc := range []struct {
		name          string
		author        string
		reviews       []Review
		threads       []Thread
		authorResolve bool
		want          bool
	}{
		{name: "no review"},
		{name: "nonempty summary", reviews: []Review{{Author: "reviewer", State: "COMMENTED", Body: "Please add a test."}}, want: true},
		{name: "own feedback excluded", author: "AUTHOR", reviews: []Review{{Author: "author", State: "COMMENTED", Body: "Repaired."}}},
		{name: "bot feedback excluded", reviews: []Review{{Author: "reviewer[bot]", State: "CHANGES_REQUESTED"}}},
		{name: "read-only approval cannot clear feedback", reviews: []Review{{Author: "reviewer", State: "COMMENTED", Body: "Please add a test."}, {Author: "other", State: "APPROVED"}}, want: true},
		{name: "another writer can clear a summary", reviews: []Review{{Author: "reviewer", State: "COMMENTED", Body: "Please add a test."}, {Author: "other", State: "APPROVED", AuthorCanPushToRepository: true}}},
		{name: "sort decisions by time", reviews: []Review{{Author: "other", State: "APPROVED", AuthorCanPushToRepository: true, SubmittedAt: githubv4.DateTime{Time: now.Add(time.Minute)}}, {Author: "reviewer", State: "CHANGES_REQUESTED", SubmittedAt: now}}},
		{name: "resolved inline feedback", reviews: []Review{{NodeID: "review", Author: "reviewer", State: "COMMENTED"}}, threads: []Thread{{ReviewIDs: []githubv4.ID{"review"}, IsResolved: true, ResolvedByAuthor: "reviewer"}}},
		{name: "author cannot clear feedback", author: "factory[bot]", reviews: []Review{{NodeID: "review", Author: "reviewer", State: "COMMENTED"}}, threads: []Thread{{ReviewIDs: []githubv4.ID{"review"}, IsResolved: true, ResolvedByAuthor: "factory[bot]"}}, want: true},
		{name: "existing explicit bot resolution opt-in", author: "factory[bot]", reviews: []Review{{NodeID: "review", Author: "reviewer", State: "COMMENTED"}}, threads: []Thread{{ReviewIDs: []githubv4.ID{"review"}, IsResolved: true, ResolvedByAuthor: "factory[bot]"}}, authorResolve: true},
		{name: "missing thread is not resolution", reviews: []Review{{NodeID: "review", Author: "reviewer", State: "COMMENTED"}}, want: true},
		{name: "truncated thread fails closed", reviews: []Review{{NodeID: "review", Author: "reviewer", State: "COMMENTED"}}, threads: []Thread{{ReviewIDs: []githubv4.ID{"review"}, IsResolved: true, CommentsTruncated: true}}, want: true},
		{name: "author dismissal keeps hold", author: "factory[bot]", reviews: []Review{{Author: "reviewer", State: "DISMISSED", DismissedFromState: "CHANGES_REQUESTED", DismissedByAuthor: "factory[bot]"}}, want: true},
		{name: "independent dismissal clears request", author: "factory[bot]", reviews: []Review{{Author: "reviewer", State: "DISMISSED", DismissedFromState: "CHANGES_REQUESTED", DismissedByAuthor: "maintainer"}}},
		{name: "unknown state fails closed", reviews: []Review{{Author: "reviewer", State: "UNKNOWN"}}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := HasHumanFeedback(tc.reviews, tc.threads, tc.author, tc.authorResolve); got != tc.want {
				t.Errorf("HasHumanFeedback() = %v, want %v", got, tc.want)
			}
		})
	}
}
