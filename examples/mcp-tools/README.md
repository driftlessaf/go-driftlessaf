# MCP tools

This example shows an agent that calls the tools of a remote
[Model Context Protocol](https://modelcontextprotocol.io/) (MCP) server, and
the server it calls. The server serves a small glossary. The agent answers a
question with the glossary's definitions.

## Layout

| File | Part |
| --- | --- |
| [`server.go`](./server.go) | The server: two read-only tools, `list_terms` and `define`, served over the Streamable HTTP transport by `mcpserver.NewHTTPHandler`. `mcpserver.WithTokenVerifier` admits only requests with a valid Bearer token. |
| [`agent.go`](./agent.go) | The agent: a `metaagent` agent whose tools come from `mcpclient.NewProvider`. |
| [`cmd/server`](./cmd/server/main.go) | Runs the server. |
| [`cmd/agent`](./cmd/agent/main.go) | Asks the agent a question and prints its answer. |
| [`mcptools_test.go`](./mcptools_test.go) | Runs the server and the agent's tools together in one process. |

## The server

`NewHandler` builds an `*mcp.Server` from the glossary's tools with
`mcpserver.FromTools`, and serves it with `mcpserver.NewHTTPHandler`:

```go
server := mcpserver.FromTools("glossary", serverTools(), mcpserver.WithVersion("1.0.0"))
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

In another shell with the same `GLOSSARY_TOKEN`, ask the agent a question. The
agent calls a model on Vertex AI, so it needs Google Cloud credentials:

```bash
export GCP_PROJECT_ID=my-project
go run ./mcp-tools/cmd/agent "What does a reconciler do?"
```

| Variable | Program | Default |
| --- | --- | --- |
| `GLOSSARY_TOKEN` | both | (required) |
| `LISTEN_ADDR` | server | `127.0.0.1:8080` |
| `GLOSSARY_URL` | agent | `http://127.0.0.1:8080/mcp` |
| `GCP_PROJECT_ID` | agent | (required) |
| `GCP_REGION` | agent | `global` |
| `AGENT_MODEL` | agent | `gemini-4-hydrogen` |

To serve other hosts, put the server behind TLS and set `GLOSSARY_URL` to its
`https` URL.

Neither program installs an OpenTelemetry tracer provider, so the agent
records no spans and its MCP requests carry no trace context. To trace the
tool calls, install a tracer provider in the agent process before it calls
`agent.Execute`.
