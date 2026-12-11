/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package prpolicy

import (
	"path"
	"slices"
	"strings"
)

// MergeDeniedPaths returns the floor followed by distinct configured paths.
// The result is a fresh slice and does not alias either input.
func MergeDeniedPaths(floor, configured []string) []string {
	capacity := len(floor) + len(configured)
	seen := make(map[string]struct{}, capacity)
	merged := make([]string, 0, capacity)
	for _, entry := range slices.Concat(floor, configured) {
		if _, ok := seen[entry]; ok {
			continue
		}
		seen[entry] = struct{}{}
		merged = append(merged, entry)
	}
	return merged
}

// matchesDeniedPath matches a directory prefix, exact path, or basename entry.
func matchesDeniedPath(p, entry string) bool {
	switch {
	case strings.HasSuffix(entry, "/"):
		return strings.HasPrefix(p, entry)
	case !strings.Contains(entry, "/"):
		return path.Base(p) == entry
	default:
		return p == entry
	}
}

// ChangedFile is a current path and its pre-rename path, when present.
type ChangedFile struct {
	Path         string
	PreviousPath string
}

// FirstDeniedPath returns the first changed path matched by the deny list.
// Both sides of a rename are screened: the previous filename is how a move
// out of a denied path (or a file smuggled in via rename) still surfaces.
func FirstDeniedPath(files []ChangedFile, denied []string) (matchedPath, entry string, found bool) {
	for _, f := range files {
		for _, p := range []string{f.Path, f.PreviousPath} {
			if p == "" {
				continue
			}
			for _, e := range denied {
				if matchesDeniedPath(p, e) {
					return p, e, true
				}
			}
		}
	}
	return "", "", false
}
