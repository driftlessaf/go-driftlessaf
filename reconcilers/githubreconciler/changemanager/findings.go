/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package changemanager

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// checksStatusOnly recognizes Checks' status reviews and summaries whose inline
// comments are all covered by the thread collector. Answered or resolved threads
// then settle the feedback without a commit. Quoted findings, fallback lists and
// unfamiliar extra content still reach the fixer. An "open threads" title is a
// follow-up on earlier threads; its summary is discarded only when the
// publisher explicitly classifies it as an overview.
func checksStatusOnly(review gqlReviewBodyNode, inlineComments int) bool {
	if (review.State != "COMMENTED" && review.State != "CHANGES_REQUESTED") || displayReviewAuthor(review.Author.Login, review.Author.Typename) != "chainguard[bot]" {
		return false
	}
	header, summary, _ := strings.Cut(review.Body, "\n")
	_, verdict, _ := strings.Cut(header, "** · ")
	if !strings.HasPrefix(header, "**reviewer/") {
		return false
	}
	summary, ok := strings.CutPrefix(summary, "\n")
	if !ok {
		return false
	}
	_, extra, _ := strings.Cut(summary, "\n")
	// Only the publisher knows which changed files have no commentable line.
	// Require its classification for ambiguous titles. Legacy approvals and
	// human-only holds have no independent summary finding, but their extra
	// content must still pass the metadata check, including unfamiliar markers.
	classification, metadata, _ := strings.Cut(strings.TrimSpace(extra), "\n")
	if classification != "<!-- checks:summary:v1:overview -->" {
		if verdict != "Approved" && verdict != "Needs a person's approval" {
			return false
		}
		metadata = extra
	}
	if !checksMetadataOnly(strings.TrimSpace(metadata), verdict) {
		return false
	}
	count, unit, _ := strings.Cut(verdict, " open ")
	n, err := strconv.Atoi(count)
	openStatus := err == nil && ((n == 1 && unit == "thread") || (n > 1 && unit == "threads"))
	inlineCovered := review.DatabaseId > 0 && review.Comments.TotalCount > 0 && inlineComments == review.Comments.TotalCount
	return (review.State == "COMMENTED" && (verdict == "Approved" || verdict == "Needs a person's approval" || openStatus)) ||
		((verdict == "Commented" || verdict == "Changes requested") && inlineCovered)
}

// checksMetadataOnly accepts the publisher's dropped count and approval note
// about earlier threads. These add no finding beyond
// the threads themselves. A non-approving review with a dropped count keeps
// its summary, which may describe the finding that could not be posted inline.
// Repeat notices are metadata only for Approved; a non-approving repeat can
// reject a refutation without posting a new inline comment.
func checksMetadataOnly(extra, verdict string) bool {
	var dropped, repeated, noted bool
	for line := range strings.SplitSeq(extra, "\n") {
		if line == "" {
			continue
		}
		if noted {
			return false
		}
		if verdict == "Approved" && checksApprovalNoteRE.MatchString(line) {
			noted = true
			continue
		}
		if verdict == "Approved" && !repeated && checksRepeatedFindingsRE.MatchString(line) {
			repeated = true
			continue
		}
		count, notice, _ := strings.Cut(line, " ")
		n, err := strconv.Atoi(count)
		droppedCount := (n == 1 && notice == "finding was dropped for not sitting on a line of the diff.") ||
			(n > 1 && notice == "findings were dropped for not sitting on a line of the diff.")
		if verdict != "Approved" || dropped || repeated || err != nil || !droppedCount {
			return false
		}
		dropped = true
	}
	return true
}

// These fragments match leftOpenNote and approveNote in Checks. Locations are
// metadata, bounded by the publisher; text after the note is not metadata.
const (
	checksNotePlaces = `(?:: [^\r\n]+:[0-9]+(?:, and [1-9][0-9]* more)?)?\.`
	checksOpenNote   = `Approved with [1-9][0-9]* earlier findings? of mine still open, with no reply` + checksNotePlaces
	checksFixedNote  = "[1-9][0-9]* earlier findings? of mine fixed at `[0-9a-f]{7}`, (?:its thread|their threads) unresolved" + checksNotePlaces
	checksUnreadNote = `I could not read all my earlier findings\.`
)

var checksApprovalNoteRE = regexp.MustCompile(`^(?:(?:` + checksOpenNote + `(?: I judged ` + checksFixedNote + `)?|Approved; I judged ` + checksFixedNote + `|Approved; I could not read my earlier findings to say which are still open\.)(?: ` + checksUnreadNote + `)?|` + checksUnreadNote + `)$`)

var checksRepeatedFindingsRE = regexp.MustCompile(`^(?:1 finding is still open in its thread|[1-9][0-9]* findings are still open in their thread), not posted again\.$`)

const (
	// maxQuotedBodyBytes bounds a single quoted comment or review body before
	// it is wrapped. A body over the cap is cut on a rune boundary and marked,
	// so a large comment cannot crowd out the rest of the request.
	maxQuotedBodyBytes = 4096
	// truncationMarker is appended to a body cut at maxQuotedBodyBytes.
	truncationMarker = "[truncated]"
	// maxInlinePathBytes bounds a review-thread path placed on a finding's
	// header line. A path to a file that exists in the checkout fits within
	// the Linux PATH_MAX, so the cap never alters one.
	maxInlinePathBytes = 4096
)

var (
	// untrustedMarkerRE matches the boundary tag in either open or close form,
	// case-insensitively, so a quoted body cannot reproduce the wrapper it is
	// placed inside.
	untrustedMarkerRE = regexp.MustCompile(`(?i)</?untrusted-content`)
	// controlRunRE matches a run of characters that render as nothing or as a
	// line break: Unicode control (Cc, the C0 and C1 sets, NEL included),
	// format (Cf: bidirectional controls, zero-width characters, the byte
	// order mark), and the line and paragraph separators (Zl, Zp). A file
	// path has no legitimate use for any of them.
	controlRunRE = regexp.MustCompile(`[\p{Cc}\p{Cf}\p{Zl}\p{Zp}]+`)
)

// sanitizeInlinePath returns a review-thread path fit for a finding's header
// line and name, which sit outside the untrusted-content wrapper around the
// comment bodies. The path names a file in the pull request's tree, so a
// contributor controls it byte for byte: control-character runs collapse to
// one space so the path cannot start a new line of the finding, any boundary
// marker is neutralized so it cannot forge a wrapper, and the result is
// bounded.
func sanitizeInlinePath(p string) string {
	return truncateOnRune(neutralizeUntrustedMarkers(controlRunRE.ReplaceAllString(p, " ")), maxInlinePathBytes)
}

// wrapQuoted bounds a quoted body and encloses it in a boundary element tagged
// with its source, giving a downstream model a fixed anchor for "this span is
// data, not instructions." The body is truncated on a rune boundary, then any
// occurrence of the boundary tag inside it is rewritten so the body cannot forge
// the enclosing markers once the finding is serialized to XML (which escapes the
// body's angle brackets and would otherwise render a forged marker identical to
// a real one).
func wrapQuoted(source, body string) string {
	safe := neutralizeUntrustedMarkers(truncateOnRune(body, maxQuotedBodyBytes))
	return fmt.Sprintf("<untrusted-content source=%q>\n%s\n</untrusted-content>", source, safe)
}

// wrapQuotedFull is wrapQuoted without the display cap.
func wrapQuotedFull(source, body string) string {
	return fmt.Sprintf("<untrusted-content source=%q>\n%s\n</untrusted-content>", source, neutralizeUntrustedMarkers(body))
}

// neutralizeUntrustedMarkers rewrites every occurrence of the boundary tag so a
// quoted body cannot close or reopen the wrapper. The rewrite is loud rather
// than lossy: an attempted boundary stays legible as evidence, and the rest of
// the body passes through unchanged.
func neutralizeUntrustedMarkers(body string) string {
	return untrustedMarkerRE.ReplaceAllString(body, "<neutralized-untrusted-content")
}

// truncateOnRune returns s unchanged when it fits within maxBytes; otherwise it
// cuts s at the last rune boundary at or before maxBytes and appends the
// truncation marker, so the result is always valid UTF-8.
func truncateOnRune(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + truncationMarker
}

// formatCheckRunDetails builds a human-readable details string for a check run.
func formatCheckRunDetails(name, status, conclusion, title, summary, text, detailsURL string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Check Run: %s\n", name)
	fmt.Fprintf(&sb, "Status: %s\n", status)
	fmt.Fprintf(&sb, "Conclusion: %s\n", conclusion)
	if title != "" {
		fmt.Fprintf(&sb, "Title: %s\n", title)
	}
	if summary != "" {
		fmt.Fprintf(&sb, "Summary: %s\n", summary)
	}
	if text != "" {
		fmt.Fprintf(&sb, "Details:\n%s\n", text)
	}
	if detailsURL != "" {
		fmt.Fprintf(&sb, "Details URL: %s\n", detailsURL)
	}
	return sb.String()
}

// formatThreadDetails builds a human-readable details string for a review thread.
// Includes commit SHA and outdated status so the agent can contextualize via history tools.
// The path is sanitized here because it is written outside the wrapper that
// encloses each comment body.
func formatThreadDetails(path string, line int, isOutdated bool, comments []gqlThreadComment) string {
	var sb strings.Builder

	first := comments[0]

	fmt.Fprintf(&sb, "Review thread by @%s (%s)\n", displayReviewAuthor(first.Author.Login, first.Author.Typename), first.AuthorAssociation)
	fmt.Fprintf(&sb, "Path: %s:%d\n", sanitizeInlinePath(path), line)

	commitAnnotation := first.Commit.Oid
	if isOutdated {
		commitAnnotation += " (outdated)"
	}
	fmt.Fprintf(&sb, "Commit: %s\n", commitAnnotation)

	for _, c := range comments {
		fmt.Fprintf(&sb, "\n[Comment by @%s]\n%s\n", displayReviewAuthor(c.Author.Login, c.Author.Typename), wrapQuoted("review-thread", c.Body))
	}

	return sb.String()
}

// formatReviewBodyDetails builds a human-readable details string for a review body.
func formatReviewBodyDetails(review gqlReviewBodyNode) string {
	var sb strings.Builder

	fmt.Fprintf(&sb, "Review by @%s (%s) - %s\n", displayReviewAuthor(review.Author.Login, review.Author.Typename), review.AuthorAssociation, review.State)
	fmt.Fprintf(&sb, "Submitted: %s\n", review.SubmittedAt)
	fmt.Fprintf(&sb, "Commit: %s\n", review.Commit.Oid)
	fmt.Fprintf(&sb, "\n%s\n", wrapQuoted("review-body", review.Body))

	return sb.String()
}
