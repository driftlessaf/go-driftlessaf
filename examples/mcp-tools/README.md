# MCP tools

This example shows an agent that calls the tools of a remote
[Model Context Protocol](https://modelcontextprotocol.io/) (MCP) server, and
the server it calls. The server serves a small glossary. The agent answers a
question with the glossary's definitions.

## Layout

| File | Part |
| --- | --- |
| [`server.go`](./server.go) | The server: two read-only tools, `list_terms` and `define`, served over the Streamable HTTP transport by `mcpserver.NewHTTPHandler`. `mcpserver.WithTokenVerifier` admits only requests with a valid Bearer token. |
| [`events.go`](./events.go) | The server's event type, `term.missing`, which clients poll through the MCP events extension. |
| [`agent.go`](./agent.go) | The agent: a `metaagent` agent whose tools come from `mcpclient.NewProvider`. |
| [`backend.go`](./backend.go) | The model backend: `NewTarget` declares one route for the chosen provider and model, and returns the `metaagent.Target` that `NewAgentWithTarget` runs the agent on. |
| [`cmd/server`](./cmd/server/main.go) | Runs the server. |
| [`cmd/agent`](./cmd/agent/main.go) | Asks the agent a question and prints its answer. |
| [`mcptools_test.go`](./mcptools_test.go) | Runs the server and the agent's tools together in one process. |

## The server

`NewHandler` builds an `*mcp.Server` from the glossary's tools with
`mcpserver.FromTools`, and serves it with `mcpserver.NewHTTPHandler`:

```go
missing := newMissingTerms()
server := mcpserver.FromTools("glossary", serverTools(missing),
    mcpserver.WithVersion("1.0.0"),
    mcpserver.WithEvents(missing.source()),
)
handler := mcpserver.NewHTTPHandler(
    func(*http.Request) *mcp.Server { return server },
    mcpserver.WithTokenVerifier(verifier, nil),
)
```

A request without a token the verifier accepts gets a 401 before it reaches a
tool. `StaticTokenVerifier` accepts one shared token, which keeps the example
self-contained. In production, use a verifier that checks a signed token's
issuer, audience and expiry. If the tokens come from an OAuth authorization
server, set `auth.RequireBearerTokenOptions.ResourceMetadataURL`, so that
clients can discover that server from the 401.

## The event type

When a caller asks `define` for a term the glossary lacks, the server records
a `term.missing` event. A client that writes definitions can poll for these
events to learn what to add. `mcpserver.WithEvents` offers the event type
through the MCP events extension, which is in Beta.

`define` keeps its read-only annotation. A missing term adds an entry to a
bounded log in memory and leaves the glossary unchanged, so a client can retry
the call safely. Do not copy the annotation to a tool that changes state its
callers rely on.

An event type is an `mcpevents.Source` with two functions:

- `Authorize` decides on every poll whether the caller may receive the
  events. The example allows every caller that has the token.
- `Poll` returns the events after a cursor. The cursor holds the client's
  whole position, so the server keeps no state for each client.

A client polls on a session from `mcpclient.Connect`:

```go
session, err := mcpclient.Connect(ctx, "glossary", serverConfig, authenticator)
// ...
client, err := mcpevents.NewClient(session)
// ...
params := &mcpevents.PollEventsParams{Name: "term.missing"}
for {
    result, err := client.Poll(ctx, params)
    // Stop or back off on an error: see the mcpevents package documentation.
    for _, event := range result.Events {
        // event.Data is {"term": "..."}. Skip an event.EventID seen before.
    }
    params.Cursor = result.Cursor
    // Wait for result.Wait(0) before the next poll.
}
```

The first poll has no cursor. It returns no events, and the cursor from which
later polls continue. The example keeps the last 100 events in memory. A
client that was away for longer, or since before a restart, gets `Truncated`
set to true and the events that are left. Replicas would need a log that they
share.

A caller of `define` wrote the term in the event. Treat it as untrusted input
before you give it to a model.

## The agent

`NewCallbacks` tells `mcpclient` where the server is, which of its tools to
use, and how to authenticate:

```go
mcpclient.NewTools(toolcall.EmptyTools{}, mcpclient.Config{
    MCPServers: map[string]mcpclient.ServerConfig{
        "glossary": {
            Type:           "http",
            URL:            endpoint,
            Tools:          []string{"list_terms", "define"},
            MaxResultBytes: 16 << 10,
        },
    },
}, mcpclient.WithAuth[toolcall.EmptyTools](mcpclient.FromTokenSource(ts)))
```

A remote server's tool listings and results go into the model context, so the
configuration limits what the server can send:

- `Tools` registers only the named tools. A tool the server adds later does
  not reach the model.
- `MaxResultBytes` replaces a larger tool result with an error.
- The authenticator adds the token only to requests for the configured
  server's scheme, host and port.

The model sees the tools as `glossary__list_terms` and `glossary__define`.
`NewCallbacks` accepts an `https` URL, or an `http` URL to a loopback IP
address, so the token does not cross a network in the clear.

When `mcpclient` cannot reach a server, or the server refuses the token, it
logs a warning and registers none of that server's tools. With a tracer
provider installed, the span of the failed request also ends with an error
status and an `error.type`, such as `401` for a refused token. The agent
would then answer without the glossary, and its answer would still look
valid. So `cmd/agent` calls `CheckTools` before `Execute`, and exits unless
the server offers both tools.

## Running tests

The tests need no cloud credentials and no network. They serve the glossary
on an in-process HTTP server, connect the agent's tool provider to it, and
call the tools the way the agent does when its model asks for them:

```bash
cd examples
go test -v ./mcp-tools/...
```

## Running the example

Start the server with a random token:

```bash
export GLOSSARY_TOKEN="$(openssl rand -hex 32)"
go run ./mcp-tools/cmd/server
```

In another shell with the same `GLOSSARY_TOKEN`, ask the agent a question. By
default the agent calls `gemini-4-hydrogen` on Vertex AI, so it needs Google
Cloud credentials:

```bash
export GCP_PROJECT_ID=my-project
go run ./mcp-tools/cmd/agent "What does a reconciler do?"
```

| Variable | Program | Default |
| --- | --- | --- |
| `GLOSSARY_TOKEN` | both | (required) |
| `LISTEN_ADDR` | server | `127.0.0.1:8080` |
| `GLOSSARY_URL` | agent | `http://127.0.0.1:8080/mcp` |
| `AGENT_PROVIDER` | agent | `vertex` |
| `AGENT_MODEL` | agent | `gemini-4-hydrogen` on `vertex`, required on the other providers |
| `AGENT_PROVIDER_MODEL_ID` | agent | `AGENT_MODEL` |
| `GCP_PROJECT_ID` | agent | (required on `vertex`) |
| `GCP_REGION` | agent | `global` |

To serve other hosts, put the server behind TLS and set `GLOSSARY_URL` to its
`https` URL.

### Choosing the model backend

`AGENT_PROVIDER` selects the provider: `vertex`, `anthropic`, `bedrock` or
`openai`. `AGENT_MODEL` names the model, and its family (Gemini, Claude or
OpenAI-compatible) selects the protocol. `NewTarget` declares one route for
that model on that provider, and `NewAgentWithTarget` builds the agent on it
with `metaagent.NewWithTarget`. Set `AGENT_PROVIDER_MODEL_ID` when the provider
needs another ID than `AGENT_MODEL`, such as an Amazon Bedrock inference
profile.

On `vertex`, an OpenAI-compatible model needs a `publisher/model` ID, such as
`google/gemini-3.5-flash-lite`. On `bedrock` and `openai`, a `publisher/model`
ID in `AGENT_MODEL` also needs `AGENT_PROVIDER_MODEL_ID`, because their APIs
take the provider's own model IDs.

Each provider finds its own credentials. No key passes through the example:

| Provider | Settings | Credentials |
| --- | --- | --- |
| `vertex` | `GCP_PROJECT_ID`, `GCP_REGION` | Application Default Credentials |
| `bedrock` | `AWS_REGION`, and `AWS_PROFILE` or `AWS_ROLE_ARN` with `AWS_WEB_IDENTITY_TOKEN_FILE`, as `awsauth.ConfigFromEnv` reads them | An AWS IAM Identity Center (SSO) profile, or web identity. `awsauth` refuses static keys. |
| `anthropic` | `ANTHROPIC_PROFILE`, the name of an SDK config profile, `configs/<name>.json` under `ANTHROPIC_CONFIG_DIR` (default `~/.config/anthropic`) | Workload identity federation, with the IDs the profile holds |
| `openai` | `OPENAI_IDENTITY_PROVIDER_ID`, `OPENAI_SERVICE_ACCOUNT_ID` | Workload identity federation, with a Google ID token from Application Default Credentials |

```bash
# Claude on Amazon Bedrock, through an inference profile
AGENT_PROVIDER=bedrock AWS_REGION=us-east-1 AWS_PROFILE=my-sso-profile \
AGENT_MODEL=claude-sonnet-5-5 AGENT_PROVIDER_MODEL_ID=us.anthropic.claude-sonnet-5-5 \
go run ./mcp-tools/cmd/agent "What does a reconciler do?"

# Claude on the Anthropic API
AGENT_PROVIDER=anthropic ANTHROPIC_PROFILE=my-profile AGENT_MODEL=claude-sonnet-5-5 \
go run ./mcp-tools/cmd/agent "What does a reconciler do?"

# An OpenAI model on the OpenAI API
AGENT_PROVIDER=openai OPENAI_IDENTITY_PROVIDER_ID=idp_... OPENAI_SERVICE_ACCOUNT_ID=svac_... \
AGENT_MODEL=gpt-6.3-astra go run ./mcp-tools/cmd/agent "What does a reconciler do?"
```

The agent checks the provider's settings and the model ID before it connects
to the glossary server, and exits if a setting is missing or the provider
cannot take the model ID.

Neither program installs an OpenTelemetry tracer provider, so the agent
records no spans and its MCP requests carry no trace context. To trace the
tool calls, install a tracer provider in the agent process before it calls
`agent.Execute`.
