/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package linearreconciler

import (
	"strconv"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestFindTeamIDByKey(t *testing.T) {
	for _, tc := range []struct {
		name     string
		key      string
		response string
		want     string
		wantErr  bool
	}{{
		name:     "found",
		key:      "SEC",
		response: `{"data":{"teams":{"nodes":[{"id":"team-uuid","key":"SEC"}]}}}`,
		want:     "team-uuid",
	}, {
		name:     "lower-case key",
		key:      "sec",
		response: `{"data":{"teams":{"nodes":[{"id":"team-uuid","key":"SEC"}]}}}`,
		want:     "team-uuid",
	}, {
		name:     "no team",
		key:      "SEC",
		response: `{"data":{"teams":{"nodes":[]}}}`,
		wantErr:  true,
	}, {
		// Only a matching key counts, whatever the filter let through.
		name:     "other key",
		key:      "SEC",
		response: `{"data":{"teams":{"nodes":[{"id":"other-uuid","key":"SECOPS"}]}}}`,
		wantErr:  true,
	}, {
		name:     "graphql error",
		key:      "SEC",
		response: `{"errors":[{"message":"boom"}]}`,
		wantErr:  true,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			c, gotVars := recordingServer(t, tc.response)

			got, err := c.FindTeamIDByKey(t.Context(), tc.key)
			if (err != nil) != tc.wantErr {
				t.Fatalf("FindTeamIDByKey error: got = %v, want error = %t", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("FindTeamIDByKey: got = %q, want = %q", got, tc.want)
			}

			if got, want := len(*gotVars), 1; got != want {
				t.Fatalf("request count: got = %d, want = %d", got, want)
			}
			wantFilter := map[string]any{"key": map[string]any{"eqIgnoreCase": tc.key}}
			if diff := cmp.Diff(wantFilter, (*gotVars)[0]["filter"]); diff != "" {
				t.Errorf("filter (-want +got):\n%s", diff)
			}
		})
	}
}

// A blank key is rejected before any request is sent.
func TestFindTeamIDByKey_RequiresKey(t *testing.T) {
	for _, key := range []string{"", " "} {
		t.Run(strconv.Quote(key), func(t *testing.T) {
			c, gotVars := recordingServer(t)

			_, err := c.FindTeamIDByKey(t.Context(), key)
			if err == nil {
				t.Fatalf("FindTeamIDByKey(%q): got nil error, want one", key)
			}
			if got := len(*gotVars); got != 0 {
				t.Errorf("requests sent: got = %d, want = 0", got)
			}
		})
	}
}
