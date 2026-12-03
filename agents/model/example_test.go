/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package model_test

import (
	"fmt"

	"chainguard.dev/driftlessaf/agents/effort"
	"chainguard.dev/driftlessaf/agents/model"
)

func ExampleResolve() {
	info := model.Resolve("claude-fable-5")
	fmt.Println(info.Backend)
	fmt.Println(info.SamplingParams)
	fmt.Println(info.Efforts)

	info = model.Resolve("gemini-3-pro-preview")
	fmt.Println(info.Backend)
	fmt.Println(info.ThinkingControl)
	// Output:
	// claude
	// false
	// [low medium high xhigh max]
	// gemini
	// level
}

func ExampleInfo_SupportsEffort() {
	fmt.Println(model.Resolve("claude-opus-4-6").SupportsEffort(effort.XHigh))
	fmt.Println(model.Resolve("claude-fable-5").SupportsEffort(effort.XHigh))
	// Output:
	// false
	// true
}

func ExampleResolve_promptProfile() {
	fmt.Println(model.Resolve("claude-opus-5-5@default").PromptProfile)
	fmt.Println(model.Resolve("gemini-4-hydrogen").PromptProfile)
	fmt.Println(model.Resolve("claude-fable-5-1").PromptProfile == model.PromptProfileNone)
	// Output:
	// claude-5-5
	// gemini-4
	// true
}

func ExampleCanonicalID() {
	fmt.Println(model.CanonicalID("anthropic.claude-haiku-5-5"))
	fmt.Println(model.CanonicalID("claude-haiku-5-5@default"))
	// Output:
	// claude-haiku-5-5
	// claude-haiku-5-5
}

func ExampleResolve_automaticToolChoice() {
	fmt.Println(model.Resolve("claude-fable-5-1").AutomaticToolChoiceOnly)
	fmt.Println(model.Resolve("claude-sonnet-5").AutomaticToolChoiceOnly)
	// Output:
	// true
	// false
}
