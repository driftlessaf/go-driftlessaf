# DriftlessAF

[DriftlessAF](https://github.com/driftlessaf) is Chainguard's foundational
agentic framework for building AI-powered automation and resilient GitHub
reconcilers.

## Features

This project includes the following Go modules and functionality.

### Agentic AI infrastructure

- **AI executors**: Production-ready executors for Google Gemini and Anthropic Claude
  models, and for OpenAI-compatible APIs (Responses and Chat Completions).
- **Evaluation framework**: Testing and monitoring agent quality with comprehensive metrics.
  See [Evaluations](#evaluations).
- **OpenTelemetry metrics**: Built-in observability for AI operations.
- **Prompt building**: Utilities for constructing and managing prompts.
- **Tool calling**: Helpers for function/tool calling with Claude and Gemini.
- **MCP**: Client and server support for the Model Context Protocol. See [MCP](#mcp).
- **Result parsing**: Structured output extraction from model responses.

Find more information in the [agents README](./agents/README.md).

### MCP

Agents can call the tools of remote
[Model Context Protocol](https://modelcontextprotocol.io/) (MCP) servers. You
can also serve any set of tools as an MCP server.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/mcp-directions-dark.svg">
  <img alt="mcpclient lets your agent call remote MCP servers; mcpserver lets other MCP clients call your tools. Both use toolcall.Tool." src="docs/images/mcp-directions-light.svg">
</picture>

- **MCP client**: Connects an agent to remote MCP servers over Streamable HTTP
  ([`agents/toolcall/mcpclient`](./agents/toolcall/mcpclient/)). An
  `Authenticator` adds credentials to the requests for each server. Per server,
  you can allow only the tools you list and cap the size of tool results.
- **MCP server**: Serves `toolcall.Tool` definitions as an MCP server, over
  stdio or Streamable HTTP, with optional Bearer token checks
  ([`agents/toolcall/mcpserver`](./agents/toolcall/mcpserver/)).
- **MCP events**: Lists a server's event types and polls one of them, through
  the MCP events extension (`io.modelcontextprotocol/events`, Beta), on a
  session that `mcpclient.Connect` opened. `mcpserver.WithEvents` serves event
  types for clients to poll
  ([`agents/toolcall/mcpevents`](./agents/toolcall/mcpevents/)). A reconciler
  can follow an event type from a workqueue
  ([`reconcilers/mcpeventsreconciler`](./reconcilers/mcpeventsreconciler/)).

A remote server chooses its own tool names, listings and results, so the
client checks each step of a request:

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/mcp-client-guards-dark.svg">
  <img alt="The path from config to result in mcpclient, with the check each stage applies to a remote MCP server." src="docs/images/mcp-client-guards-light.svg">
</picture>

Each MCP request gets a client span. A tool call also sends the W3C trace
context in its `_meta`, so the server's spans join the agent's trace:

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/mcp-call-trace-dark.svg">
  <img alt="Sequence of a tool call through mcpclient, with the spans it records and the trace context it forwards." src="docs/images/mcp-call-trace-light.svg">
</picture>

Start with the [mcp-tools](./examples/mcp-tools/) example: a glossary MCP
server, an agent that calls it, and a reconciler that follows its events. Its
tests run them in one process, with no credentials and no network:

```bash
cd examples
go test -v ./mcp-tools/...
```

### Evaluations

The evaluation framework runs an agent over a set of cases and scores each
run. A score comes from a check on the agent's trace, a check on its output, or
a model that acts as a judge.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/evals-pipeline-dark.svg">
  <img alt="An eval run: cases go to the runner, which runs the agent, scores each trace and output, writes a summary, and the gate passes or blocks it." src="docs/images/evals-pipeline-light.svg">
</picture>

- **Trace checks**: Observers and ready-made checks on a completed agent trace,
  such as tool-call counts and errors, with result collection and Prometheus
  metrics ([`agents/evals`](./agents/evals/)).
  [`testevals`](./agents/evals/testevals/) reports the checks through `go test`.
- **Model judge**: Grades an output against a criterion, with or without a
  golden answer, on a scale of 0.0 to 1.0 ([`agents/judge`](./agents/judge/)).
- **Experiments**: Runs an agent over a dataset of cases and records the mean
  of each scorer ([`agents/evals/experiment`](./agents/evals/experiment/)). The
  [`gate`](./agents/evals/experiment/gate/) subpackage checks the means against
  a threshold contract.
- **Eval runner**: The shared main of an eval program: flags, result sinks,
  judge construction and the gate
  ([`agents/evals/evalcli`](./agents/evals/evalcli/)).
- **Replay**: Records an agent's tool calls against live systems and replays
  them offline, so a case keeps the data it was graded on
  ([`agents/evals/replay`](./agents/evals/replay/)).
- **Reports**: Turns collected results into a markdown report
  ([`agents/evals/report`](./agents/evals/report/)).

Replay keeps the data a case was graded on, so the eval runs offline. A call
the snapshot cannot answer counts as a coverage gap, not as an agent failure:

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/evals-replay-dark.svg">
  <img alt="Replay records an agent's tool calls against live systems into a snapshot file, then serves the snapshot in the eval so cases run offline." src="docs/images/evals-replay-light.svg">
</picture>

Two commands come with the framework.
[`eval-gate`](./agents/evals/cmd/eval-gate/) checks an eval summary file
against a threshold contract. [`eval-judge`](./agents/judge/cmd/eval-judge/)
runs the quality suite of the model judge itself.

Start with the [eval-suite](./examples/eval-suite/) example. It needs no cloud
project and no model:

```bash
cd examples
OUTPUT_DIR=out go run ./eval-suite --gate --thresholds eval-suite/thresholds.yaml
```

### Reconciler infrastructure

Production-ready reconciler infrastructure based on the Kubernetes
reconciliation pattern, adapted for GitHub automation:

- **Workqueue system**: GCS-backed state persistence with retry, exponential
  backoff, and concurrency control (`workqueue/`). Find more information in the
  [workqueue README](./workqueue/README.md).
- **Reconcilers**: Process GitHub pull requests, repository file paths, APK
  packages, and OCI artifacts (`reconcilers/`). Find more information in the
  [reconciler README](./reconcilers/README.md).

## Installation

```bash
go get chainguard.dev/driftlessaf@latest
```

## Usage

See the package documentation for examples and the API reference.

## Examples

- [github-pr-validator](./examples/github-pr-validator/)
- [github-pr-autofix](./examples/github-pr-autofix/)
- [github-issue-materializer](./examples/github-issue-materializer/)
- [github-path-modernizer](./examples/github-path-modernizer/)
- [mcp-tools](./examples/mcp-tools/)
- [eval-suite](./examples/eval-suite/)

See the [examples README](./examples/README.md) for more information.

## Build

This repository contains two Go modules — the root `chainguard.dev/driftlessaf`
library and the `chainguard.dev/driftlessaf/examples` module. Build and test each
from its own directory.

Go 1.27.4 or newer is required, as specified in both `go.mod` files.

Root library:

```bash
go build ./...
go test ./...
```

Examples:

```bash
cd examples
go build ./...
go test ./...
```

## License

[Apache-2.0](./LICENSE)
