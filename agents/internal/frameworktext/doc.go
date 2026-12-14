/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package frameworktext holds the framework's own text that later changes
// may vary by model: the descriptions of the reasoning parameter injected
// into tool and submit schemas, the user turns appended mid-run to redirect,
// finalize or recover a run, and the results returned for an unknown tool.
// Other text the framework sends, such as its own tools' descriptions,
// tool-argument parse errors and the note on a shortened tool result, stays
// with the code that sends it.
//
// The package holds text only. A fixed text is a constant; a text with a
// runtime value is a function of typed parameters, with its format string a
// constant inside it. Which text a run sends, and the message role, content
// block and JSON shape around it, are decided at the call site.
//
// A change to any text here changes what every agent on that executor sends,
// on every run. It changes the framework-text golden files under each
// executor's testdata/framework-text directory, which need a person's
// approval, and it needs an eval that shows the new text does no worse.
package frameworktext
