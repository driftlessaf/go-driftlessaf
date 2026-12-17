/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package markdown renders untrusted text, such as eval case names and model
// comments, into the Markdown of a bot-authored PR comment without letting it
// change the surrounding markup. It imports only the standard library.
package markdown
