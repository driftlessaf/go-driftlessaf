# DriftlessAF agentic AI infrastructure

This directory contains tools and agents for AI use with DriftlessAF.

They can be used independently but are best used together with the DriftlessAF
workqueue found in `/workqueue` and the reconciler bots found in `/reconcilers`.

The following components are available:

- **AI executors**: Production-ready executors for Google Gemini and Anthropic
  Claude models in   `agents/executor/`.
- **System One client**: Typed-question client for TypeSafe AI's Jev model or
  self-hosted Hopper (yes/no probabilities, choices, rubric scores) in
  `agents/executor/systemone/`. Use `WithHopper` or a Hopper route to select
  Hopper, which requires an explicit endpoint and no API key and sends one
  question per request.
- **Batch prediction client**: Submits Claude and Gemini requests as Vertex AI
  batch prediction jobs and collects their results, for work that can wait
  hours at about half the online price, in `agents/executor/batch/`. A
  caller-chosen submission id makes resubmission return the existing job.
- **Evaluation framework**: Testing and monitoring agent quality with
  comprehensive metrics in `agents/evals/`.
- **OpenTelemetry metrics**: Built-in observability for AI operations in
  `agents/metrics/`.
- **Prompt building**: Utilities for constructing and managing prompts in
  `agents/promptbuilder/`.
- **Tool calling**: Helpers for function/tool calling with Claude and Gemini
  in`agents/toolcall/`.
  Worktree search callbacks can set `SearchResult.Note` to describe omissions or
  limitations; `search_codebase` includes nonempty notes in its response so the
  model can distinguish an incomplete search from an absence of matches.
- **Result parsing**: Structured output extraction from model responses in
  `agents/result/`.
- **Delegates**: Tools that let an agent start background sub-agents, each
  with a time box, and get their reports back, in `agents/delegate/`.

For providers that support the Responses API, prefer
[`responsesexecutor`](executor/openai/responsesexecutor/README.md).
Use `executor/openai/chatcompletionexecutor` for providers that require
Chat Completions.

## Evaluation packages

An eval program hands its run to `evalcli`, and takes its cases and scorers
from the packages below it. The [module README](../README.md#evaluations)
describes each package.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="../docs/images/evals-packages-dark.svg">
  <img alt="The eval packages as layers: your eval program on evalcli, on experiment, gate and report, on evals, judge and replay, on agenttrace." src="../docs/images/evals-packages-light.svg">
</picture>
