/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package awsauth

import (
	"context"
	"fmt"
	"os"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
)

const (
	// EnvRegion names the required AWS region environment variable.
	EnvRegion = "AWS_REGION"
	// EnvProfile names the AWS IAM Identity Center (SSO) profile environment variable.
	EnvProfile = "AWS_PROFILE"
	// EnvRoleARN names the role assumed when using web identity.
	EnvRoleARN = "AWS_ROLE_ARN"
	// EnvGoogleAudience selects Google workload identity with this audience.
	EnvGoogleAudience = "AWS_GOOGLE_AUDIENCE"
	// EnvWebIdentityTokenFile names the file containing the web-identity token.
	EnvWebIdentityTokenFile = "AWS_WEB_IDENTITY_TOKEN_FILE" //nolint:gosec // G101: environment variable name, not a credential

	envAccessKeyID     = "AWS_ACCESS_KEY_ID"        //nolint:gosec // G101: environment variable name, not a credential
	envSecretAccessKey = "AWS_SECRET_ACCESS_KEY"    //nolint:gosec // G101: environment variable name, not a credential
	envSessionToken    = "AWS_SESSION_TOKEN"        //nolint:gosec // G101: environment variable name, not a credential
	envSecurityToken   = "AWS_SECURITY_TOKEN"       //nolint:gosec // G101: environment variable name, not a credential
	envBearerToken     = "AWS_BEARER_TOKEN_BEDROCK" //nolint:gosec // G101: environment variable name, not a credential
	envAnthropicAPIKey = "ANTHROPIC_AWS_API_KEY"    //nolint:gosec // G101: environment variable name, not a credential
)

// Config identifies an allowed AWS credential configuration.
//
// Profile is set for local AWS IAM Identity Center (SSO) authentication. It is
// empty for Google workload identity and file-based web identity. For the latter,
// the AWS SDK reads EnvRoleARN and
// EnvWebIdentityTokenFile from the environment.
type Config struct {
	Region  string
	Profile string
	// Google explicitly selects Google workload identity. Its zero value leaves
	// the existing SSO or token-file credential chain in use.
	Google GoogleConfig
}

// GoogleConfig identifies a Google workload allowed to assume an AWS role.
// The role trust policy must restrict the Google service account and audience.
type GoogleConfig struct {
	RoleARN  string
	Audience string
	// ServiceAccount, when set, is the email of a *.iam.gserviceaccount.com
	// account to mint the ID token as, through the IAM Credentials
	// generateIdToken API, instead of the metadata server's default account.
	// The metadata server's credentials authorize that call, never local ADC, so
	// the runtime service account needs iam.serviceAccounts.getOpenIdToken on
	// this account. Anyone who can mint this account's ID token can assume RoleARN.
	ServiceAccount string
	// FIPSEndpoint exchanges the ID token at the region's STS FIPS endpoint
	// (sts-fips.<region>.amazonaws.com). It covers that exchange only: clients
	// built from the loaded aws.Config choose their own endpoints. AWS serves
	// FIPS endpoints in some regions only
	// (https://aws.amazon.com/compliance/fips/); elsewhere the exchange fails.
	// False leaves the endpoint to the SDK's own settings, such as
	// AWS_USE_FIPS_ENDPOINT.
	FIPSEndpoint bool
}

type environment struct {
	GoogleAudience       string `env:"AWS_GOOGLE_AUDIENCE"`
	Region               string `env:"AWS_REGION"`
	Profile              string `env:"AWS_PROFILE"`
	RoleARN              string `env:"AWS_ROLE_ARN"`
	WebIdentityTokenFile string `env:"AWS_WEB_IDENTITY_TOKEN_FILE"`
	AccessKeyID          string `env:"AWS_ACCESS_KEY_ID"`
	SecretAccessKey      string `env:"AWS_SECRET_ACCESS_KEY"`
	SessionToken         string `env:"AWS_SESSION_TOKEN"`
	SecurityToken        string `env:"AWS_SECURITY_TOKEN"`
	BearerToken          string `env:"AWS_BEARER_TOKEN_BEDROCK"`
	AnthropicAPIKey      string `env:"ANTHROPIC_AWS_API_KEY"`
}

// ConfigFromEnv reads and validates SSO, Google workload identity, or token-file
// web-identity configuration.
// Static AWS credentials and Bedrock API keys are rejected.
func ConfigFromEnv(_ context.Context) (Config, error) {
	env := readEnvironment()
	if env.Region == "" {
		return Config{}, fmt.Errorf("AWS authentication requires %s", EnvRegion)
	}
	if err := env.validateSecrets(); err != nil {
		return Config{}, err
	}
	if env.GoogleAudience != "" {
		cfg := Config{Region: env.Region, Google: GoogleConfig{RoleARN: env.RoleARN, Audience: env.GoogleAudience}}
		if err := cfg.validateGoogle(env); err != nil {
			return Config{}, err
		}
		return cfg, nil
	}

	hasProfile := env.Profile != ""
	hasRole := env.RoleARN != ""
	hasTokenFile := env.WebIdentityTokenFile != ""
	if hasProfile && (hasRole || hasTokenFile) {
		return Config{}, fmt.Errorf("%s cannot be combined with %s or %s", EnvProfile, EnvRoleARN, EnvWebIdentityTokenFile)
	}
	if hasRole != hasTokenFile {
		return Config{}, fmt.Errorf("%s and %s must be set together", EnvRoleARN, EnvWebIdentityTokenFile)
	}
	if !hasProfile && !hasRole {
		return Config{}, fmt.Errorf("AWS authentication requires %s for AWS SSO or %s and %s for web identity", EnvProfile, EnvRoleARN, EnvWebIdentityTokenFile)
	}
	return Config{Region: env.Region, Profile: env.Profile}, nil
}

func readEnvironment() environment {
	return environment{
		GoogleAudience:       os.Getenv(EnvGoogleAudience),
		Region:               os.Getenv(EnvRegion),
		Profile:              os.Getenv(EnvProfile),
		RoleARN:              os.Getenv(EnvRoleARN),
		WebIdentityTokenFile: os.Getenv(EnvWebIdentityTokenFile),
		AccessKeyID:          os.Getenv(envAccessKeyID),
		SecretAccessKey:      os.Getenv(envSecretAccessKey),
		SessionToken:         os.Getenv(envSessionToken),
		SecurityToken:        os.Getenv(envSecurityToken),
		BearerToken:          os.Getenv(envBearerToken),
		AnthropicAPIKey:      os.Getenv(envAnthropicAPIKey),
	}
}

func (env environment) validateSecrets() error {
	if name := staticCredentialEnv(env); name != "" {
		return fmt.Errorf("AWS authentication does not permit static credentials from %s", name)
	}
	if name := apiKeyEnv(env); name != "" {
		return fmt.Errorf("AWS authentication does not permit Bedrock API-key authentication from %s", name)
	}
	return nil
}

// ValidateCredentials verifies that the AWS SDK credential chain selected by
// cfg is backed by AWS IAM Identity Center (SSO) or web identity.
func (cfg Config) ValidateCredentials(ctx context.Context) error {
	_, err := cfg.loadAWSConfig(ctx)
	return err
}

// LoadAWSConfig loads the refreshable AWS configuration selected by cfg,
// verifies that its credential provider is backed by AWS IAM Identity Center
// (SSO) or web identity, and confirms that credentials are currently
// available. Callers can bind the returned provider directly to a transport so
// validation and request signing use the same credential chain.
func (cfg Config) LoadAWSConfig(ctx context.Context) (aws.Config, error) {
	// The SDK cache detaches refresh work from caller cancellation. Avoid
	// starting that work when construction has already been cancelled.
	if err := ctx.Err(); err != nil {
		return aws.Config{}, err
	}
	awsCfg, err := cfg.loadAWSConfig(ctx)
	if err != nil {
		return aws.Config{}, err
	}
	if _, err := awsCfg.Credentials.Retrieve(ctx); err != nil {
		return aws.Config{}, fmt.Errorf("retrieving AWS credentials: %w", err)
	}
	return awsCfg, nil
}

func (cfg Config) loadAWSConfig(ctx context.Context) (aws.Config, error) {
	if cfg.Google != (GoogleConfig{}) {
		return cfg.loadGoogleConfig(ctx)
	}
	if os.Getenv(EnvGoogleAudience) != "" {
		return aws.Config{}, fmt.Errorf("%s requires explicit Google configuration; call ConfigFromEnv", EnvGoogleAudience)
	}
	loadOptions := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(cfg.Region),
	}
	if cfg.Profile != "" {
		loadOptions = append(loadOptions, awsconfig.WithSharedConfigProfile(cfg.Profile))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, loadOptions...)
	if err != nil {
		return aws.Config{}, fmt.Errorf("loading AWS credential configuration: %w", err)
	}
	provider, ok := awsCfg.Credentials.(aws.CredentialProviderSource)
	if !ok {
		return aws.Config{}, fmt.Errorf("credential provider %T does not expose its AWS source", awsCfg.Credentials)
	}
	sources := provider.ProviderSources()
	if cfg.Profile != "" {
		if !hasSSOCredentialSource(sources) {
			return aws.Config{}, fmt.Errorf("profile %q must be backed by AWS IAM Identity Center (SSO)", cfg.Profile)
		}
		return awsCfg, nil
	}
	if !slices.Contains(sources, aws.CredentialSourceEnvVarsSTSWebIDToken) {
		return aws.Config{}, fmt.Errorf("credentials must resolve from %s and %s", EnvRoleARN, EnvWebIdentityTokenFile)
	}
	return awsCfg, nil
}

func staticCredentialEnv(env environment) string {
	switch {
	case env.AccessKeyID != "":
		return envAccessKeyID
	case env.SecretAccessKey != "":
		return envSecretAccessKey
	case env.SessionToken != "":
		return envSessionToken
	case env.SecurityToken != "":
		return envSecurityToken
	default:
		return ""
	}
}

func apiKeyEnv(env environment) string {
	switch {
	case env.BearerToken != "":
		return envBearerToken
	case env.AnthropicAPIKey != "":
		return envAnthropicAPIKey
	default:
		return ""
	}
}

func hasSSOCredentialSource(sources []aws.CredentialSource) bool {
	for _, source := range sources {
		switch source {
		case aws.CredentialSourceProfileSSO,
			aws.CredentialSourceSSO,
			aws.CredentialSourceProfileSSOLegacy,
			aws.CredentialSourceSSOLegacy:
			return true
		}
	}
	return false
}
