/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpclient_test

import (
	"context"
	"encoding/json"
	"fmt"

	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/mcpclient"
)

func ExampleConfig() {
	raw := `{
		"mcpServers": {
			"filesystem": {
				"type": "http",
				"url": "https://mcp.example.com/",
				"tools": ["read_file", "list_directory"],
				"maxResultBytes": 65536
			},
			"stdio-tool": {
				"type": "stdio"
			}
		}
	}`

	var cfg mcpclient.Config
	if err := cfg.EnvDecode(raw); err != nil {
		panic(err)
	}

	for name, sc := range cfg.MCPServers {
		if sc.Type != "http" {
			continue
		}
		fmt.Printf("server %q: %s, tools %q, result cap %d bytes\n", name, sc.URL, sc.Tools, sc.MaxResultBytes)
	}
	// Output:
	// server "filesystem": https://mcp.example.com/, tools ["read_file" "list_directory"], result cap 65536 bytes
}

func ExampleNewProvider() {
	ctx := context.Background()

	var cfg mcpclient.Config
	if err := json.Unmarshal([]byte(`{"mcpServers":{"docs":{"type":"http","url":"https://mcp.example.com/"}}}`), &cfg); err != nil {
		panic(err)
	}

	// The provider adds each server's tools, named "<server>__<tool>", to
	// the base provider's tools. It connects when Tools is called, and
	// closes the sessions when ctx is done.
	provider := mcpclient.NewProvider(toolcall.NewEmptyToolsProvider[any]())
	tools, err := provider.Tools(ctx, mcpclient.NewTools(toolcall.EmptyTools{}, cfg,
		mcpclient.WithAuth[toolcall.EmptyTools](mcpclient.Anonymous)))
	if err != nil {
		panic(err)
	}
	for name := range tools {
		fmt.Println(name)
	}
}
