/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metapathreconciler

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/go-github/v88/github"
)

// CheckDetails holds the diagnostics found during PR analysis.
// It implements the statusmanager.Annotated and Markdown() interfaces
// so that diagnostics appear as check run annotations and markdown output.
type CheckDetails struct {
	Diagnostics        []Diagnostic `json:"diagnostics,omitempty"`
	OmittedDiagnostics int          `json:"omittedDiagnostics,omitempty"`
	Identity           string       `json:"-"`
}

// Reserve room for the status envelope and markers within GitHub's summary limit.
const maxCheckDetailsBytes = 60_000

func reviewCheckDetails(identity string, diagnostics []Diagnostic) (CheckDetails, error) {
	for keep := len(diagnostics); ; keep = min(keep-1, maxAnnotations) {
		details := CheckDetails{
			Diagnostics:        diagnostics[:keep],
			OmittedDiagnostics: len(diagnostics) - keep,
			Identity:           identity,
		}
		// Four-space indentation conservatively accounts for the details being
		// nested inside the status JSON, alongside their Markdown representation.
		encoded, err := json.MarshalIndent(details, "", "    ")
		if err != nil {
			return CheckDetails{}, fmt.Errorf("marshal review details: %w", err)
		}
		if len(encoded)+len(details.Markdown()) <= maxCheckDetailsBytes {
			return details, nil
		}
		if keep == 0 {
			return CheckDetails{}, fmt.Errorf("review details exceed %d-byte budget without diagnostics", maxCheckDetailsBytes)
		}
	}
}

// maxAnnotations is the GitHub API limit for check run annotations per update.
const maxAnnotations = 50

// Annotations converts diagnostics to GitHub check run annotations.
func (d CheckDetails) Annotations() []*github.CheckRunAnnotation {
	limit := min(len(d.Diagnostics), maxAnnotations)
	annotations := make([]*github.CheckRunAnnotation, 0, limit)
	for _, diag := range d.Diagnostics[:limit] {
		line := diag.Line
		if line == 0 {
			line = 1
		}
		annotations = append(annotations, &github.CheckRunAnnotation{
			Path:            new(diag.Path),
			StartLine:       new(line),
			EndLine:         new(line),
			AnnotationLevel: new("warning"),
			Title:           new(diag.Rule),
			Message:         new(diag.Message),
		})
	}
	return annotations
}

// Markdown renders the diagnostics as a markdown summary for the check run.
func (d CheckDetails) Markdown() string {
	if len(d.Diagnostics) == 0 && d.OmittedDiagnostics == 0 {
		return ""
	}

	var sb strings.Builder
	if d.OmittedDiagnostics > 0 {
		fmt.Fprintf(&sb, "**Showing %d of %d issues.** Additional issues were omitted to fit GitHub's check output limit.\n\n", len(d.Diagnostics), len(d.Diagnostics)+d.OmittedDiagnostics)
	}
	if len(d.Diagnostics) == 0 {
		return sb.String()
	}

	// Collect unique files.
	seen := make(map[string]struct{}, len(d.Diagnostics))
	for _, diag := range d.Diagnostics {
		seen[diag.Path] = struct{}{}
	}
	sb.WriteString("**Files with issues:**\n")
	for path := range seen {
		fmt.Fprintf(&sb, "- `%s`\n", path)
	}

	sb.WriteString("\n| File | Line | Rule | Message |\n")
	sb.WriteString("|------|------|------|---------|\n")
	for _, diag := range d.Diagnostics {
		line := "-"
		if diag.Line > 0 {
			line = strconv.Itoa(diag.Line)
		}
		fmt.Fprintf(&sb, "| `%s` | %s | %s | %s |\n", diag.Path, line, diag.Rule, diag.Message)
	}

	if d.Identity != "" {
		fmt.Fprintf(&sb, "\nTo skip this check, apply the `skip:%s` label to the PR.\n", d.Identity)
	}

	return sb.String()
}
