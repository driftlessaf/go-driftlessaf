/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package frameworktext

// ClaudeToolReasoning describes the reasoning parameter that toolcall/claudetool
// injects into every tool's schema for Claude. It asks for a short note on the
// call, not for the model's reasoning: Claude's reasoning_extraction safety
// classifier can refuse a turn of a tool loop whose tools ask the model to
// explain its reasoning in a tool input.
// See https://platform.claude.com/docs/en/build-with-claude/refusals-and-fallback#keep-reasoning-in-thinking-blocks
const ClaudeToolReasoning = "In one short sentence, say what this call is for."

// ToolReasoning describes the reasoning parameter that toolcall/googletool and
// toolcall/openaistool inject into every tool's schema for Gemini and Chat
// Completions.
const ToolReasoning = "Explain why you are making this tool call and what you hope to accomplish."

// ResponsesToolReasoning describes the reasoning parameter that the Responses
// executor injects into every tool's schema.
const ResponsesToolReasoning = "Why this tool is needed."

// ClaudeSubmitReasoning describes the reasoning parameter of the submit tool's
// schema that submitresult builds for Claude. It asks for a short explanation of the result
// and the evidence behind it, not for the model's reasoning: Claude's
// reasoning_extraction safety classifier can refuse a turn of a tool loop
// whose tools ask the model to put its reasoning in a tool input.
// See https://platform.claude.com/docs/en/build-with-claude/refusals-and-fallback#keep-reasoning-in-thinking-blocks
const ClaudeSubmitReasoning = "Give a short explanation of this result and the evidence behind it."

// SubmitReasoning describes the reasoning parameter of the submit tool's
// schema that submitresult builds for Gemini, Chat Completions and Responses.
const SubmitReasoning = "Explain why you are confident this result is complete and accurate."
