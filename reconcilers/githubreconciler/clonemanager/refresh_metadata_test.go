/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package clonemanager

import (
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
)

func TestRefreshBase(t *testing.T) {
	base := plumbing.NewHash("1111111111111111111111111111111111111111")
	head := plumbing.NewHash("2222222222222222222222222222222222222222")
	for _, tc := range []struct {
		name, message string
		parents       []plumbing.Hash
		want          plumbing.Hash
		wantError     bool
	}{
		{name: "legacy first parent", message: RefreshCommitMessage, parents: []plumbing.Hash{base, head}, want: base},
		{name: "ordinary final merge", message: RefreshCommitMessage + "\n\nRefresh-Base: " + base.String(), parents: []plumbing.Hash{head, base}, want: base},
		{name: "ordinary commit", message: "fix: change", parents: []plumbing.Hash{head, base}},
		{name: "unrelated merge", message: "Merge main", parents: []plumbing.Hash{base, head}},
		{name: "legacy single parent is not a refresh", message: RefreshCommitMessage, parents: []plumbing.Hash{head}},
		{name: "invalid trailer", message: RefreshCommitMessage + "\n\nRefresh-Base: invalid", parents: []plumbing.Hash{head, base}, wantError: true},
		{name: "trailer cannot choose another parent", message: RefreshCommitMessage + "\n\nRefresh-Base: " + base.String(), parents: []plumbing.Hash{base, head}, wantError: true},
		{name: "duplicate trailers refused", message: RefreshCommitMessage + "\n\nRefresh-Base: " + base.String() + "\nRefresh-Base: " + head.String(), parents: []plumbing.Hash{head, base}, wantError: true},
		{name: "trailer without merge refused", message: RefreshCommitMessage + "\n\nRefresh-Base: " + base.String(), parents: []plumbing.Hash{base}, wantError: true},
		{name: "zero legacy base refused", message: RefreshCommitMessage, parents: []plumbing.Hash{plumbing.ZeroHash, head}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := RefreshBase(tc.message, tc.parents)
			if got != tc.want || (err != nil) != tc.wantError {
				t.Errorf("RefreshBase: got %s, %v; want %s, error=%t", got, err, tc.want, tc.wantError)
			}
		})
	}
}
