/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package markdown

import "strings"

// CodeFence returns a backtick fence longer than the longest run of backticks
// in s, so the text cannot close the block early.
func CodeFence(s string) string {
	return strings.Repeat("`", max(longestBacktickRun(s)+1, 3))
}

// CodeSpan renders s as an inline code span. The delimiter is a backtick run
// longer than the longest backtick run in s, so a name that carries backticks
// cannot close the span and put live markdown (for example a link) into the
// bot-authored comment. A line ending becomes a space, because a blank line
// ends the paragraph and leaves the span unclosed.
func CodeSpan(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' {
			return ' '
		}
		return r
	}, s)
	delim := strings.Repeat("`", longestBacktickRun(s)+1)
	// A leading or trailing backtick joins the delimiter run and changes its
	// length, and a renderer strips one space from each side of padded content, so
	// pad both sides in those cases.
	pad := s == "" || strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") ||
		(strings.HasPrefix(s, " ") && strings.HasSuffix(s, " "))
	if pad {
		return delim + " " + s + " " + delim
	}
	return delim + s + delim
}

// longestBacktickRun returns the length of the longest run of backticks in s.
func longestBacktickRun(s string) int {
	longest, run := 0, 0
	for _, r := range s {
		if r != '`' {
			run = 0
			continue
		}
		run++
		longest = max(longest, run)
	}
	return longest
}
