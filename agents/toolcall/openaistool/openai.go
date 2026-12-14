/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package openaistool

import (
	"context"
	"encoding/json"
	"errors"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/internal/frameworktext"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/params"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/shared"
)

// Metadata describes a tool available to the OpenAI agent.
type Metadata[Response any] struct {
	// Definition is the tool definition for OpenAI.
	Definition openai.ChatCompletionFunctionToolParam

	// Handler processes the tool call.
	// If the handler sets *result to a non-zero value, the executor will immediately exit with that response.
	Handler func(
		ctx context.Context,
		toolCall openai.ChatCompletionMessageToolCallUnion,
		trace *agenttrace.Trace[Response],
		result *Response,
	) map[string]any

	// LogPolicy is copied from toolcall.Definition by FromTool. A caller
	// assembling Metadata by hand must copy it too, or arguments are logged.
	LogPolicy *toolcall.ArgLogPolicy

	// AfterSiblings is copied from toolcall.Definition by FromTool: the
	// executor runs the tool's calls after the turn's other calls, before
	// its submit.
	AfterSiblings bool
}

// SubmitMetadata describes the terminal submit tool for the OpenAI executor.
// It is registered via the executor's WithSubmitResultProvider option rather
// than the regular tool map because the submit tool is special: its accepted
// outcome — once the executor's result validators pass — becomes the run's
// final result and ends the agent loop.
type SubmitMetadata[Response any] struct {
	// Definition is the tool definition for OpenAI.
	Definition openai.ChatCompletionFunctionToolParam

	// Handler parses a submit tool call into a SubmitOutcome. It performs no
	// side effects on the run: committing the response is the executor's
	// decision. The handler records the trace tool call for parameter and
	// parse failures (Accepted=false); the executor records accepted calls so
	// their completion reflects the validation verdict.
	Handler func(
		ctx context.Context,
		toolCall openai.ChatCompletionMessageToolCallUnion,
		trace *agenttrace.Trace[Response],
	) toolcall.SubmitOutcome[Response]
}

// Error creates an error response map for OpenAI tool calls.
func Error(format string, args ...any) map[string]any {
	return params.Error(format, args...)
}

// FromTool converts a unified tool to OpenAI-specific metadata.
func FromTool[Resp any](t toolcall.Tool[Resp]) Metadata[Resp] {
	return Metadata[Resp]{
		Definition:    toolParam(t.Def),
		Handler:       handler(t),
		LogPolicy:     t.Def.LogPolicy,
		AfterSiblings: t.Def.AfterSiblings,
	}
}

// Map converts a unified tool map to OpenAI-specific metadata.
func Map[Resp any](tools map[string]toolcall.Tool[Resp]) map[string]Metadata[Resp] {
	m := make(map[string]Metadata[Resp], len(tools))
	for name, t := range tools {
		m[name] = FromTool(t)
	}
	return m
}

func toolParam(def toolcall.Definition) openai.ChatCompletionFunctionToolParam {
	props := make(map[string]any, len(def.Parameters)+1)
	required := []string{"reasoning"}

	// Auto-inject reasoning as the first parameter.
	props["reasoning"] = map[string]any{
		"type":        "string",
		"description": frameworktext.ToolReasoning,
	}

	for _, p := range def.Parameters {
		props[p.Name] = toolcall.ParameterToMap(p)
		if p.Required {
			required = append(required, p.Name)
		}
	}

	return openai.ChatCompletionFunctionToolParam{
		Function: shared.FunctionDefinitionParam{
			Name:        def.Name,
			Description: param.NewOpt(def.Description),
			Parameters: shared.FunctionParameters{
				"type":       "object",
				"properties": props,
				"required":   required,
			},
		},
	}
}

func handler[Resp any](t toolcall.Tool[Resp]) func(context.Context, openai.ChatCompletionMessageToolCallUnion, *agenttrace.Trace[Resp], *Resp) map[string]any {
	return func(ctx context.Context, tc openai.ChatCompletionMessageToolCallUnion, trace *agenttrace.Trace[Resp], result *Resp) map[string]any {
		var args map[string]any
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
			trace.BadToolCall(tc.ID, tc.Function.Name, map[string]any{"arguments": tc.Function.Arguments}, errors.New("failed to parse params"))
			return params.Error("Failed to parse tool arguments: %v", err)
		}
		return t.Handler(ctx, toolcall.ToolCall{
			ID:   tc.ID,
			Name: tc.Function.Name,
			Args: args,
		}, trace, result)
	}
}
