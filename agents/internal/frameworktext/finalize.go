/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package frameworktext

import "fmt"

// PromptBudgetFinalize is the user turn that the Claude executor appends when
// a turn's prompt tokens reach the configured threshold, asking the model to
// call the submit tool, named submitTool.
func PromptBudgetFinalize(submitTool string) string {
	const format = "This conversation is close to the model's context limit and cannot grow much further. Call the %s tool now to return your result based on what you have found so far; if it is rejected, fix it with as few tool calls as possible."
	return fmt.Sprintf(format, submitTool)
}

// DeadlineFinalize is the user turn that the Claude executor appends when the
// run's context deadline is near, asking the model to call the submit tool,
// named submitTool.
func DeadlineFinalize(submitTool string) string {
	const format = "The time allowed for this run is almost over. Call the %s tool now to return your result based on what you have found so far; if it is rejected, fix it with as few tool calls as possible."
	return fmt.Sprintf(format, submitTool)
}

// EarlyFinalize is the user turn that the Claude executor appends when the run
// reaches the configured number of tool calls, asking the model to call the
// submit tool, named submitTool.
func EarlyFinalize(submitTool string) string {
	const format = "You have gathered enough evidence. Call the %s tool now to return your result based on what you have found so far."
	return fmt.Sprintf(format, submitTool)
}

// RefusalNudge is the user turn that the Claude executor appends after a
// refusal in the given classifier category, when refusal nudges are enabled,
// before it retries the turn. It does not ask the model to
// explain or reproduce whatever triggered the classifier, which would risk
// tripping it again, and steers toward tool calls: bare single-turn
// completions over classifier-sensitive content refuse far more often than
// the same content read inside an agentic tool loop.
func RefusalNudge(category string) string {
	const format = "Your previous response was blocked by an automated safety classifier (category: %s). " +
		"Do not attempt to reproduce, quote, or explain whatever triggered it. " +
		"Continue the task now by calling one of your available tools rather than replying with text."
	return fmt.Sprintf(format, category)
}

// RefusedTurnPlaceholder is the assistant turn that the Claude executor sends
// in place of a refused turn whose content is empty. An assistant message with
// no content blocks is invalid, so something must occupy the turn to keep the
// user and assistant turns alternating before RefusalNudge is appended. It
// states only the fact of the refusal, never anything about what triggered it.
const RefusedTurnPlaceholder = "[response withheld by Anthropic's safety classifier]"
