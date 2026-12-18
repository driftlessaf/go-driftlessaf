/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package evalcli holds the boilerplate every eval CLI shares: flag parsing,
// the signal-cancelled main wrapper, backend/runner selection, the per-case
// judge-scorer pattern, and result logging. A CLI supplies only the
// agent-specific parts — agent construction, the dataset, the task, and the
// scorers — and hands the rest to this package.
package evalcli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/chainguard-dev/clog"

	"chainguard.dev/driftlessaf/agents/effort"
	"chainguard.dev/driftlessaf/agents/evals"
	"chainguard.dev/driftlessaf/agents/evals/experiment"
	"chainguard.dev/driftlessaf/agents/evals/experiment/filesink"
	"chainguard.dev/driftlessaf/agents/evals/experiment/gate"
	"chainguard.dev/driftlessaf/agents/evals/experiment/refusal"
	"chainguard.dev/driftlessaf/agents/judge"
	"chainguard.dev/driftlessaf/agents/metaagent"
	"chainguard.dev/driftlessaf/agents/modelrouter"
)

// ShortCaseLimit is how many cases the --short smoke mode keeps.
const ShortCaseLimit = 3

// Flags are the shared flags every eval CLI exposes.
type Flags struct {
	// Backend is the eval sink (--backend, falling back to EVAL_BACKEND).
	Backend string
	// Short runs only the first ShortCaseLimit cases (--short).
	Short bool
	// Gate applies the threshold contract after the eval run and exits non-zero
	// when contracted scorer means are below their floors. It is populated by
	// MainWithGate; Main leaves it false.
	Gate bool
	// Thresholds is the path to the threshold contract YAML for --gate. It is
	// populated by MainWithGate; empty means Run will use GateContractYAML from
	// the environment/config.
	Thresholds string
	// Workdir is the path the CLI builds its scratch working directory at
	// (--workdir), so an operator can read back what the agent wrote from a
	// path they chose in advance. Empty means a throwaway directory the CLI
	// deletes when the run ends. Resolve it with [Flags.WorkRoot].
	//
	// Unlike Backend and Short, evalcli cannot apply this field for the CLI:
	// it does not own those directories, the CLIs that create them do. It is
	// populated only for a CLI that registered the flag with [WithWorkdir], so
	// a CLI that cannot honour it rejects the flag rather than ignoring it,
	// and [Main] fails a run that registered the flag but never resolved it.
	Workdir string
	// workdirConsumed records whether [Flags.WorkRoot] resolved Workdir, so
	// [Main] can tell an honoured --workdir from one the CLI registered and
	// then ignored. bindFlags installs it; a Flags built directly (a test
	// literal) leaves it nil and is not tracked.
	workdirConsumed *atomic.Bool
	// Corpus is the pre-generated eval corpus directory an operator names
	// (--corpus), for a CLI whose cases are generated rather than committed.
	// Empty means the CLI generates its own copy for the run.
	//
	// Like Workdir, evalcli cannot apply this field for the CLI: it does not
	// know how a CLI's corpus is built. It is populated only for a CLI that
	// registered the flag with [WithCorpus], so a CLI that generates nothing
	// rejects the flag rather than ignoring it.
	Corpus string
}

// throwawayWorkdirPattern names the scratch directory a run deletes on exit.
const throwawayWorkdirPattern = "eval-*"

// WorkRoot resolves the scratch working directory for one run and creates it.
//
// With --workdir set, the run writes to that path and leaves it behind. The
// directory must not already exist: a run never writes into a tree it did not
// create, and never destroys the previous run's output. Remove it between
// runs.  Otherwise, this resolves to a throwaway directory.
//
// The returned cleanup is always non-nil, so a caller can defer it without
// checking; it removes a throwaway directory but does nothing to one defined
// by --workdir.
func (f Flags) WorkRoot(ctx context.Context) (string, func(), error) {
	if f.workdirConsumed != nil {
		f.workdirConsumed.Store(true)
	}
	noop := func() {}
	if f.Workdir == "" {
		root, err := os.MkdirTemp("", throwawayWorkdirPattern)
		if err != nil {
			return "", noop, fmt.Errorf("create scratch workdir: %w", err)
		}
		return root, func() { _ = os.RemoveAll(root) }, nil
	}

	root, err := filepath.Abs(f.Workdir)
	if err != nil {
		return "", noop, fmt.Errorf("resolve --workdir %q: %w", f.Workdir, err)
	}
	if err := os.MkdirAll(filepath.Dir(root), 0o755); err != nil {
		return "", noop, fmt.Errorf("create parent of --workdir %q: %w", root, err)
	}
	// 0700 matches what os.MkdirTemp gives the throwaway path, so both kinds
	// of run keep the agent's output owner-only.
	//
	// os.Mkdir, not MkdirAll: it reports fs.ErrExist in a single syscall, so
	// the existence check IS the creation — there is no stat-then-create window
	// for a concurrent run to slip through, and no code path anywhere that
	// deletes a directory the operator supplied.
	if err := os.Mkdir(root, 0o700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return "", noop, fmt.Errorf("--workdir %q already exists; remove it (rm -rf %s) or name another path, because a run never writes into an existing directory", root, root)
		}
		return "", noop, fmt.Errorf("create --workdir %q: %w", root, err)
	}
	clog.InfoContextf(ctx, "workdir: %q (not cleaned up)", root)
	return root, noop, nil
}

// Option customises the flag set a CLI's [Main] exposes. Options exist for the
// flags evalcli cannot apply on a CLI's behalf, so that a CLI advertises such a
// flag only when it actually honours it — an unregistered flag is rejected by
// the flag package, which is a clearer answer to the operator than accepting
// the flag and doing nothing.
type Option func(*flagOpts)

// flagOpts is the resolved set of opt-in flags to register.
type flagOpts struct {
	gateFlags bool
	workdir   bool
	corpus    bool
}

// WithWorkdir registers --workdir and populates [Flags.Workdir]. Pass it only
// from a CLI that resolves that field through [Flags.WorkRoot]; a CLI that
// builds no scratch directory must not pass it.
func WithWorkdir() Option {
	return func(o *flagOpts) { o.workdir = true }
}

// WithCorpus registers --corpus and populates [Flags.Corpus]. Pass it only
// from a CLI that generates its eval cases and can replay a pre-generated
// copy instead; a CLI whose cases are committed must not pass it.
func WithCorpus() Option {
	return func(o *flagOpts) { o.corpus = true }
}

// withGateFlags registers --gate and --thresholds. It is unexported because
// [MainWithGate] is the entry point CLIs use to opt into gating.
func withGateFlags() Option {
	return func(o *flagOpts) { o.gateFlags = true }
}

// bindFlags registers the shared flags on fs, plus whichever opt-in flags opts
// enables, and returns a resolver that reads them back into a [Flags] once fs
// has been parsed. envBackend is the fallback for an unset --backend.
func bindFlags(fs *flag.FlagSet, opts ...Option) func(envBackend string) Flags {
	var o flagOpts
	for _, opt := range opts {
		opt(&o)
	}
	backend := fs.String("backend", "", "eval sink: file, or a backend the eval adds (overrides EVAL_BACKEND)")
	short := fs.Bool("short", false, "run only the first 3 cases (CI smoke mode)")
	var gateFlag *bool
	var thresholds *string
	if o.gateFlags {
		gateFlag = fs.Bool("gate", false, "gate the eval run against a threshold contract")
		thresholds = fs.String("thresholds", "", "threshold contract YAML path for --gate (empty uses EVAL_GATE_CONTRACT_YAML)")
	}
	var workdir *string
	var consumed *atomic.Bool
	if o.workdir {
		consumed = &atomic.Bool{}
		workdir = fs.String("workdir", "", "build the run's scratch working directory at this path and leave it behind; the path must not already exist (default: a throwaway directory, deleted when the run ends)")
	}
	var corpus *string
	if o.corpus {
		corpus = fs.String("corpus", "", "replay this pre-generated eval corpus directory instead of generating one for the run (default: generate the corpus on start)")
	}

	return func(envBackend string) Flags {
		f := Flags{Backend: cmp.Or(*backend, envBackend), Short: *short}
		if o.gateFlags {
			f.Gate, f.Thresholds = *gateFlag, *thresholds
		}
		if o.workdir {
			f.Workdir, f.workdirConsumed = *workdir, consumed
		}
		if o.corpus {
			f.Corpus = *corpus
		}
		return f
	}
}

// Main is the entire body of an eval CLI's main(): it parses the shared flags
// (falling back to envBackend when --backend is unset), installs a
// signal-cancelled context, runs fn, and fatals on error.
func Main(envBackend string, fn func(ctx context.Context, f Flags) error, opts ...Option) {
	mainWithOptions(envBackend, fn, opts...)
}

// MainWithGate is like Main, but also exposes --gate and --thresholds for CLIs
// that opt into post-run threshold gating.
func MainWithGate(envBackend string, fn func(ctx context.Context, f Flags) error, opts ...Option) {
	mainWithOptions(envBackend, fn, append([]Option{withGateFlags()}, opts...)...)
}

func mainWithOptions(envBackend string, fn func(ctx context.Context, f Flags) error, opts ...Option) {
	resolve := bindFlags(flag.CommandLine, opts...)
	flag.Parse()
	f := resolve(envBackend)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if err := fn(ctx, f); err != nil {
		clog.FatalContextf(ctx, "run: %v", err)
	}
	// Checked after fn's error, so a run that failed before reaching WorkRoot
	// reports its own failure rather than this one.
	if err := f.checkWorkdirUsed(); err != nil {
		clog.FatalContextf(ctx, "%v", err)
	}
}

// checkWorkdirUsed reports whether a registered --workdir went unresolved.
//
// The opt-in registration guards one direction: a CLI that never called
// [WithWorkdir] rejects the flag outright. This guards the other: a CLI that
// registered it and then never called [Flags.WorkRoot] would accept an
// operator's path and write somewhere else, which is the same lie the opt-in
// exists to prevent.
//
// It is a method rather than an inline condition in mainWithOptions so that it
// is reachable from a test. mainWithOptions parses flag.CommandLine and ends in
// clog.Fatal, so a condition living there cannot be exercised, and deleting it
// left every test passing.
//
// A Flags built directly rather than by bindFlags has no consumption tracking
// and is never reported: only a run that registered the flag can fail to honour
// it.
func (f Flags) checkWorkdirUsed() error {
	if f.Workdir == "" || f.workdirConsumed == nil || f.workdirConsumed.Load() {
		return nil
	}
	return fmt.Errorf("--workdir %q was set but this eval never resolved it through Flags.WorkRoot, so the run did not write there", f.Workdir)
}

// NewVertexJudge builds an LLM judge on Vertex AI in project, centralising
// the always-"global" region [judge.NewVertex] is called with.
func NewVertexJudge(ctx context.Context, project, model string) (judge.Interface, error) {
	return judge.NewVertex(ctx, project, "global", model)
}

// NewRoutedJudge constructs a judge from an explicit route selection using the
// startup-owned router. The router and selection are declared at application
// startup; this helper delegates to [judge.NewRouted] without duplicating
// protocol dispatch, executor setup, or route validation.
//
// The router must be non-nil and must contain a route for selection. Errors
// from route resolution and adapter binding are propagated as-is so callers
// can use [errors.Is] for routing errors such as [modelrouter.ErrRouteNotFound]
// and [metaagent.ErrInvalidRouter].
//
// Use [NewVertexJudge] for the legacy Vertex AI path. Use this function when
// the application owns explicit router construction and route selection.
func NewRoutedJudge(ctx context.Context, router *metaagent.Router, selection modelrouter.Selection) (judge.Interface, error) {
	return judge.NewRouted(ctx, router, selection)
}

// NewJudge constructs a judge from a startup-owned target. The caller selects
// the judge's provider, model, and region independently of the agent under test.
func NewJudge(ctx context.Context, target metaagent.Target) (judge.Interface, error) {
	return judge.NewWithTarget(ctx, target)
}

// BuildGoldenMap JSON-encodes each case's Expected value into a name->golden map
// for the per-case judge graders.
func BuildGoldenMap[I, O any](cases []experiment.Case[I, O]) (map[string]string, error) {
	m := make(map[string]string, len(cases))
	for _, c := range cases {
		b, err := json.Marshal(c.Expected)
		if err != nil {
			return nil, fmt.Errorf("marshal golden %q: %w", c.Name, err)
		}
		m[c.Name] = string(b)
	}
	return m, nil
}

// DefaultTestdataDir resolves a CLI's fixture directory relative to its own
// source file, joining segs onto the directory holding the file that calls this
// function. It uses [runtime.Caller], so it must be called directly from the
// CLI's main package; fallback is returned (a repo-relative path) when the
// caller frame is unavailable.
func DefaultTestdataDir(fallback string, segs ...string) string {
	_, thisFile, _, ok := runtime.Caller(1)
	if !ok {
		return fallback
	}
	return filepath.Join(append([]string{filepath.Dir(thisFile)}, segs...)...)
}

// BuildRunner returns the file sink for backend "file" or "", writing its
// summary to outputDir. Any other backend is an error: a backend that needs
// wiring is added to [RunConfig.Backends] and selected by [Run].
func BuildRunner[I, O any](backend, outputDir string) (experiment.Runner[I, O], error) {
	return buildRunner[I, O](context.Background(), backend, outputDir, nil, nil, nil, nil)
}

// RunInfo is the trace store and the run metadata that a runner records with
// an experiment's results.
type RunInfo[O any] struct {
	// Store is the trace store the Task wrote into via
	// [experiment.PrepareCaseContext]. Runners read each case's usage and
	// traces from it. May be nil.
	Store *experiment.TraceStore[O]
	// AgentName, Model, JudgeModel, Branch and CommitSHA identify the run, so
	// runs can be compared across code revisions and model bumps. Model is the
	// model of the agent under test, and JudgeModel the model backing the LLM
	// judge that graded the run.
	AgentName  string
	Model      string
	JudgeModel string
	Branch     string
	CommitSHA  string
	// Effort is the EVAL_EFFORT level the agent under test ran at. [Run]
	// refuses it unless [RunConfig.AppliesEffort] is set. Empty means the agent
	// kept its own effort.
	Effort effort.Level
}

// BackendConfig is what a [Backend] gets to build the runner for one
// experiment.
type BackendConfig[O any] struct {
	// OutputDir is [RunConfig.OutputDir], where a backend that also writes the
	// file summary writes it.
	OutputDir string
	// Info is [RunConfig.Info] with the effort [Run] records. Nil when the
	// RunConfig has none.
	Info *RunInfo[O]
	// Output is [RunConfig.Output].
	Output func(O) any
}

// Backend builds the runner for a backend that [RunConfig.Backends] adds,
// such as a sink that sends each score to a results store.
type Backend[I, O any] func(ctx context.Context, c BackendConfig[O]) (experiment.Runner[I, O], error)

// ModelValidator reports whether a model may be used, such as whether the
// program's model catalog declares it. A nil error admits the model.
type ModelValidator func(model string) error

// buildRunner is the single backend switch. The file sink is built in: it
// needs only outputDir, records usage and run metadata when info supplies
// them, records output per case when output is set, and records the route of
// the agent under test when resolve is set. Any other backend comes from
// backends.
func buildRunner[I, O any](ctx context.Context, backend, outputDir string, info *RunInfo[O], output func(O) any, resolve filesink.RouteResolver, backends map[string]Backend[I, O]) (experiment.Runner[I, O], error) {
	switch backend {
	case "file", "":
		cfg := filesink.Config[O]{OutputDir: outputDir, Output: output, ResolveRoute: resolve}
		if info != nil {
			cfg.Model = info.Model
			cfg.Store = info.Store
			cfg.AgentName = info.AgentName
			cfg.JudgeModel = info.JudgeModel
			cfg.Effort = info.Effort
			cfg.CommitSHA = info.CommitSHA
		}
		return filesink.New[I](cfg), nil
	}
	if b, ok := backends[backend]; ok {
		return b(ctx, BackendConfig[O]{OutputDir: outputDir, Info: info, Output: output})
	}
	return nil, fmt.Errorf("unknown backend %q (want %s)", backend, strings.Join(append([]string{"file"}, slices.Sorted(maps.Keys(backends))...), " or "))
}

// RunConfig is everything Run needs to execute one experiment. The CLI fills
// in the agent-specific Cases/Task/Scorers; Run owns the shared mechanics.
type RunConfig[I, O any] struct {
	ExperimentName string
	// Backend names the sink: "file" (or empty) for the built-in file sink,
	// or a key of Backends.
	Backend   string
	OutputDir string
	Short     bool
	Cases     []experiment.Case[I, O]
	Task      experiment.TaskFunc[I, O]
	Scorers   []experiment.Scorer[I, O]
	// Output, when set, records part of each case's task output in the file
	// sink's summary row (see [filesink.Config] Output), e.g. the files the
	// agent wrote.
	Output func(O) any
	// Concurrency is the maximum number of cases in flight at once
	// (experiment.Opts.Concurrency). Zero or one runs cases sequentially. CLIs
	// pass cfg.EvalConcurrency so the EVAL_CONCURRENCY env override wins.
	Concurrency int
	// Info is the trace store and run metadata the runner records. Nil
	// records none.
	Info *RunInfo[O]
	// Backends adds sinks beyond the built-in file sink, keyed by the
	// Backend name that selects them. A "file" key is never used.
	Backends map[string]Backend[I, O]
	// ResolveRoute, when set, gives the file sink the provider route of the
	// agent under test (see [filesink.Config] ResolveRoute).
	ResolveRoute filesink.RouteResolver
	// ModelValidator, when set, checks a non-empty Info.JudgeModel before any
	// case runs, so a run never grades with a model the program does not
	// allow.
	ModelValidator ModelValidator
	// AppliesEffort reports that the CLI passes [BaseEnvConfig.Effort] to the
	// agent under test. When EVAL_EFFORT is set and AppliesEffort is false,
	// Run fails before any case runs, so no row names an effort the agent did
	// not run at.
	AppliesEffort bool
	// AppliedEffort is the effort the CLI ran its agent at when a setting
	// other than EVAL_EFFORT chose it, such as a benchmark launcher's
	// per-role variable. Run records it on every result row, as it records
	// EVAL_EFFORT, but keeps the experiment name, which a launcher matches
	// against its plan. EVAL_EFFORT wins when both are set. Empty means the
	// agent kept its own effort.
	AppliedEffort effort.Level
	// AgentName is this eval's logical result agent_name. GateContractYAML uses
	// it with ExperimentName to resolve the matching threshold contract entry.
	AgentName string
	// Gate gates the run after all scores are computed.
	Gate bool
	// GateThresholdsPath is the path to the threshold contract YAML used when
	// Gate is true. Empty falls back to GateContractYAML.
	GateThresholdsPath string
	// GateContractYAML is the inline threshold contract YAML fallback used when
	// Gate is true and GateThresholdsPath is empty. It lets packaged eval
	// jobs gate without shipping a separate thresholds file.
	GateContractYAML string
}

// Run trims the dataset for --short, selects the runner, executes the
// experiment, and logs the permalink plus per-scorer means. It is the common
// tail of every eval CLI's run function.
//
// Run adds the [refusal.NoRefusal] scorer to every experiment, reading the
// trace store from c.Info, so each case reports whether a model safety
// classifier declined it. The scorer is not in any threshold contract, so it
// never gates.
func Run[I, O any](ctx context.Context, c RunConfig[I, O]) error {
	if err := checkEffort(c); err != nil {
		return err
	}
	if err := checkJudgeModel(c); err != nil {
		return err
	}
	// Sweep legs keep the CLI's experiment name and model, and existing
	// dashboards group by model, not effort. Give each level its own
	// experiment, as benchmark plans do, so no reader blends the levels.
	if c.Info != nil && c.Info.Effort != "" {
		c.ExperimentName += "-effort-" + string(c.Info.Effort)
	}
	if c.Info != nil && c.Info.Effort == "" && c.AppliedEffort != "" {
		info := *c.Info
		info.Effort = c.AppliedEffort
		c.Info = &info
	}
	if c.Short && len(c.Cases) > ShortCaseLimit {
		c.Cases = c.Cases[:ShortCaseLimit]
	}

	runner, err := buildRunner[I, O](ctx, c.Backend, c.OutputDir, c.Info, c.Output, c.ResolveRoute, c.Backends)
	if err != nil {
		return err
	}

	result, err := runner.RunExperiment(ctx, experiment.Opts[I, O]{
		ExperimentName: c.ExperimentName,
		Cases:          c.Cases,
		Task:           c.Task,
		Scorers:        withNoRefusal(c.Scorers, c.Info),
		Concurrency:    c.Concurrency,
	})
	if err != nil {
		return fmt.Errorf("RunExperiment: %w", err)
	}

	link, _ := result.Permalink()
	clog.InfoContextf(ctx, "backend=%s experiment=%q permalink=%s", c.Backend, c.ExperimentName, link)
	for name, st := range result.StatsByScorer() {
		clog.InfoContextf(ctx, "  mean %s = %s", name, st)
	}
	if err := gateResult(c, result); err != nil {
		return err
	}
	return nil
}

// withNoRefusal returns scorers with [refusal.NoRefusal] appended, unless a
// scorer of that name is already registered. It never modifies scorers.
func withNoRefusal[I, O any](scorers []experiment.Scorer[I, O], info *RunInfo[O]) []experiment.Scorer[I, O] {
	if slices.ContainsFunc(scorers, func(s experiment.Scorer[I, O]) bool { return s.Name() == refusal.NoRefusalName }) {
		return scorers
	}
	var store *experiment.TraceStore[O]
	if info != nil {
		store = info.Store
	}
	return append(slices.Clip(scorers), refusal.NoRefusal[I, O](store))
}

func gateResult[I, O any](c RunConfig[I, O], result experiment.Result) error {
	if !c.Gate {
		return nil
	}
	if c.AgentName == "" {
		return errors.New("--gate requires AgentName")
	}
	contractData := []byte(c.GateContractYAML)
	if c.GateThresholdsPath != "" {
		data, err := os.ReadFile(c.GateThresholdsPath)
		if err != nil {
			return fmt.Errorf("read threshold contract: %w", err)
		}
		contractData = data
	}
	if len(contractData) == 0 {
		return errors.New("--gate requires --thresholds or EVAL_GATE_CONTRACT_YAML")
	}
	contract, err := gate.ParseContract(contractData)
	if err != nil {
		return err
	}
	agent, th, err := resolveGateAgent(contract, c.ExperimentName, c.AgentName)
	if err != nil {
		return err
	}
	assessment := gate.Evaluate(agent, th, gate.Summary{
		Experiment: c.ExperimentName,
		Means:      result.SummaryByScorer(),
	})
	// The means are already logged above; BlockError carries the actionable
	// failure detail. The PR-comment markdown is rendered only by cmd/eval-gate,
	// which has a PR to post it to; on this in-process path it is just noise.
	return gate.BlockError(assessment)
}

// checkEffort rejects an EVAL_EFFORT that is not a valid level or that the
// CLI does not apply to its agent.
func checkEffort[I, O any](c RunConfig[I, O]) error {
	if c.Info == nil || c.Info.Effort == "" {
		return nil
	}
	if err := c.Info.Effort.Validate(); err != nil {
		return fmt.Errorf("EVAL_EFFORT: %w", err)
	}
	if !c.AppliesEffort {
		return fmt.Errorf("EVAL_EFFORT=%q is set, but this eval does not apply an effort to its agent", c.Info.Effort)
	}
	return nil
}

// checkJudgeModel runs c.ModelValidator on the judge model, so a run the
// program does not allow fails before any case calls a model. A run with no
// judge model has nothing to check.
func checkJudgeModel[I, O any](c RunConfig[I, O]) error {
	if c.ModelValidator == nil || c.Info == nil || c.Info.JudgeModel == "" {
		return nil
	}
	if err := c.ModelValidator(c.Info.JudgeModel); err != nil {
		return fmt.Errorf("judge model %q: %w", c.Info.JudgeModel, err)
	}
	return nil
}

func resolveGateAgent(contract *gate.Contract, experiment, agentName string) (string, gate.AgentThresholds, error) {
	var matches []string
	var matched gate.AgentThresholds
	for _, name := range contract.AgentNames() {
		th, _ := contract.Agent(name)
		if th.Experiment == experiment && th.AgentName == agentName {
			matches = append(matches, name)
			matched = th
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], matched, nil
	case 0:
		return "", gate.AgentThresholds{}, fmt.Errorf("no gate contract matches experiment=%q agent_name=%q", experiment, agentName)
	default:
		return "", gate.AgentThresholds{}, fmt.Errorf("multiple gate contracts match experiment=%q agent_name=%q: %v", experiment, agentName, matches)
	}
}

// PerCaseJudgeScorers builds one logical [experiment.Scorer] per metric name for
// agents whose judge graders are per-case (the golden answer differs case to
// case). Each scorer resolves the
// right per-case callback at Score-time via evalsFor, memoised by
// (input, metric), and bridges it through [experiment.FromCallback].
//
// I is the case's input type (comparable so it can key the memo map — a case
// pointer or, as with the golden-only-dataset agents, the *string case name
// itself). evalsFor returns the metric->callback map for a single case input —
// typically a one-line wrapper over the agent's GoldenEvals(judge, golden)
// function. A metric absent from that map scores 0 with a "no per-case
// scorer" comment.
// Metrics with the conventional "judge-" prefix require an explicit grade
// or failure: a judge outage must not become a structural pass. Other
// metrics retain FromCallback's silence-means-pass structural semantics.
func PerCaseJudgeScorers[I comparable, O any](
	metricNames []string,
	store *experiment.TraceStore[O],
	evalsFor func(input I) map[string]evals.ObservableTraceCallback[O],
) []experiment.Scorer[I, O] {
	r := &perCaseResolver[I, O]{
		store:    store,
		evalsFor: evalsFor,
		memo:     map[I]map[string]experiment.Scorer[I, O]{},
	}
	scorers := make([]experiment.Scorer[I, O], 0, len(metricNames))
	for _, metric := range metricNames {
		scorers = append(scorers, &perCaseScorer[I, O]{name: metric, resolve: r.resolve})
	}
	return scorers
}

// perCaseResolver memoises the per-(input, metric) scorer so the runner's
// repeated Score calls don't rebuild the agent's GoldenEvals map every time.
type perCaseResolver[I comparable, O any] struct {
	store    *experiment.TraceStore[O]
	evalsFor func(input I) map[string]evals.ObservableTraceCallback[O]

	mu   sync.Mutex
	memo map[I]map[string]experiment.Scorer[I, O]
}

func (r *perCaseResolver[I, O]) resolve(input I, metric string) experiment.Scorer[I, O] {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m, ok := r.memo[input]; ok {
		if s, ok := m[metric]; ok {
			return s
		}
	}
	cb, ok := r.evalsFor(input)[metric]
	if !ok {
		return nil
	}
	s := experiment.FromCallback[I, O](metric, cb, r.store)
	if strings.HasPrefix(metric, "judge-") {
		s = experiment.FromGradedCallback[I, O](metric, cb, r.store)
	}
	if r.memo[input] == nil {
		r.memo[input] = map[string]experiment.Scorer[I, O]{}
	}
	r.memo[input][metric] = s
	return s
}

// perCaseScorer defers to a per-case callback resolved at Score-time, keeping
// per-case judge graders working through the single-scorer-per-experiment
// runner surface.
type perCaseScorer[I comparable, O any] struct {
	name    string
	resolve func(input I, metric string) experiment.Scorer[I, O]
}

func (s *perCaseScorer[I, O]) Name() string { return s.name }

func (s *perCaseScorer[I, O]) Score(ctx context.Context, r experiment.TaskResult[I, O]) (experiment.Score, error) {
	inner := s.resolve(r.Input, s.name)
	if inner == nil {
		return experiment.Score{Name: s.name, Value: 0, Comment: "no per-case scorer"}, nil
	}
	return inner.Score(ctx, r)
}

// Sandboxed filesystem access for eval tool-call mocks.
//
// The per-agent CLIs back the agent's ReadFile/ListDirectory/SearchCodebase
// tools with the case's testdata directory. The path comes from the model's
// tool call, so a fixture that prompt-injects the agent into reading
// "../../../etc/passwd" would otherwise escape the testdata sandbox and leak
// host files (and, on CI runners, anything that filesystem carries) into the
// agent context and the eval result. These helpers confine reads to a root via
// [os.OpenRoot], which rejects any name that escapes the root through ".." or a
// symlink. Mocks must route every model-supplied path through them.

// ReadFileUnder reads name from within root, rejecting any path that escapes
// root via ".." or a symlink.
func ReadFileUnder(root, name string) ([]byte, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return r.ReadFile(name)
}

// ReadDirUnder lists the directory name within root, with the same escape
// protection as [ReadFileUnder]. An empty name lists root itself.
func ReadDirUnder(root, name string) ([]fs.DirEntry, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	if name == "" {
		name = "."
	}
	return fs.ReadDir(r.FS(), name)
}

// RootFS returns an [fs.FS] confined to dir (via [os.OpenRoot]) plus a closer to
// release it when done. Paths that escape dir are rejected by the FS. Use it to
// walk a model-supplied subtree (e.g. a search tool) without escaping the
// sandbox; combine with [io/fs.WalkDir] and [io/fs.ReadFile].
func RootFS(dir string) (fsys fs.FS, closeFn func() error, err error) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, err
	}
	return r.FS(), r.Close, nil
}

// ReadFileUnderBase reads name from within dir, rooting [os.OpenRoot] at the
// wider base directory so that symlinks inside dir whose targets resolve within
// base (but outside dir) are followed. Model-supplied paths are still confined
// to base — ".." escapes and symlinks leaving base are rejected.
//
// Use this instead of [ReadFileUnder] when the testdata dir contains symlinks
// into a sibling directory that shares a common ancestor (base).
func ReadFileUnderBase(base, dir, name string) ([]byte, error) {
	r, err := os.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	rel, err := filepath.Rel(base, filepath.Join(dir, name))
	if err != nil {
		return nil, err
	}
	return r.ReadFile(rel)
}

// ReadDirUnderBase lists the directory name within dir, rooting [os.OpenRoot]
// at the wider base directory so that symlinks inside dir whose targets resolve
// within base are followed. An empty name lists dir itself. Model-supplied
// paths are still confined to base.
func ReadDirUnderBase(base, dir, name string) ([]fs.DirEntry, error) {
	r, err := os.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	target := dir
	if name != "" {
		target = filepath.Join(dir, name)
	}
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return nil, err
	}
	return fs.ReadDir(r.FS(), rel)
}

// RootFSBase returns an [fs.FS] rooted at base (via [os.OpenRoot]) plus a
// closer to release it when done. It is the [RootFS] analogue for cases where
// the walk must follow symlinks that resolve within base but outside dir. The
// returned dirRel is dir expressed relative to base; use it as the walk root
// when calling [io/fs.WalkDir] on the returned FS.
func RootFSBase(base, dir string) (fsys fs.FS, dirRel string, closeFn func() error, err error) {
	r, err := os.OpenRoot(base)
	if err != nil {
		return nil, "", nil, err
	}
	rel, err := filepath.Rel(base, dir)
	if err != nil {
		r.Close() //nolint:errcheck
		return nil, "", nil, err
	}
	return r.FS(), rel, r.Close, nil
}

// RepositoryRoot walks up from dir to the first ancestor containing a .github
// directory — the repository root in local checkouts, git worktrees, and CI,
// without shelling out to git. Fixtures that symlink elsewhere in the
// checkout use it as the [RootFSBase] base that follows them. It is derived from dir rather than the working directory so a
// TESTDATA_DIR override still resolves against the checkout the fixtures
// actually live in. Benchmark snapshots write the same marker at their root.
func RepositoryRoot(dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for {
		if info, err := os.Stat(filepath.Join(dir, ".github")); err == nil && info.IsDir() {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no directory containing .github found above %q", dir)
		}
		dir = parent
	}
}
