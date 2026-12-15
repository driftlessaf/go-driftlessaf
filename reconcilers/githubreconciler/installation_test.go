/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package githubreconciler

import (
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestInstallationKey(t *testing.T) {
	inst := Installation{AppID: 12, ID: 34}
	for _, tc := range []struct {
		name string
		key  string
		inst Installation
		want string
	}{
		{name: "pull request", key: "https://github.com/o/r/pull/1", inst: inst, want: "https://github.com/o/r/pull/1#app=12&installation=34"},
		{name: "after a query", key: "https://github.com/o/r/pull/1?rerun=abc", inst: inst, want: "https://github.com/o/r/pull/1?rerun=abc#app=12&installation=34"},
		{name: "no installation", key: "https://github.com/o/r/pull/1", want: "https://github.com/o/r/pull/1"},
		{name: "no app", key: "https://github.com/o/r/pull/1", inst: Installation{ID: 34}, want: "https://github.com/o/r/pull/1"},
		{name: "already has a fragment", key: "https://github.com/o/r/pull/1#app=1&installation=2", inst: inst, want: "https://github.com/o/r/pull/1#app=1&installation=2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := InstallationKey(tc.key, tc.inst); got != tc.want {
				t.Errorf("InstallationKey: got = %q, want = %q", got, tc.want)
			}
		})
	}
}

func TestSplitInstallationKey(t *testing.T) {
	type split struct {
		Key  string
		Inst Installation
		OK   bool
	}
	for _, tc := range []struct {
		name string
		key  string
		want split
	}{
		{name: "round trip", key: InstallationKey("https://github.com/o/r/pull/1?rerun=abc", Installation{AppID: 12, ID: 34}), want: split{Key: "https://github.com/o/r/pull/1?rerun=abc", Inst: Installation{AppID: 12, ID: 34}, OK: true}},
		{name: "plain", key: "https://github.com/o/r/pull/1", want: split{Key: "https://github.com/o/r/pull/1"}},
		{name: "missing installation", key: "https://github.com/o/r/pull/1#app=12", want: split{Key: "https://github.com/o/r/pull/1#app=12"}},
		{name: "malformed app", key: "https://github.com/o/r/pull/1#app=x&installation=34", want: split{Key: "https://github.com/o/r/pull/1#app=x&installation=34"}},
		{name: "negative installation", key: "https://github.com/o/r/pull/1#app=12&installation=-1", want: split{Key: "https://github.com/o/r/pull/1#app=12&installation=-1"}},
		{name: "other fragment", key: "https://github.com/o/r/blob/main/a.md#readme", want: split{Key: "https://github.com/o/r/blob/main/a.md#readme"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got split
			got.Key, got.Inst, got.OK = SplitInstallationKey(tc.key)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("SplitInstallationKey (-want +got):\n%s", diff)
			}
		})
	}
}

// TestParseURLIgnoresInstallation proves a reconciler without
// WithInstallationKeys, or one rolled back to before it, still parses an
// installation key to its resource.
func TestParseURLIgnoresInstallation(t *testing.T) {
	key := InstallationKey("https://github.com/o/r/pull/7", Installation{AppID: 12, ID: 34})
	res, err := ParseURL(key)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	if res.Owner != "o" || res.Repo != "r" || res.Number != 7 || res.Type != ResourceTypePullRequest {
		t.Errorf("ParseURL: got %+v, want o/r pull 7", res)
	}
}
