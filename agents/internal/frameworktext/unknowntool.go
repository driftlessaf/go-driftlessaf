/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package frameworktext

import "fmt"

// UnknownTool is the error that the Claude and Chat Completions executors
// return as the result of a call to a tool, named name, that the model wasn't
// given. The call site sends it beside the list of tools the model can call.
func UnknownTool(name string) string {
	const format = "unknown tool: %q"
	return fmt.Sprintf(format, name)
}

// GeminiUnknownFunction is the error that the Gemini executor returns as the
// function response to a call to a function, named name, that the model wasn't
// given.
func GeminiUnknownFunction(name string) string {
	const format = "Unknown function: %s"
	return fmt.Sprintf(format, name)
}

// ResponsesUnknownTool is the error that the Responses executor returns as the
// output of a call to a tool that the model wasn't given.
const ResponsesUnknownTool = "unknown tool; use an advertised function"
