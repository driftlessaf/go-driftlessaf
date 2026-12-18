/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package quality

import (
	"context"
	"slices"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/evals"
	"chainguard.dev/driftlessaf/agents/evals/evalcli"
	"chainguard.dev/driftlessaf/agents/evals/experiment"
	"chainguard.dev/driftlessaf/agents/judge"
)

// Config configures [New].
type Config struct {
	// ExperimentName labels each case's trace. It is the experiment name the
	// run passes to [evalcli.Run].
	ExperimentName string
	// Judge is the judge under test. Required.
	Judge judge.Interface
	// MetaJudge, when set, grades each Judgement's reasoning and
	// suggestions against the case's golden Judgement, as the
	// judge-reasoning and judge-suggestions scorers. Nil leaves them out,
	// which saves two of the three model calls a case makes.
	MetaJudge judge.Interface
}

// Suite is the judge quality experiment: the parts of an
// [evalcli.RunConfig] that the suite supplies, and the trace store its
// scorers read. Task is safe for concurrent use when the judges are, so a
// run may set [evalcli.RunConfig.Concurrency] above 1.
type Suite struct {
	Cases   []experiment.Case[*string, *judge.Judgement]
	Task    experiment.TaskFunc[*string, *judge.Judgement]
	Scorers []experiment.Scorer[*string, *judge.Judgement]
	// Store holds each case's trace. Pass it to the run's
	// [evalcli.RunInfo], so the sink records each case's usage.
	Store *experiment.TraceStore[*judge.Judgement]
}

// New returns the judge quality suite for cfg.Judge. Each case sends one
// [judge.Request] and scores the Judgement structurally (no-errors,
// valid-score, check-mode, has-reasoning, no-tool-calls) and against the
// case's expected score band (score-range). With a MetaJudge it also grades
// the reasoning and suggestions (judge-reasoning, judge-suggestions).
//
// The first [evalcli.ShortCaseLimit] cases cover one judgment mode each, so
// a --short run still covers every mode.
func New(cfg Config) Suite {
	jcases := judgeCases()
	byName := make(map[string]judgeCase, len(jcases))
	cases := make([]experiment.Case[*string, *judge.Judgement], 0, len(jcases))
	for _, jc := range jcases {
		byName[jc.name] = jc
		name := jc.name
		cases = append(cases, experiment.Case[*string, *judge.Judgement]{
			Name:  jc.name,
			Input: &name,
			Metadata: map[string]any{
				"name": jc.name,
				"mode": string(jc.req.Mode),
			},
		})
	}

	store := &experiment.TraceStore[*judge.Judgement]{}
	task := func(ctx context.Context, input *string) (*judge.Judgement, error) {
		jc := byName[*input]
		ctx = experiment.PrepareCaseContext(ctx, cfg.ExperimentName, jc.name, store, input)
		ctx = agenttrace.WithDefaultAgentName(ctx, "judge")
		// jc is a per-call copy from the map lookup, so its req is private
		// to this case run. judge.Retry absorbs transient transport and
		// quota errors, which a bare Judge call never retries: with
		// no-errors gated at 1.0, one dropped connection would otherwise
		// zero its case on load noise rather than a model-quality signal.
		return judge.Retry(ctx, cfg.Judge, &jc.req)
	}

	names := metricNames
	if cfg.MetaJudge != nil {
		names = slices.Concat(metricNames, metaMetricNames)
	}
	// The score band and the golden Judgement differ case to case, so the
	// suite registers one logical scorer per metric and resolves the case's
	// callback when it scores.
	scorers := evalcli.PerCaseJudgeScorers(names, store,
		func(input *string) map[string]evals.ObservableTraceCallback[*judge.Judgement] {
			return byName[*input].evalMap(cfg.MetaJudge)
		})

	return Suite{Cases: cases, Task: task, Scorers: scorers, Store: store}
}
