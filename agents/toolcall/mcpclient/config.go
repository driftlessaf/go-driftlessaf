/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpclient

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
)

// LoadConfig reads and parses .mcp.json from the given filesystem. Returns
// fs.ErrNotExist if the file is absent, or a wrapped error if it cannot be
// parsed or fails validation.
func LoadConfig(fsys fs.FS) (Config, error) {
	data, err := fs.ReadFile(fsys, ".mcp.json")
	if err != nil {
		return Config{}, err
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("parsing .mcp.json: %w", err)
	}
	if err := validateConfig(cfg); err != nil {
		return Config{}, fmt.Errorf("validating .mcp.json: %w", err)
	}
	return cfg, nil
}

// validateConfig returns an error if any HTTP server URL does not use HTTPS,
// if a server's tools list is empty, names a tool twice, or holds a blank
// name, or if its result cap is negative. Unlike Connect, it refuses plain
// http even to a loopback IP address. A Config built in Go skips this check,
// and only Connect's scheme rule applies to it.
func validateConfig(cfg Config) error {
	for name, sc := range cfg.MCPServers {
		if err := validateTools(sc.Tools); err != nil {
			return fmt.Errorf("server %q tools: %w", name, err)
		}
		if sc.MaxResultBytes < 0 {
			return fmt.Errorf("server %q maxResultBytes must not be negative, got %d", name, sc.MaxResultBytes)
		}
		if sc.Type != "http" {
			continue
		}
		if !strings.HasPrefix(sc.URL, "https://") {
			return fmt.Errorf("server %q URL must use https, got %q", name, sc.URL)
		}
	}
	return nil
}

// validateTools checks a server's tools list. A nil list means every tool. A
// non-nil empty list is refused rather than read as "no tools", since omitting
// the field is the way to keep every tool.
func validateTools(tools []string) error {
	if tools == nil {
		return nil
	}
	if len(tools) == 0 {
		return errors.New("list is empty; omit it to register every tool")
	}
	seen := make(map[string]struct{}, len(tools))
	for _, tool := range tools {
		if strings.TrimSpace(tool) != tool || tool == "" {
			return fmt.Errorf("tool name %q is blank or has surrounding space", tool)
		}
		if _, ok := seen[tool]; ok {
			return fmt.Errorf("tool %q is listed twice", tool)
		}
		seen[tool] = struct{}{}
	}
	return nil
}
