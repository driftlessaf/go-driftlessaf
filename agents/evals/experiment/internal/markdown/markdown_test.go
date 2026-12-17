/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package markdown

import "testing"

func TestCodeSpan(t *testing.T) {
	for name, tc := range map[string]struct {
		in   string
		want string
	}{
		"plain":             {in: "case-a", want: "`case-a`"},
		"single backtick":   {in: "a`b", want: "``a`b``"},
		"double backtick":   {in: "a``b", want: "```a``b```"},
		"leading backtick":  {in: "`ab", want: "`` `ab ``"},
		"trailing backtick": {in: "ab`", want: "`` ab` ``"},
		"link injection":    {in: "0` [x](https:e.co)", want: "``0` [x](https:e.co)``"},
		"line ending":       {in: "a\n\nb", want: "`a  b`"},
		"empty":             {in: "", want: "`  `"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := CodeSpan(tc.in); got != tc.want {
				t.Errorf("CodeSpan(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
