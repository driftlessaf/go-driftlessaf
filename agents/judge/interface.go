/*
Copyright 2025 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package judge

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// JudgmentMode specifies the type of judgment to perform.
type JudgmentMode string

const (
	// GoldenMode evaluates a response against a reference answer.
	GoldenMode JudgmentMode = "golden"
	// BenchmarkMode compares two responses to determine which is better.
	BenchmarkMode JudgmentMode = "benchmark"
	// StandaloneMode evaluates a single response against a criterion without a reference.
	StandaloneMode JudgmentMode = "standalone"
)

// Request contains the context for judgment
type Request struct {
	// Mode specifies the judgment mode.
	Mode JudgmentMode `json:"mode"`

	// ReferenceAnswer is the golden answer to compare against.
	ReferenceAnswer string `json:"reference_answer,omitempty"`

	// ActualAnswer is the answer to evaluate.
	ActualAnswer string `json:"actual_answer"`

	// Criterion specifies the evaluation criterion.
	Criterion string `json:"criterion"`
}

// validate checks the mode-specific field requirements shared by all judge
// implementations.
func (r *Request) validate() error {
	switch r.Mode {
	case GoldenMode:
		if r.ReferenceAnswer == "" {
			return errors.New("reference_answer is required for golden mode")
		}
		if r.ActualAnswer == "" {
			return errors.New("actual_answer is required")
		}
		if r.Criterion == "" {
			return errors.New("criterion is required")
		}

	case BenchmarkMode:
		if r.ReferenceAnswer == "" {
			return errors.New("reference_answer (first candidate) is required for benchmark mode")
		}
		if r.ActualAnswer == "" {
			return errors.New("actual_answer (second candidate) is required for benchmark mode")
		}
		if r.Criterion == "" {
			return errors.New("criterion is required for benchmark mode")
		}

	case StandaloneMode:
		if r.ReferenceAnswer != "" {
			return errors.New("reference_answer must not be provided for standalone mode")
		}
		if r.ActualAnswer == "" {
			return errors.New("actual_answer is required for standalone mode")
		}
		if r.Criterion == "" {
			return errors.New("criterion is required for standalone mode")
		}

	default:
		return fmt.Errorf("unsupported mode: %q", r.Mode)
	}
	return nil
}

// Judgement contains the judgment result.
//
// Its submitresult and jsonschema tags define the OpenAI judge's submit tool:
// one parameter per field. Keep them in step with the responseSchema the
// Gemini judge sends.
type Judgement struct {
	_ struct{} `submitresult:"name=submit_result,flat"`

	// Mode is the judgment mode used. Available in agenttrace.Trace for mode-specific processing.
	Mode JudgmentMode `json:"mode" jsonschema:"required,description=The judgment mode: golden\\, benchmark\\, or standalone"`

	// Score is the primary judgment metric from 0.0 (awful) to 1.0 (ideal - matches golden answer).
	Score float64 `json:"score" jsonschema:"required,description=The evaluation score"`

	// Reasoning explains the judgment and score.
	Reasoning string `json:"reasoning" jsonschema:"required,description=Explanation of the score"`

	// Suggestions provides improvement recommendations. May be empty for perfect scores.
	Suggestions []string `json:"suggestions" jsonschema:"required,description=Improvement suggestions"`
}

// String returns a formatted representation of the judgment similar to trace output
func (j *Judgement) String() string {
	var sb strings.Builder

	// Header with score
	fmt.Fprintf(&sb, "Grade: %.2f", j.Score)

	// Add reasoning if present
	if j.Reasoning != "" {
		fmt.Fprintf(&sb, " - %s", j.Reasoning)
	}
	sb.WriteString("\n")

	// Add suggestions if present
	if len(j.Suggestions) > 0 {
		for _, suggestion := range j.Suggestions {
			fmt.Fprintf(&sb, "  Suggestion: %s\n", suggestion)
		}
	}

	return strings.TrimRight(sb.String(), "\n")
}

// Interface defines the contract for judge implementations
type Interface interface {
	// Judge evaluates an actual response against a golden answer using the provided rubric
	Judge(ctx context.Context, request *Request) (*Judgement, error)
}
