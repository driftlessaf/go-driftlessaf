/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package judge

import (
	"context"
	"fmt"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/effort"
	"chainguard.dev/driftlessaf/agents/metaagent"
	"chainguard.dev/driftlessaf/agents/modelrouter"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
)

// submitToolName is the tool the OpenAI judge returns each judgement
// through. It must match the name in the submitresult tag on Judgement.
const submitToolName = "submit_result"

// openAIMaxTurns bounds the turns of one judgement. Three turns cover one text
// reply the executor redirects to the submit tool, one submission
// judgementValidator rejects, and the corrected submission. A judgement that
// needs more turns returns an error, which Retry retries.
const openAIMaxTurns = 3

// openAISystemInstructions appends to each mode's rubric that the judgement
// goes in the submit tool's arguments. The rubric alone asks for the JSON
// object as text.
var openAISystemInstructions = promptbuilder.MustNewPrompt("{{rubric}}\n\n" +
	"Return this JSON object as the arguments of one " + submitToolName + " tool call. Do not write it as text.")

// openAIAgent is the meta-agent that grades one judgment mode.
type openAIAgent = metaagent.Agent[*Request, *Judgement, toolcall.EmptyTools]

// openAI implements Interface over the OpenAI Chat Completions and Responses
// protocols, with one meta-agent per judgment mode.
type openAI struct {
	agents map[JudgmentMode]openAIAgent
}

// newRoutedOpenAI builds one metaagent.NewRouted agent per judgment mode, so
// the selected adapter runs once per mode. NewRouted checks the route's
// capabilities, including the tool calling and terminal submission the submit
// tool needs, before it invokes the adapter.
func newRoutedOpenAI(ctx context.Context, router *metaagent.Router, selection modelrouter.Selection, maxTokens int64, level effort.Level) (Interface, error) {
	agents := make(map[JudgmentMode]openAIAgent, len(modePrompts))
	for _, mp := range modePrompts {
		system, err := openAISystemInstructions.BindPrompt("rubric", mp.system)
		if err != nil {
			return nil, fmt.Errorf("composing %s system instructions: %w", mp.name, err)
		}
		agent, err := metaagent.NewRouted[*Request](ctx, router, selection, metaagent.Config[*Judgement, toolcall.EmptyTools]{
			SystemInstructions: system,
			UserPrompt:         mp.submitPrompt,
			Tools:              toolcall.NewEmptyToolsProvider[*Judgement](),
			MaxTurns:           openAIMaxTurns,
			MaxTokens:          maxTokens,
			Effort:             level,
			ResultValidators:   []callbacks.ResultValidator[*Judgement]{judgementValidator(mp.mode)},
			// The submitted reasoning quotes the answer under judgement, so the
			// tool-call log line names the tool without its arguments.
			WithholdToolArgs: true,
			// Judgement carries its own reasoning field.
			OmitSubmitReasoning: true,
		})
		if err != nil {
			return nil, fmt.Errorf("creating routed judge: %w", err)
		}
		agents[mp.mode] = agent
	}
	return &openAI{agents: agents}, nil
}

// judgementValidator holds each submitted judgement to the CheckMode and
// ValidScore rules for mode. The executor sends the findings for a judgement
// that breaks one back to the model, which can then submit a corrected
// judgement. Each finding's details are the rule's error text.
func judgementValidator(mode JudgmentMode) callbacks.ResultValidator[*Judgement] {
	return func(_ context.Context, judgement *Judgement, _ string) ([]callbacks.Finding, error) {
		if judgement == nil {
			return []callbacks.Finding{judgementFinding("judgement", "the submitted judgement is empty")}, nil
		}
		var findings []callbacks.Finding
		if err := checkMode(mode, judgement.Mode); err != nil {
			findings = append(findings, judgementFinding("mode", err.Error()))
		}
		if err := checkScore(mode, judgement.Score); err != nil {
			findings = append(findings, judgementFinding("score", err.Error()))
		}
		return findings, nil
	}
}

func judgementFinding(field, details string) callbacks.Finding {
	return callbacks.Finding{
		Kind:       callbacks.FindingKindReview,
		Identifier: field,
		Name:       field,
		Details:    details,
	}
}

// Judge implements Interface
func (o *openAI) Judge(ctx context.Context, request *Request) (*Judgement, error) {
	if err := request.validate(); err != nil {
		return nil, err
	}
	agent, ok := o.agents[request.Mode]
	if !ok {
		return nil, fmt.Errorf("unsupported mode: %q", request.Mode)
	}

	// Stamp the agent name so the executor-layer trace carries
	// gen_ai.agent.name=judge on its root invoke_agent span. See
	// agenttrace.WithDefaultAgentName.
	ctx = agenttrace.WithDefaultAgentName(ctx, "judge")

	return agent.Execute(ctx, request, toolcall.EmptyTools{})
}
