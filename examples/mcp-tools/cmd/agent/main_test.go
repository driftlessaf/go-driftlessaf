/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package main

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/anthropicauth"
	"chainguard.dev/driftlessaf/agents/awsauth"
	"chainguard.dev/driftlessaf/agents/metaagent"
	"chainguard.dev/driftlessaf/agents/modelrouter"
	"chainguard.dev/driftlessaf/agents/openaiauth"
	mcptools "chainguard.dev/driftlessaf/examples/mcp-tools"
	"github.com/google/go-cmp/cmp"
)

// backendEnvNames are the variables that backendFromEnv, awsauth.ConfigFromEnv
// and anthropicauth.ConfigFromEnv read, and the ones the Anthropic SDK reads
// for a profile's missing fields. Each test case starts with all of them
// empty.
var backendEnvNames = []string{
	"AGENT_PROVIDER", "AGENT_MODEL", "AGENT_PROVIDER_MODEL_ID",
	"GCP_PROJECT_ID", "GCP_REGION",
	"OPENAI_IDENTITY_PROVIDER_ID", "OPENAI_SERVICE_ACCOUNT_ID",
	awsauth.EnvRegion, awsauth.EnvProfile, awsauth.EnvRoleARN, awsauth.EnvGoogleAudience, awsauth.EnvWebIdentityTokenFile,
	"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_SECURITY_TOKEN",
	"AWS_BEARER_TOKEN_BEDROCK", "ANTHROPIC_AWS_API_KEY",
	anthropicauth.EnvProfile, anthropicauth.EnvConfigDir, anthropicauth.EnvIdentityTokenSource,
	anthropicauth.EnvActionsIDTokenRequestURL, anthropicauth.EnvActionsIDTokenRequestToken,
	"ANTHROPIC_ORGANIZATION_ID", "ANTHROPIC_WORKSPACE_ID", "ANTHROPIC_FEDERATION_RULE_ID",
	"ANTHROPIC_SERVICE_ACCOUNT_ID", "ANTHROPIC_IDENTITY_TOKEN_FILE",
}

// writeAnthropicProfile writes an Anthropic SDK config profile named name
// under dir, and returns the Config that anthropicauth reads from it.
func writeAnthropicProfile(t *testing.T, dir, name string) anthropicauth.Config {
	t.Helper()
	want := anthropicauth.Config{
		FederationRuleID: "fdrl_" + rand.Text(),
		OrganizationID:   rand.Text(),
		ServiceAccountID: "svac_" + rand.Text(),
		WorkspaceID:      "wrkspc_" + rand.Text(),
	}
	configs := filepath.Join(dir, "configs")
	if err := os.MkdirAll(configs, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	profile := fmt.Sprintf(`{
  "version": "1.0",
  "organization_id": %q,
  "workspace_id": %q,
  "authentication": {
    "type": "oidc_federation",
    "federation_rule_id": %q,
    "service_account_id": %q
  }
}`, want.OrganizationID, want.WorkspaceID, want.FederationRuleID, want.ServiceAccountID)
	if err := os.WriteFile(filepath.Join(configs, name+".json"), []byte(profile), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return want
}

func TestBackendFromEnv(t *testing.T) {
	project := "project-" + strings.ToLower(rand.Text())
	configDir := t.TempDir()
	anthropic := writeAnthropicProfile(t, configDir, "glossary")
	openai := openaiauth.Config{IdentityProviderID: "idp_" + rand.Text(), ServiceAccountID: "svac_" + rand.Text()}
	// A profile that configDir does not hold. Reading the Anthropic settings
	// fails on it, as reading the AWS settings fails without AWS_REGION.
	const missingProfile = "missing"

	// The cases call t.Setenv, so they cannot run in parallel.
	tests := []struct {
		name    string
		env     map[string]string
		want    mcptools.BackendConfig
		wantErr string
	}{{
		name: "default provider reads neither the AWS nor the Anthropic settings",
		env: map[string]string{
			"GCP_PROJECT_ID":           project,
			anthropicauth.EnvConfigDir: configDir,
			anthropicauth.EnvProfile:   missingProfile,
		},
		want: mcptools.BackendConfig{Vertex: metaagent.VertexConfig{ProjectID: project}},
	}, {
		name: "Vertex AI",
		env: map[string]string{
			"AGENT_PROVIDER":          "vertex",
			"AGENT_MODEL":             "claude-sonnet-5-5@default",
			"AGENT_PROVIDER_MODEL_ID": "claude-sonnet-5-5@20261101",
			"GCP_PROJECT_ID":          project,
			"GCP_REGION":              "us-east5",
		},
		want: mcptools.BackendConfig{
			Provider:        modelrouter.ProviderVertexAI,
			Model:           "claude-sonnet-5-5@default",
			ProviderModelID: "claude-sonnet-5-5@20261101",
			Vertex:          metaagent.VertexConfig{ProjectID: project},
			VertexRegion:    "us-east5",
		},
	}, {
		name: "Anthropic API reads its profile and not the AWS settings",
		env: map[string]string{
			"AGENT_PROVIDER":           "anthropic",
			"AGENT_MODEL":              "claude-sonnet-5-5",
			anthropicauth.EnvConfigDir: configDir,
			anthropicauth.EnvProfile:   "glossary",
		},
		want: mcptools.BackendConfig{
			Provider:  modelrouter.ProviderAnthropic,
			Model:     "claude-sonnet-5-5",
			Anthropic: anthropic,
		},
	}, {
		name: "Anthropic API with a missing profile",
		env: map[string]string{
			"AGENT_PROVIDER":           "anthropic",
			"AGENT_MODEL":              "claude-sonnet-5-5",
			anthropicauth.EnvConfigDir: configDir,
			anthropicauth.EnvProfile:   missingProfile,
		},
		wantErr: fmt.Sprintf(`provider "anthropic": loading anthropic profile %q`, missingProfile),
	}, {
		name: "Amazon Bedrock reads the AWS settings and not the Anthropic ones",
		env: map[string]string{
			"AGENT_PROVIDER":           "bedrock",
			"AGENT_MODEL":              "claude-sonnet-5-5",
			"AGENT_PROVIDER_MODEL_ID":  "us.anthropic.claude-sonnet-5-5",
			awsauth.EnvRegion:          "us-east-1",
			awsauth.EnvProfile:         "sso-profile",
			anthropicauth.EnvConfigDir: configDir,
			anthropicauth.EnvProfile:   missingProfile,
		},
		want: mcptools.BackendConfig{
			Provider:        modelrouter.ProviderAWSBedrock,
			Model:           "claude-sonnet-5-5",
			ProviderModelID: "us.anthropic.claude-sonnet-5-5",
			AWS:             awsauth.Config{Region: "us-east-1", Profile: "sso-profile"},
		},
	}, {
		name: "Amazon Bedrock without AWS_REGION",
		env: map[string]string{
			"AGENT_PROVIDER":   "bedrock",
			"AGENT_MODEL":      "claude-sonnet-5-5",
			awsauth.EnvProfile: "sso-profile",
		},
		wantErr: `provider "bedrock": AWS authentication requires AWS_REGION`,
	}, {
		name: "OpenAI API reads neither the AWS nor the Anthropic settings",
		env: map[string]string{
			"AGENT_PROVIDER":              "openai",
			"AGENT_MODEL":                 "gpt-6.3-astra",
			"OPENAI_IDENTITY_PROVIDER_ID": openai.IdentityProviderID,
			"OPENAI_SERVICE_ACCOUNT_ID":   openai.ServiceAccountID,
			anthropicauth.EnvConfigDir:    configDir,
			anthropicauth.EnvProfile:      missingProfile,
		},
		want: mcptools.BackendConfig{
			Provider: modelrouter.ProviderOpenAI,
			Model:    "gpt-6.3-astra",
			OpenAI:   openai,
		},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, name := range backendEnvNames {
				t.Setenv(name, "")
			}
			for name, value := range tt.env {
				t.Setenv(name, value)
			}

			got, err := backendFromEnv(t.Context())
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("backendFromEnv: got = nil error, want an error containing %q", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("backendFromEnv error: got = %q, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("backendFromEnv: %v", err)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("backend (-want, +got):\n%s", diff)
			}
		})
	}
}
