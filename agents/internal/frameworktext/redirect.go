/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package frameworktext

import "fmt"

// SubmitRedirect is the user turn that the Claude, Gemini and Chat Completions
// executors append after a turn that answered in plain text instead of calling
// the submit tool, named submitTool.
func SubmitRedirect(submitTool string) string {
	const format = "You must call the %s tool to return your response. Do not respond with plain text. If you encountered an error or cannot complete the task, call %s with an appropriate error or summary."
	return fmt.Sprintf(format, submitTool, submitTool)
}

// WorkFirstRedirect is the user turn that the Claude executor appends instead
// of SubmitRedirect after a text-only turn, when the model can't be forced to
// call a tool and the run still has room to work. Such a turn is usually a
// statement of intent ("I'll now run X") rather than a finished task, so the
// text asks for that work as tool calls, with the submit tool, named
// submitTool, only at the end.
func WorkFirstRedirect(submitTool string) string {
	const format = "Your last message was text, which nothing reads. If it described work still to do, do that work now with tool calls. Call the %s tool only when the task is complete, or when you cannot complete it, with what you established and what blocked you."
	return fmt.Sprintf(format, submitTool)
}

// ResponsesContinue is the user turn that the Responses executor appends after
// a turn that called no tool.
const ResponsesContinue = "Continue using the available tools, then submit the complete result with the terminal tool."
