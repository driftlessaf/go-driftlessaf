/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package gate

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"

	"gopkg.in/yaml.v3"
)

// ContractVersion is the contract format ParseContract reads. A contract that
// omits version is read as this version.
const ContractVersion = 1

// Contract is the parsed eval threshold contract.
type Contract struct {
	// Version is the contract format. ParseContract sets an omitted or zero
	// version to ContractVersion and rejects any other value, so a contract
	// written for a later format fails loudly instead of gating on rules this
	// package does not apply.
	Version int                        `yaml:"version"`
	Agents  map[string]AgentThresholds `yaml:"agents"`
}

// AgentThresholds is one agent's gating configuration.
type AgentThresholds struct {
	// Experiment is the experiment_name the eval CLI emits. Recorded for
	// operator reference; the gate keys on the agent and scorer names.
	Experiment string `yaml:"experiment"`
	// AgentName is the logical agent name stamped on eval-result rows.
	AgentName string `yaml:"agent_name"`
	// Scorers maps a contracted scorer name to its floor.
	Scorers map[string]ScorerThreshold `yaml:"scorers"`
	// MinCases is the minimum number of eval cases each contracted scorer must
	// have scored for the run to be gateable. Zero or omitted disables the
	// guardrail. A per-scorer MinCases overrides this value.
	MinCases int `yaml:"min_cases"`
}

// ScorerThreshold is the gating floor for a single scorer.
type ScorerThreshold struct {
	// MinPass is the minimum acceptable mean score for the run, in [0,1].
	// The key is required on every contracted scorer: ParseContract rejects a
	// contract that omits it, so a baseline-only floor is declared with an
	// explicit min_pass: 0.
	MinPass float64 `yaml:"min_pass"`
	// MinCases overrides the agent-level MinCases for this scorer. Zero or
	// omitted falls back to the agent-level value.
	MinCases int `yaml:"min_cases"`
	// Samples records how many times the eval run samples this scorer per case
	// and takes the median. The eval run configures the count itself, because
	// the contract may not reach the eval process. Zero or omitted means a
	// single call.
	Samples int `yaml:"samples"`
}

// ParseContract decodes the threshold contract and validates it.
func ParseContract(data []byte) (*Contract, error) {
	var c Contract
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("decode threshold contract: %w", err)
	}
	c.Version = cmp.Or(c.Version, ContractVersion)
	if err := c.validate(); err != nil {
		return nil, err
	}
	if err := c.requireMinPass(data); err != nil {
		return nil, err
	}
	return &c, nil
}

// requireMinPass rejects any contracted scorer whose min_pass key is absent
// or null.
// The typed decode collapses an omitted min_pass and an explicit min_pass: 0
// into the same value, so this re-reads the raw document to tell them apart:
// a contract that loses a floor must fail loudly instead of gating at 0.
func (c *Contract) requireMinPass(data []byte) error {
	var probe struct {
		Agents map[string]struct {
			Scorers map[string]map[string]any `yaml:"scorers"`
		} `yaml:"agents"`
	}
	if err := yaml.Unmarshal(data, &probe); err != nil {
		return fmt.Errorf("decode threshold contract: %w", err)
	}
	for _, name := range c.AgentNames() {
		for _, sName := range slices.Sorted(maps.Keys(c.Agents[name].Scorers)) {
			// A nil value means the key is present but null (min_pass: with no
			// value), which the typed decode also collapses to 0.
			if v, ok := probe.Agents[name].Scorers[sName]["min_pass"]; !ok || v == nil {
				return fmt.Errorf("agent %q scorer %q: min_pass is required", name, sName)
			}
		}
	}
	return nil
}

func (c *Contract) validate() error {
	if c.Version != ContractVersion {
		return fmt.Errorf("threshold contract version %d is not supported, want %d", c.Version, ContractVersion)
	}
	if len(c.Agents) == 0 {
		return errors.New("threshold contract has no agents")
	}
	for name, a := range c.Agents {
		if a.Experiment == "" {
			return fmt.Errorf("agent %q: experiment is required", name)
		}
		if len(a.Scorers) == 0 {
			return fmt.Errorf("agent %q: at least one contracted scorer is required", name)
		}
		if a.MinCases < 0 {
			return fmt.Errorf("agent %q: min_cases %d must not be negative", name, a.MinCases)
		}
		for sName, s := range a.Scorers {
			if s.MinPass < 0 || s.MinPass > 1 {
				return fmt.Errorf("agent %q scorer %q: min_pass %v out of range [0,1]", name, sName, s.MinPass)
			}
			if s.MinCases < 0 {
				return fmt.Errorf("agent %q scorer %q: min_cases %d must not be negative", name, sName, s.MinCases)
			}
			if s.Samples < 0 {
				return fmt.Errorf("agent %q scorer %q: samples %d must not be negative", name, sName, s.Samples)
			}
			if s.Samples > 0 && s.Samples%2 == 0 {
				return fmt.Errorf("agent %q scorer %q: samples %d must be odd, because an even count has no true median", name, sName, s.Samples)
			}
		}
	}
	return nil
}

// Agent returns the thresholds for the named agent, or false if the agent is
// not under contract.
func (c *Contract) Agent(name string) (AgentThresholds, bool) {
	a, ok := c.Agents[name]
	return a, ok
}

// AgentNames returns the contracted agent keys in sorted order.
func (c *Contract) AgentNames() []string {
	names := make([]string, 0, len(c.Agents))
	for n := range c.Agents {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
