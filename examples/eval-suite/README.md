# eval-suite

An example eval suite built on
[`agents/evals/evalcli`](../../agents/evals/evalcli). It runs an agent over a
set of cases, scores each run, writes the results with the file sink, and
fails when a score falls below a threshold contract. It needs no cloud
project and no model.

## What it shows

- **Cases** in [`testdata/`](./testdata/): each `<name>.input.yaml` is a
  question and `<name>.golden.yaml` its expected answer, loaded with
  `experiment.LoadYAMLDataset`.
- **The agent under test** in [`agent.go`](./agent.go): a unit converter that
  records a trace with one call to its `lookup_conversion` tool, as a
  model-backed agent does. Replace `convert` with a real agent of the same
  shape.
- **Scorers** in [`main.go`](./main.go):
  - `no-errors` and `calls-lookup` read the trace, with the callbacks in
    [`agents/evals`](../../agents/evals).
  - `correct-answer` compares the answer with the golden answer, as a custom
    `experiment.Scorer`.
  - `evalcli.Run` adds `no-refusal` to every suite, so the results show four
    scorers.
- **The gate**: [`thresholds.yaml`](./thresholds.yaml) sets the minimum mean
  for each scorer.

## Running it

From the `examples` directory:

```bash
# Run every case and write eval-results-*.json to ./out.
OUTPUT_DIR=out go run ./eval-suite

# Run the first three cases only.
OUTPUT_DIR=out go run ./eval-suite --short

# Also fail when a mean is below the threshold contract.
OUTPUT_DIR=out go run ./eval-suite --gate --thresholds eval-suite/thresholds.yaml
```

The tests run the suite end to end, and check that the gate stops an agent
that gives a wrong answer or skips its tool:

```bash
go test ./eval-suite
```

## Next steps

- **Grade with an LLM judge.** Build a judge with `evalcli.NewJudge` or
  `evalcli.NewRoutedJudge` and score with `evalcli.PerCaseJudgeScorers`, as
  the judge quality suite in [`agents/judge/quality`](../../agents/judge/quality)
  does.
- **Send results elsewhere.** Add a sink to `RunConfig.Backends` and select it
  with `--backend` or `EVAL_BACKEND`.
- **Restrict the judge model.** Set `RunConfig.ModelValidator` to refuse a
  model your program does not allow before any case runs.
