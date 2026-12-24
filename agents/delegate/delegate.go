/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package delegate

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/executor"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"chainguard.dev/driftlessaf/agents/toolcall/params"
	"github.com/chainguard-dev/clog"
)

// State is a delegate's state.
type State string

// A delegate's states. Every state but Running is final.
const (
	Running   State = "running"
	Done      State = "done"
	Failed    State = "failed"
	TimedOut  State = "timed_out"
	Cancelled State = "cancelled"
)

var (
	errTimedOut  = errors.New("the delegate's time box ran out")
	errCancelled = errors.New("the delegate was cancelled")
)

// Report is a delegate's terminal submission: the report tool.
type Report struct {
	_ struct{} `submitresult:"name=report,description=Return your answer to the agent that started you. It reads only this text.,success=Reported."`

	Text string `json:"text" jsonschema:"description=Your answer in about 1-2k tokens: a headline\\, then the findings with their evidence\\, then next steps ranked. Name where any longer detail is kept.,required"`
}

// Result is a stopped delegate, as [Options.OnStop] receives it.
type Result struct {
	ID    string
	Title string
	State State
	// Report is the delegate's report cut to Options.ReportLimit. A delegate
	// that stopped without reporting leaves why it stopped and the reasons
	// it gave for its tool calls.
	Report string
	// Transcript is its prompt, every step in full and its whole report, as
	// Markdown.
	Transcript string
}

// Options configure a [Pool]. Tools, Execute and OnStop are required.
type Options struct {
	// Tools returns the tools of the delegate with id. The Pool records
	// each call for delegate_peek and the transcript. ctx ends with the
	// time box, even where Grace lets the conversation run on, or when the
	// delegate stops, if that is sooner. No tool call outlasts it. A caller
	// whose tools leave work running after they return can end that work on
	// ctx rather than in OnStop, which waits for the report.
	Tools func(ctx context.Context, id string) (map[string]toolcall.Tool[*Report], error)

	// Execute runs one delegate's conversation on prompt to its report,
	// with tools as its tool provider. prompt is the brief followed by a
	// line stating its time box. ctx carries the delegate's time box,
	// a tracer the Pool reads the delegate's turns from, and the default
	// agent name; Execute must start its trace from it, as metaagent does.
	Execute func(ctx context.Context, prompt string, tools toolcall.ToolProvider[*Report, toolcall.EmptyTools]) (*Report, error)

	// OnStop is called once per delegate when it stops, before
	// [Pool.Running] stops counting it. Its context outlives the delegate's.
	OnStop func(ctx context.Context, r Result)

	// OnTrace, when set, is told of each of a delegate's traces once it is
	// recorded, for usage accounting. The executor records a trace on every
	// exit, so a delegate that times out or is cancelled still counts.
	OnTrace func(t *agenttrace.Trace[*Report])

	// Price, when set, prices turns in USD for the delegates listing and
	// the transcript.
	Price func(turns []agenttrace.RecordedTurn) float64

	// AgentName, when set, is the default agent name of the delegates'
	// traces.
	AgentName string

	// MaxRunning bounds the delegates running at once (default 8).
	MaxRunning int
	// DefaultMinutes and MaxMinutes bound a delegate's time box (defaults
	// 15 and 30).
	DefaultMinutes int
	MaxMinutes     int
	// Minute is the unit of the time box (default time.Minute).
	Minute time.Duration
	// Grace, when positive, turns the last 15% of a delegate's time box
	// into a report-only window: every tool but report is refused, a tool
	// call still running when the box ends is cancelled, and the
	// conversation's context ends Grace after the box rather than at it, so
	// a report turn that starts near the limit can finish.
	Grace time.Duration
	// SubmitLimit bounds the report in bytes when the delegate submits it
	// (default 8 KiB). [Pool.ValidateReport] refuses a longer report and
	// asks for a shorter one, except when the turn that wrote it began at
	// or after 85% of the time box, or when another turn as long as that one
	// plus a Minute would not fit before the context ends; then it accepts
	// the report and ReportLimit cuts it.
	SubmitLimit int
	// SubmitLimitHint, when set, ends that refusal: where the delegate can
	// keep the detail it leaves out, such as a note tool.
	SubmitLimitHint string
	// ReportLimit bounds the report the caller receives in bytes (default
	// 16 KiB). A longer one keeps its head and its tail, where the next
	// steps sit, and loses its middle.
	ReportLimit int
	// StepResultLimit bounds each tool result delegate_peek shows in bytes
	// (default 2 KiB).
	StepResultLimit int
}

// Pool runs the delegates of one conversation. It is safe for concurrent
// use: an executor runs a turn's tool calls at the same time.
type Pool struct {
	ctx  context.Context
	opts Options

	// mu guards all and every delegate's fields below its done channel.
	mu  sync.Mutex
	all []*delegate
	wg  sync.WaitGroup

	// timeBox bounds a delegate's context to d, ending it with
	// errTimedOut. Tests replace it to end the time box on cue.
	timeBox func(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc)
	// since is how long ago a delegate started, as its tool results report
	// it. Tests replace it to move a delegate through its time box.
	since func(start time.Time) time.Duration
}

func timeBox(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeoutCause(ctx, d, errTimedOut)
}

// New returns a Pool whose delegates run under ctx: cancelling it stops them.
func New(ctx context.Context, opts Options) (*Pool, error) {
	if opts.Tools == nil || opts.Execute == nil || opts.OnStop == nil {
		return nil, errors.New("delegate: Tools, Execute and OnStop are required")
	}
	opts.MaxRunning = cmp.Or(opts.MaxRunning, 8)
	opts.DefaultMinutes = cmp.Or(opts.DefaultMinutes, 15)
	opts.MaxMinutes = cmp.Or(opts.MaxMinutes, 30)
	opts.Minute = cmp.Or(opts.Minute, time.Minute)
	opts.SubmitLimit = cmp.Or(opts.SubmitLimit, 8<<10)
	opts.ReportLimit = cmp.Or(opts.ReportLimit, 16<<10)
	opts.StepResultLimit = cmp.Or(opts.StepResultLimit, 2<<10)
	if opts.Grace < 0 {
		return nil, fmt.Errorf("delegate: Grace %s is negative", opts.Grace)
	}
	if opts.DefaultMinutes > opts.MaxMinutes {
		return nil, fmt.Errorf("delegate: DefaultMinutes %d exceeds MaxMinutes %d", opts.DefaultMinutes, opts.MaxMinutes)
	}
	return &Pool{ctx: ctx, opts: opts, timeBox: timeBox, since: time.Since}, nil
}

// The shares of a delegate's time box after which its tool results tell it
// to report, and after which, with [Options.Grace], its tools are refused.
const (
	reportNowPercent  = 70
	reportOnlyPercent = 85
)

type delegate struct {
	id, title, prompt string
	start             time.Time
	box               time.Duration
	cancel            context.CancelCauseFunc
	// done is closed once the delegate has its final state.
	done chan struct{}

	// asked is how far into its box the delegate was when it was last
	// handed a tool result or a refused report: when the turn that answers
	// it began.
	asked time.Duration

	state   State
	end     time.Time
	traceID string
	turns   []agenttrace.RecordedTurn
	// live is the turns of its trace in flight as of its latest tool call,
	// which LiveTurns reports until the trace is recorded into turns.
	live   []agenttrace.RecordedTurn
	steps  []step
	result string
}

// step is one of a delegate's tool calls: the reason the model gave for it,
// the call and its result.
type step struct {
	reason, tool, args, result string
}

// Running counts the delegates still running.
func (p *Pool) Running() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.running()
}

// running counts the delegates still running; p.mu must be held.
func (p *Pool) running() int {
	n := 0
	for _, d := range p.all {
		if d.state == Running {
			n++
		}
	}
	return n
}

// LiveTurns is the turns of every running delegate's trace in flight, which
// OnTrace has not been told of yet.
func (p *Pool) LiveTurns() []agenttrace.RecordedTurn {
	p.mu.Lock()
	defer p.mu.Unlock()
	var turns []agenttrace.RecordedTurn
	for _, d := range p.all {
		turns = append(turns, d.live...)
	}
	return turns
}

// Wait waits for every delegate to stop and its OnStop to return.
func (p *Pool) Wait() {
	p.wg.Wait()
}

func (p *Pool) start(call toolcall.ToolCall) map[string]any {
	minutes, bad := toolcall.OptionalParam(call, "minutes", p.opts.DefaultMinutes)
	if bad != nil {
		return bad
	}
	if minutes < 1 || minutes > p.opts.MaxMinutes {
		return params.Error("minutes must be 1 to %d, got %d", p.opts.MaxMinutes, minutes)
	}
	d := &delegate{id: newID(), title: arg(call, "title"), prompt: arg(call, "prompt"), start: time.Now(),
		box: time.Duration(minutes) * p.opts.Minute, state: Running, done: make(chan struct{})}
	ctx := p.ctx
	if p.opts.AgentName != "" {
		ctx = agenttrace.WithDefaultAgentName(ctx, p.opts.AgentName)
	}
	ctx = clog.WithValues(ctx, "delegate", d.id)
	ctx = context.WithValue(ctx, delegateKey{}, d)
	ctx = agenttrace.WithTracer[*Report](ctx, &tracer{inner: agenttrace.TracerFromContext[*Report](ctx), p: p, d: d})
	ctx, cancel := context.WithCancelCause(ctx)
	ctx, stopTimer := p.timeBox(ctx, d.box+p.opts.Grace)
	d.cancel = cancel

	p.mu.Lock()
	defer p.mu.Unlock()
	if n := p.running(); n >= p.opts.MaxRunning {
		stopTimer()
		cancel(nil)
		return params.Error("%d delegates are running, the most allowed: wait for a report or cancel one", n)
	}
	p.all = append(p.all, d)
	p.wg.Go(func() {
		defer cancel(nil)
		defer stopTimer()
		p.run(ctx, d)
	})
	return map[string]any{"id": d.id, "note": "Running. Its report reaches you with a later tool result; carry on meanwhile."}
}

// run runs d's conversation to its end and hands the outcome to OnStop.
func (p *Pool) run(ctx context.Context, d *delegate) {
	defer close(d.done)
	brief := fmt.Sprintf("%s\n\nYour time box is %d minutes. Every tool result carries time_left; call report before it runs out.",
		d.prompt, d.box/p.opts.Minute)
	resp, err := p.opts.Execute(ctx, brief, provider{p: p, d: d})
	if err == nil && resp == nil {
		err = errors.New("the conversation ended with no report")
	}
	state, text := Done, ""
	switch cause := context.Cause(ctx); {
	case err == nil:
		text = resp.Text
	case errors.Is(cause, errTimedOut):
		state, text = TimedOut, p.partial(d, cause)
	case errors.Is(err, executor.ErrDeadlineBudget):
		// The executor declined a turn the time box could not fit.
		state, text = TimedOut, p.partial(d, errTimedOut)
	case cause != nil:
		// Cancelled by delegate_cancel, or stopped with the Pool's context.
		state, text = Cancelled, p.partial(d, cause)
	default:
		state, text = Failed, p.partial(d, err)
	}
	end := time.Now()
	p.mu.Lock()
	transcript := p.transcript(d, state, end, text)
	p.mu.Unlock()
	// OnStop runs before the state changes, so a caller that finds no
	// delegate running has already received every report.
	p.opts.OnStop(context.WithoutCancel(ctx), Result{ID: d.id, Title: d.title, State: state, Report: p.cut(text), Transcript: transcript})
	p.mu.Lock()
	defer p.mu.Unlock()
	d.state, d.end, d.result = state, end, text
	// Execute may stop without recording its trace, which is what clears
	// live otherwise.
	d.live = nil
}

// partial is what a delegate that stopped without reporting leaves: why it
// stopped and the reasons it gave for its tool calls.
func (p *Pool) partial(d *delegate, why error) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "It stopped without a report: %v.", why)
	if len(d.steps) > 0 {
		b.WriteString(" The reasons it gave for its tool calls, oldest first:\n")
		for _, s := range d.steps {
			if s.reason != "" {
				fmt.Fprintf(&b, "- %s\n", s.reason)
			}
		}
	}
	return b.String()
}

// cut cuts text to ReportLimit, keeping its first 60% and its last 40%:
// a report ends with its next steps.
func (p *Pool) cut(text string) string {
	limit := p.opts.ReportLimit
	if len(text) <= limit {
		return text
	}
	head := limit * 60 / 100
	return fmt.Sprintf("%s\n\n[%d of %d bytes cut from the middle; the delegate's transcript has all of it]\n\n%s",
		strings.ToValidUTF8(text[:head], ""), len(text)-limit, len(text),
		strings.ToValidUTF8(text[len(text)-(limit-head):], ""))
}

// delegateKey is the context key of the delegate a conversation runs.
type delegateKey struct{}

// ValidateReport refuses a report longer than SubmitLimit, asking for a
// shorter one. Register it with the executor Execute builds (metaagent's
// Config.ResultValidators): the report tool is the executor's, so only its
// result validators can send the delegate back to shorten it. A report
// from outside a delegate's conversation is accepted.
func (p *Pool) ValidateReport(ctx context.Context, r *Report, _ string) ([]callbacks.Finding, error) {
	d, _ := ctx.Value(delegateKey{}).(*delegate)
	if d == nil || r == nil || len(r.Text) <= p.opts.SubmitLimit {
		return nil, nil
	}
	// The waiver goes by when the report's turn began, not when it landed: a
	// long report written from the report_now warning on lands past 85% and
	// would always be waived. A refused report costs another turn, assumed
	// as long as this one, which must fit before the context ends. A turn
	// begun in the report-only window gets no refusal, so a report refused
	// after 85% of the box is taken on its next try.
	elapsed := p.since(d.start)
	p.mu.Lock()
	asked := min(d.asked, elapsed)
	p.mu.Unlock()
	if asked >= d.box*reportOnlyPercent/100 || d.box+p.opts.Grace-elapsed < elapsed-asked+p.opts.Minute {
		return nil, nil
	}
	msg := fmt.Sprintf("Your report is %d bytes, over the limit of %d. Call report again with a shorter one that keeps "+
		"the headline, the confirmed leads with file:line and the next steps ranked.", len(r.Text), p.opts.SubmitLimit)
	if p.opts.SubmitLimitHint != "" {
		msg += " " + p.opts.SubmitLimitHint
	}
	msg += fmt.Sprintf(" time_left: %s of %s.", max(d.box-elapsed, 0).Round(time.Second), d.box.Round(time.Second))
	p.mu.Lock()
	d.steps = append(d.steps, step{tool: "report", args: fmt.Sprintf(`{"bytes":%d}`, len(r.Text)), result: msg})
	d.asked = max(d.asked, elapsed)
	p.mu.Unlock()
	return []callbacks.Finding{{Kind: callbacks.FindingKindReview, Identifier: "report-too-long", Name: "report length", Details: msg}}, nil
}

// transcript is d's brief, every step in full, and its report; p.mu must
// be held.
func (p *Pool) transcript(d *delegate, state State, end time.Time, text string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# delegate %s: %s\n\n%s after %s, %d turns", d.id, d.title, state, end.Sub(d.start).Round(time.Second), len(d.turns))
	if p.opts.Price != nil {
		fmt.Fprintf(&b, ", $%.2f", p.opts.Price(d.turns))
	}
	fmt.Fprintf(&b, ", trace %s\n\n## Prompt\n\n%s\n\n## Steps\n", d.traceID, d.prompt)
	for i, s := range d.steps {
		fmt.Fprintf(&b, "\n### %d. %s %s\n\n%s\n\n%s\n", i+1, s.tool, s.args, s.reason, s.result)
	}
	fmt.Fprintf(&b, "\n## Report\n\n%s\n", text)
	return b.String()
}

// find is the delegate with id, or nil; p.mu must be held.
func (p *Pool) find(id string) *delegate {
	for _, d := range p.all {
		if d.id == id {
			return d
		}
	}
	return nil
}

func (p *Pool) list() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	rows := make([]map[string]any, 0, len(p.all))
	for _, d := range p.all {
		end := d.end
		if d.state == Running {
			end = time.Now()
		}
		row := map[string]any{"id": d.id, "title": d.title, "state": d.state,
			"elapsed": end.Sub(d.start).Round(time.Second).String(), "tool_calls": len(d.steps), "trace_id": d.traceID}
		if d.state != Running {
			row["turns"] = len(d.turns)
			if p.opts.Price != nil {
				row["usd"] = fmt.Sprintf("%.2f", p.opts.Price(d.turns))
			}
		}
		rows = append(rows, row)
	}
	return map[string]any{"delegates": rows}
}

func (p *Pool) peek(call toolcall.ToolCall) map[string]any {
	last, bad := toolcall.OptionalParam(call, "last", 10)
	if bad != nil {
		return bad
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	d := p.find(arg(call, "id"))
	if d == nil {
		return params.Error("no delegate %q", arg(call, "id"))
	}
	shown := d.steps[len(d.steps)-min(max(last, 1), len(d.steps)):]
	entries := make([]map[string]any, 0, len(shown))
	for _, s := range shown {
		result := s.result
		if len(result) > p.opts.StepResultLimit {
			result = strings.ToValidUTF8(result[:p.opts.StepResultLimit], "") + " [cut]"
		}
		entries = append(entries, map[string]any{"reason": s.reason, "tool": s.tool, "args": s.args, "result": result})
	}
	out := map[string]any{"state": d.state, "steps": len(d.steps), "entries": entries}
	if d.state != Running {
		out["report"] = p.cut(d.result)
	}
	return out
}

// cancel stops a delegate and waits for its final state until ctx ends. A
// delegate can outlast its cancellation, in a tool that ignores its context
// or in OnStop, and the parent's conversation must not hang on it.
func (p *Pool) cancel(ctx context.Context, call toolcall.ToolCall) map[string]any {
	p.mu.Lock()
	d := p.find(arg(call, "id"))
	p.mu.Unlock()
	if d == nil {
		return params.Error("no delegate %q", arg(call, "id"))
	}
	d.cancel(errCancelled)
	select {
	case <-d.done:
	case <-ctx.Done():
		return map[string]any{"state": Running, "note": "Cancelled, but it has not stopped yet. Its report reaches you when it does."}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return map[string]any{"state": d.state}
}

// record keeps one of d's tool calls for delegate_peek and its transcript,
// and the turns of the trace it ran under for LiveTurns. The trace is read
// here, on the delegate's own goroutine, since the executor appends to it
// between tool calls.
func (p *Pool) record(d *delegate, call toolcall.ToolCall, res map[string]any, trace *agenttrace.Trace[*Report]) {
	args := maps.Clone(call.Args)
	reason, _ := args["reasoning"].(string)
	delete(args, "reasoning")
	a, _ := json.Marshal(args)
	r, _ := json.Marshal(res)
	live := slices.Clone(trace.Turns)
	p.mu.Lock()
	defer p.mu.Unlock()
	d.steps = append(d.steps, step{reason: reason, tool: call.Name, args: string(a), result: string(r)})
	d.live = live
}

// provider serves a delegate the caller's tools, each call recorded and
// each result stamped with the delegate's clock. The report tool is the
// executor's, not one of these, so the report-only window never refuses it.
type provider struct {
	p *Pool
	d *delegate
}

func (pr provider) Tools(ctx context.Context, _ toolcall.EmptyTools) (map[string]toolcall.Tool[*Report], error) {
	box := ctx
	if pr.p.opts.Grace > 0 {
		var stop context.CancelFunc
		box, stop = pr.p.timeBox(ctx, pr.d.box-pr.p.since(pr.d.start))
		context.AfterFunc(ctx, stop)
	}
	tools, err := pr.p.opts.Tools(box, pr.d.id)
	if err != nil {
		return nil, err
	}
	// The caller may return one map to every delegate, so the wrappers go
	// in a map of their own.
	out := make(map[string]toolcall.Tool[*Report], len(tools))
	for name, t := range tools {
		inner := t.Handler
		t.Handler = func(ctx context.Context, call toolcall.ToolCall, trace *agenttrace.Trace[*Report], resp **Report) map[string]any {
			var res map[string]any
			if pr.p.opts.Grace > 0 && pr.p.since(pr.d.start) >= pr.d.box*reportOnlyPercent/100 {
				res = params.Error("Your time box is up: call report now with what you have. No other tool runs from here on.")
			} else {
				// The inner result may be shared, so the clock goes on a copy.
				ctx, cancel := context.WithCancelCause(ctx)
				stop := context.AfterFunc(box, func() { cancel(context.Cause(box)) })
				res = maps.Clone(inner(ctx, call, trace, resp))
				stop()
				cancel(nil)
				if res == nil {
					res = map[string]any{}
				}
			}
			pr.p.record(pr.d, call, res, trace)
			elapsed := pr.p.since(pr.d.start)
			stampClock(res, pr.d.box, elapsed)
			pr.p.mu.Lock()
			pr.d.asked = max(pr.d.asked, elapsed)
			pr.p.mu.Unlock()
			return res
		}
		out[name] = t
	}
	return out, nil
}

var _ toolcall.ToolProvider[*Report, toolcall.EmptyTools] = (*provider)(nil)

// stampClock adds to res how much of a delegate's time box is left after
// elapsed and, from reportNowPercent of it on, an instruction to report.
// A model that cannot see the time does not wind down before the box ends.
func stampClock(res map[string]any, box, elapsed time.Duration) {
	res["time_left"] = fmt.Sprintf("%s of %s (%s elapsed)",
		max(box-elapsed, 0).Round(time.Second), box.Round(time.Second), elapsed.Round(time.Second))
	if elapsed >= box*reportNowPercent/100 {
		res["report_now"] = "Stop investigating: call report on your next turn with what you have."
	}
}

// tracer forwards a delegate's traces to the tracer installed before it,
// and keeps the delegate's trace id and recorded turns.
type tracer struct {
	inner agenttrace.Tracer[*Report]
	p     *Pool
	d     *delegate
}

func (t *tracer) NewTrace(ctx context.Context, prompt string, opts ...agenttrace.StartTraceOption) *agenttrace.Trace[*Report] {
	tr := t.inner.NewTrace(ctx, prompt, opts...)
	t.p.mu.Lock()
	defer t.p.mu.Unlock()
	t.d.traceID = tr.ID
	return tr
}

func (t *tracer) RecordTrace(tr *agenttrace.Trace[*Report]) {
	t.inner.RecordTrace(tr)
	// The live turns drop before OnTrace counts the recorded ones, so a
	// caller summing both may briefly undercount, and never counts a turn
	// twice.
	t.p.mu.Lock()
	t.d.turns = append(t.d.turns, tr.Turns...)
	t.d.live = nil
	t.p.mu.Unlock()
	if t.p.opts.OnTrace != nil {
		t.p.opts.OnTrace(tr)
	}
}

var _ agenttrace.Tracer[*Report] = (*tracer)(nil)

// newID is d-<8 hex>.
func newID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return "d-" + hex.EncodeToString(b)
}
