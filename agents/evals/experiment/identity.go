/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package experiment

import (
	"errors"
	"fmt"
	"io/fs"
)

// FixtureIdentity returns a [CaseIdentity] digest of the files at paths in
// fsys, for [Case.Identity]. A path that names a directory contributes every
// file below it, in lexical order. Each file contributes its slash-separated
// path and its content, so editing, adding, renaming, or removing a fixture file
// changes the digest. A symbolic link contributes its target, and only when
// fsys implements [fs.ReadLinkFS].
//
// Name every path the case's Task and scorers read. An error means the case
// cannot be identified: leave Identity empty, because a partial digest would
// let the comparison treat a changed fixture as unchanged.
//
// Pass a confined file system, such as [os.Root.FS] for a fixture directory or
// an embedded file system. Paths must satisfy [fs.ValidPath], so they cannot
// leave fsys.
func FixtureIdentity(fsys fs.FS, paths ...string) (string, error) {
	if len(paths) == 0 {
		return "", errors.New("no fixture paths to identify")
	}

	var parts [][]byte
	for _, p := range paths {
		err := fs.WalkDir(fsys, p, func(name string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			switch {
			case d.IsDir():
				return nil
			case d.Type()&fs.ModeSymlink != 0:
				target, err := fs.ReadLink(fsys, name)
				if err != nil {
					return fmt.Errorf("reading link %q: %w", name, err)
				}
				parts = append(parts, []byte(name), []byte("symlink:"+target))
				return nil
			case !d.Type().IsRegular():
				return fmt.Errorf("%q is not a regular file", name)
			}

			content, err := fs.ReadFile(fsys, name)
			if err != nil {
				return err
			}
			parts = append(parts, []byte(name), content)
			return nil
		})
		if err != nil {
			return "", fmt.Errorf("identifying fixture %q: %w", p, err)
		}
	}

	return CaseIdentity(parts...), nil
}

// IdentifyCases sets each case's Identity to the [FixtureIdentity] of the paths
// that paths returns for the case's Name. It returns an error naming the first
// case that cannot be identified, and leaves that case and the cases after it
// unchanged.
func IdentifyCases[I, O any](fsys fs.FS, cases []Case[I, O], paths func(name string) []string) error {
	for i := range cases {
		identity, err := FixtureIdentity(fsys, paths(cases[i].Name)...)
		if err != nil {
			return fmt.Errorf("identify case %q: %w", cases[i].Name, err)
		}
		cases[i].Identity = identity
	}
	return nil
}
