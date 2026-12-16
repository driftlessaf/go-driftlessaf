/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpclient

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"chainguard.dev/driftlessaf/agents/toolcall"
	"github.com/chainguard-dev/clog"
	"github.com/google/go-cmp/cmp"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// recordedLog is one log record kept by recordingHandler.
type recordedLog struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

// recordingHandler is a slog.Handler that keeps every record it handles.
type recordingHandler struct {
	mu      sync.Mutex
	records []recordedLog
}

var _ slog.Handler = (*recordingHandler)(nil)

func (*recordingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordingHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]any, r.NumAttrs())
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, recordedLog{level: r.Level, msg: r.Message, attrs: attrs})
	return nil
}

func (h *recordingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h *recordingHandler) WithGroup(string) slog.Handler { return h }

// toolsLogged returns the "tools" attribute of the first record at level, or
// nil when no record at that level carries one.
func (h *recordingHandler) toolsLogged(level slog.Level) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.records {
		if r.level != level {
			continue
		}
		if tools, ok := r.attrs["tools"].([]string); ok {
			return tools
		}
	}
	return nil
}

// newToolServer serves a real MCP server over HTTP that lists the given tools,
// pageSize to a tools/list page (0 keeps the SDK default).
func newToolServer(t *testing.T, pageSize int, names ...string) string {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "allowlist-test", Version: "0.1.0"}, &mcp.ServerOptions{PageSize: pageSize})
	for _, name := range names {
		server.AddTool(&mcp.Tool{
			Name:        name,
			Description: "tool " + name,
			InputSchema: map[string]any{"type": "object"},
		}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "{}"}}}, nil
		})
	}
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{Stateless: true}))
	t.Cleanup(ts.Close)
	return ts.URL + "/"
}

func TestProviderToolsAllowlist(t *testing.T) {
	serverName := fmt.Sprintf("srv%d", rand.Int64N(1_000_000))
	prefixed := func(names ...string) []string {
		out := make([]string, 0, len(names))
		for _, n := range names {
			out = append(out, serverName+"__"+n)
		}
		return out
	}

	tests := []struct {
		name        string
		pageSize    int
		offered     []string
		allow       []string
		wantTools   []string
		wantSkipped []string
		wantMissing []string
	}{{
		name:      "unset registers every tool",
		offered:   []string{"alpha", "beta", "gamma"},
		wantTools: prefixed("alpha", "beta", "gamma"),
	}, {
		name:        "set registers only listed tools",
		offered:     []string{"alpha", "beta", "gamma"},
		allow:       []string{"gamma", "alpha"},
		wantTools:   prefixed("alpha", "gamma"),
		wantSkipped: []string{"beta"},
	}, {
		name:        "listed tool the server does not offer",
		offered:     []string{"alpha", "beta"},
		allow:       []string{"alpha", "delta"},
		wantTools:   prefixed("alpha"),
		wantSkipped: []string{"beta"},
		wantMissing: []string{"delta"},
	}, {
		name:        "listed tool on a later tools/list page",
		pageSize:    2,
		offered:     []string{"alpha", "beta", "gamma", "delta", "epsilon"},
		allow:       []string{"alpha", "epsilon"},
		wantTools:   prefixed("alpha", "epsilon"),
		wantSkipped: []string{"beta", "delta", "gamma"},
	}, {
		name:      "unset registers tools from every page",
		pageSize:  2,
		offered:   []string{"alpha", "beta", "gamma"},
		wantTools: prefixed("alpha", "beta", "gamma"),
	}, {
		name:        "tool the server adds later stays off",
		offered:     []string{"alpha", "beta", "write_records"},
		allow:       []string{"alpha", "beta"},
		wantTools:   prefixed("alpha", "beta"),
		wantSkipped: []string{"write_records"},
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := &recordingHandler{}
			ctx := clog.WithLogger(t.Context(), clog.New(logs))

			cfg := Config{MCPServers: map[string]ServerConfig{
				serverName: {Type: "http", URL: newToolServer(t, tt.pageSize, tt.offered...), Tools: tt.allow},
			}}
			tools, err := NewProvider(toolcall.NewEmptyToolsProvider[any]()).Tools(ctx, NewTools(toolcall.EmptyTools{}, cfg))
			if err != nil {
				t.Fatalf("Tools: %v", err)
			}

			if diff := cmp.Diff(tt.wantTools, slices.Sorted(maps.Keys(tools))); diff != "" {
				t.Errorf("registered tools (-want, +got):\n%s", diff)
			}
			if diff := cmp.Diff(tt.wantSkipped, logs.toolsLogged(slog.LevelInfo)); diff != "" {
				t.Errorf("skipped tools logged at info (-want, +got):\n%s", diff)
			}
			if diff := cmp.Diff(tt.wantMissing, logs.toolsLogged(slog.LevelWarn)); diff != "" {
				t.Errorf("missing tools logged at warn (-want, +got):\n%s", diff)
			}
		})
	}
}

func TestValidateTools(t *testing.T) {
	tool := fmt.Sprintf("tool_%d", rand.Int64N(1_000_000))
	tests := []struct {
		name    string
		tools   []string
		wantErr bool
	}{{
		name: "nil means every tool",
	}, {
		name:  "distinct names",
		tools: []string{tool, tool + "_other"},
	}, {
		name:    "empty list",
		tools:   []string{},
		wantErr: true,
	}, {
		name:    "duplicate name",
		tools:   []string{tool, tool},
		wantErr: true,
	}, {
		name:    "blank name",
		tools:   []string{""},
		wantErr: true,
	}, {
		name:    "surrounding space",
		tools:   []string{" " + tool},
		wantErr: true,
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateTools(tt.tools); (err != nil) != tt.wantErr {
				t.Errorf("validateTools(%q): got err = %v, wantErr = %v", tt.tools, err, tt.wantErr)
			}
		})
	}
}

// pagedLister serves tools/list pages from pages, keyed by the cursor that
// requests them: "" for the first page. Each page's NextCursor names the next
// key, as a real server's opaque cursor would. It counts its calls.
type pagedLister struct {
	pages map[string]*mcp.ListToolsResult
	err   error
	calls int
}

func (l *pagedLister) list(_ context.Context, params *mcp.ListToolsParams) (*mcp.ListToolsResult, error) {
	l.calls++
	if l.err != nil {
		return nil, l.err
	}
	page, ok := l.pages[params.Cursor]
	if !ok {
		return nil, fmt.Errorf("unknown cursor %q", params.Cursor)
	}
	return page, nil
}

func toolPage(next string, names ...string) *mcp.ListToolsResult {
	tools := make([]*mcp.Tool, 0, len(names))
	for _, name := range names {
		tools = append(tools, &mcp.Tool{Name: name})
	}
	return &mcp.ListToolsResult{Tools: tools, NextCursor: next}
}

func TestListAllTools(t *testing.T) {
	// endless hands out a fresh cursor on every page, so only the cap stops it.
	endless := make(map[string]*mcp.ListToolsResult, maxToolPages+1)
	endless[""] = toolPage("p1", "t0")
	for i := 1; i <= maxToolPages; i++ {
		endless[fmt.Sprintf("p%d", i)] = toolPage(fmt.Sprintf("p%d", i+1), fmt.Sprintf("t%d", i))
	}

	tests := []struct {
		name      string
		lister    *pagedLister
		wantTools []string
		wantCalls int
		wantErr   bool
	}{{
		name:      "single page",
		lister:    &pagedLister{pages: map[string]*mcp.ListToolsResult{"": toolPage("", "a", "b")}},
		wantTools: []string{"a", "b"},
		wantCalls: 1,
	}, {
		name: "follows cursors until empty",
		lister: &pagedLister{pages: map[string]*mcp.ListToolsResult{
			"":   toolPage("c1", "a"),
			"c1": toolPage("c2", "b"),
			"c2": toolPage("", "c"),
		}},
		wantTools: []string{"a", "b", "c"},
		wantCalls: 3,
	}, {
		name: "null entries are skipped",
		lister: &pagedLister{pages: map[string]*mcp.ListToolsResult{
			"": {Tools: []*mcp.Tool{nil, {Name: "a"}, nil}},
		}},
		wantTools: []string{"a"},
		wantCalls: 1,
	}, {
		name: "repeated cursor fails",
		lister: &pagedLister{pages: map[string]*mcp.ListToolsResult{
			"":   toolPage("c1", "a"),
			"c1": toolPage("c1", "b"),
		}},
		wantCalls: 2,
		wantErr:   true,
	}, {
		name:      "stops at the page cap",
		lister:    &pagedLister{pages: endless},
		wantCalls: maxToolPages,
		wantErr:   true,
	}, {
		name:      "page error fails",
		lister:    &pagedLister{err: errors.New("unavailable")},
		wantCalls: 1,
		wantErr:   true,
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tools, err := listAllTools(t.Context(), tt.lister.list)
			if (err != nil) != tt.wantErr {
				t.Fatalf("listAllTools: got err = %v, wantErr = %v", err, tt.wantErr)
			}
			if tt.lister.calls != tt.wantCalls {
				t.Errorf("tools/list calls: got = %d, wanted = %d", tt.lister.calls, tt.wantCalls)
			}
			if err != nil {
				if tools != nil {
					t.Errorf("tools on error: got = %v, wanted = nil", tools)
				}
				return
			}
			got := make([]string, 0, len(tools))
			for _, tool := range tools {
				got = append(got, tool.Name)
			}
			if diff := cmp.Diff(tt.wantTools, got); diff != "" {
				t.Errorf("tools (-want, +got):\n%s", diff)
			}
		})
	}
}
