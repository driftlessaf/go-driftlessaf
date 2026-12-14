/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package frameworktext

import "fmt"

// GeminiMaxTokens is the user turn that the Gemini executor appends after a
// turn that stopped at the output token limit, before it retries the turn.
const GeminiMaxTokens = "Your response exceeded the maximum output token limit. Please provide a more concise response that focuses on the most critical information while still completing the task."

// GeminiMalformedCall is the user turn that the Gemini executor appends after
// a turn with a malformed function call, before it retries the turn. functions
// names the functions the model can call.
func GeminiMalformedCall(functions []string) string {
	const format = "The function call was malformed. Please try again using the available functions: %v"
	return fmt.Sprintf(format, functions)
}

// GeminiEmptyTurn is the user turn that the Gemini executor appends after an
// empty turn, before it retries the turn.
const GeminiEmptyTurn = "Your last response was empty. Please continue: either call one of the available functions or provide your answer as text."

// ChatEmptyTurn is the user turn that the Chat Completions executor appends
// after an empty turn, before it retries the turn.
const ChatEmptyTurn = "Your last response was empty. Please continue: call one of the available tools or provide your answer as text."

// ChatInvalidToolArguments is the user turn that the Chat Completions executor
// appends after a turn in which a tool call's arguments were not valid JSON,
// before it retries the turn. tools names the tools the model can call.
func ChatInvalidToolArguments(tools []string) string {
	const format = "One or more tool calls contained invalid JSON arguments, so no tools were executed. Try the complete tool-call turn again using JSON objects for the available tools: %v."
	return fmt.Sprintf(format, tools)
}
