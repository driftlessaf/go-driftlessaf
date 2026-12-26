/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package awsauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	httpmetrics "github.com/chainguard-dev/terraform-infra-common/pkg/httpmetrics"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/api/iamcredentials/v1"
	"google.golang.org/api/option"
)

func TestGoogleConfiguration(t *testing.T) {
	tests := []struct {
		name   string
		config Config
		env    map[string]string
		want   string
	}{
		{name: "missing role", config: Config{Google: GoogleConfig{Audience: "aud"}}, want: "role ARN and audience"},
		{name: "missing audience", config: Config{Google: GoogleConfig{RoleARN: "role"}}, want: "role ARN and audience"},
		{name: "typed profile", config: Config{Profile: "sso", Google: GoogleConfig{RoleARN: "role", Audience: "aud"}}, want: "cannot be combined"},
		{name: "ambient profile", env: map[string]string{EnvProfile: "sso"}, want: "cannot be combined"},
		{name: "ambient file", env: map[string]string{EnvWebIdentityTokenFile: "token"}, want: "cannot be combined"},
		{name: "different role", env: map[string]string{EnvRoleARN: "other"}, want: "role conflicts"},
		{name: "different audience", env: map[string]string{EnvGoogleAudience: "other"}, want: "audience conflicts"},
		{name: "static key", env: map[string]string{envAccessKeyID: "secret"}, want: "static credentials"},
		{name: "API key", env: map[string]string{envBearerToken: "secret"}, want: "API-key"},
		{name: "user email", config: Config{Google: GoogleConfig{RoleARN: "role", Audience: "aud", ServiceAccount: "someone@example.com"}}, want: "service account must be"},
		{name: "path in account", config: Config{Google: GoogleConfig{RoleARN: "role", Audience: "aud", ServiceAccount: "a/b@p.iam.gserviceaccount.com"}}, want: "service account must be"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearEnvironment(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			cfg := tt.config
			if cfg == (Config{}) {
				cfg.Google = GoogleConfig{RoleARN: "role", Audience: "aud"}
			}
			_, err := cfg.LoadAWSConfig(t.Context())
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("LoadAWSConfig() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestGoogleConfigValidate(t *testing.T) {
	const account = "code-reviewer-bedrock@example-project.iam.gserviceaccount.com"
	tests := []struct {
		name           string
		roleARN        string
		audience       string
		serviceAccount string
		want           string // "" means valid
	}{
		{name: "no account", roleARN: "role", audience: "aud"},
		{name: "valid account", roleARN: "role", audience: "aud", serviceAccount: account},
		{name: "missing role", audience: "aud", serviceAccount: account, want: "role ARN and audience"},
		{name: "missing audience", roleARN: "role", serviceAccount: account, want: "role ARN and audience"},
		{name: "user domain", roleARN: "role", audience: "aud", serviceAccount: "x@gmail.com", want: "service account must be"},
		{name: "suffix after domain", roleARN: "role", audience: "aud", serviceAccount: "x@example.iam.gserviceaccount.com.evil", want: "service account must be"},
		{name: "uppercase", roleARN: "role", audience: "aud", serviceAccount: "Code-Reviewer@example-project.iam.gserviceaccount.com", want: "service account must be"},
		{name: "missing local part", roleARN: "role", audience: "aud", serviceAccount: "@example-project.iam.gserviceaccount.com", want: "service account must be"},
		{name: "leading whitespace", roleARN: "role", audience: "aud", serviceAccount: " " + account, want: "service account must be"},
		{name: "trailing whitespace", roleARN: "role", audience: "aud", serviceAccount: account + "\n", want: "service account must be"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := GoogleConfig{RoleARN: tt.roleARN, Audience: tt.audience, ServiceAccount: tt.serviceAccount}.Validate()
			if tt.want == "" {
				if err != nil {
					t.Fatalf("Validate(): got = %v, want = nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate(): got = %v, want error containing %q", err, tt.want)
			}
		})
	}
}

const googleTestRole = "arn:aws:iam::123456789012:role/BedrockInvoker"

func TestGoogleConfigFromEnv(t *testing.T) {
	clearEnvironment(t)
	t.Setenv(EnvRegion, "us-east-1")
	t.Setenv(EnvRoleARN, googleTestRole)
	t.Setenv(EnvGoogleAudience, "https://aws.example/skillup")
	cfg, err := ConfigFromEnv(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Google.RoleARN != googleTestRole || cfg.Google.Audience != "https://aws.example/skillup" {
		t.Fatalf("unexpected Google configuration: %#v", cfg.Google)
	}
	if err := (Config{Region: "us-east-1"}).ValidateCredentials(t.Context()); err == nil {
		t.Fatal("ambient audience must not implicitly select Google")
	}
}

func TestGoogleCredentialRefresh(t *testing.T) {
	clearEnvironment(t)
	var metadataCalls, stsCalls atomic.Int32
	var rejectMetadata, rejectSTS atomic.Bool
	audience := "https://aws.example/workload?name=a&b=c"
	metadataServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := metadataCalls.Add(1)
		if r.URL.Path != "/computeMetadata/v1/instance/service-accounts/default/identity" || r.URL.Query().Get("audience") != audience || r.URL.Query().Get("format") != "full" || r.Header.Get("Metadata-Flavor") != "Google" {
			t.Errorf("unexpected metadata request: %s", r.URL)
		}
		if rejectMetadata.Load() {
			http.Error(w, "sensitive-token", http.StatusForbidden)
			return
		}
		fmt.Fprintf(w, "identity-%d", n)
	}))
	t.Cleanup(metadataServer.Close)
	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(metadataServer.URL, "http://"))
	stsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := stsCalls.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		for k, want := range map[string]string{"Action": "AssumeRoleWithWebIdentity", "RoleArn": googleTestRole, "WebIdentityToken": fmt.Sprintf("identity-%d", metadataCalls.Load()), "DurationSeconds": "3600"} {
			if r.Form.Get(k) != want {
				t.Errorf("STS field %s mismatch", k)
			}
		}
		w.Header().Set("Content-Type", "application/xml")
		if rejectSTS.Load() {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `<ErrorResponse><Error><Code>InvalidIdentityToken</Code><Message>sensitive-token</Message></Error></ErrorResponse>`)
			return
		}
		expiration := time.Now().Add(time.Hour)
		if n == 1 {
			expiration = time.Now().Add(30 * time.Second)
		}
		fmt.Fprintf(w, `<AssumeRoleWithWebIdentityResponse><AssumeRoleWithWebIdentityResult><Credentials><AccessKeyId>key-%d</AccessKeyId><SecretAccessKey>secret</SecretAccessKey><SessionToken>session</SessionToken><Expiration>%s</Expiration></Credentials></AssumeRoleWithWebIdentityResult></AssumeRoleWithWebIdentityResponse>`, n, expiration.UTC().Format(time.RFC3339))
	}))
	t.Cleanup(stsServer.Close)
	t.Setenv("AWS_ENDPOINT_URL_STS", stsServer.URL)
	ctx, cancel := context.WithCancel(t.Context())
	cfg, err := (Config{Region: "us-east-1", Google: GoogleConfig{RoleARN: googleTestRole, Audience: audience}}).LoadAWSConfig(ctx)
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := cfg.Credentials.Retrieve(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if credentials.AccessKeyID != "key-2" || metadataCalls.Load() != 2 || stsCalls.Load() != 2 {
		t.Fatal("expired credentials did not refresh with a fresh Google token after startup context ended")
	}
	if _, err := cfg.Credentials.Retrieve(t.Context()); err != nil {
		t.Fatal(err)
	}
	if stsCalls.Load() != 2 {
		t.Fatal("valid credentials were not cached")
	}
	cache, ok := cfg.Credentials.(*aws.CredentialsCache)
	if !ok {
		t.Fatalf("credential provider: got = %T, want *aws.CredentialsCache", cfg.Credentials)
	}
	for _, failure := range []struct {
		name string
		flag *atomic.Bool
	}{{"metadata", &rejectMetadata}, {"STS", &rejectSTS}} {
		t.Run(failure.name, func(t *testing.T) {
			cache.Invalidate()
			failure.flag.Store(true)
			_, err := cache.Retrieve(t.Context())
			if err == nil || strings.Contains(err.Error(), "sensitive-token") {
				t.Fatalf("credential error: got = %v, want sanitized failure", err)
			}
			failure.flag.Store(false)
			if _, err := cache.Retrieve(t.Context()); err != nil {
				t.Fatalf("failure was latched: %v", err)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestGoogleFIPSEndpoint checks which STS host the ID token is exchanged at,
// and that the choice does not reach clients built from the loaded config.
func TestGoogleFIPSEndpoint(t *testing.T) {
	for _, tt := range []struct {
		name string
		fips bool
		want string
	}{
		{name: "default", want: "sts.us-east-2.amazonaws.com"},
		{name: "FIPS", fips: true, want: "sts-fips.us-east-2.amazonaws.com"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clearEnvironment(t)
			t.Setenv("AWS_USE_FIPS_ENDPOINT", "")
			t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "config"))
			metadataServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, "identity")
			}))
			t.Cleanup(metadataServer.Close)
			t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(metadataServer.URL, "http://"))
			var hosts []string
			previous := stsOptions
			stsOptions = []func(*sts.Options){func(o *sts.Options) {
				o.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					hosts = append(hosts, r.URL.Host)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/xml"}},
						Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`<AssumeRoleWithWebIdentityResponse><AssumeRoleWithWebIdentityResult><Credentials><AccessKeyId>key</AccessKeyId><SecretAccessKey>secret</SecretAccessKey><SessionToken>session</SessionToken><Expiration>%s</Expiration></Credentials></AssumeRoleWithWebIdentityResult></AssumeRoleWithWebIdentityResponse>`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339)))),
						Request:    r,
					}, nil
				})}
			}}
			t.Cleanup(func() { stsOptions = previous })

			cfg, err := (Config{Region: "us-east-2", Google: GoogleConfig{RoleARN: googleTestRole, Audience: "aud", FIPSEndpoint: tt.fips}}).LoadAWSConfig(t.Context())
			if err != nil {
				t.Fatalf("LoadAWSConfig(): got error %v, want nil", err)
			}
			if diff := cmp.Diff([]string{tt.want}, hosts); diff != "" {
				t.Errorf("STS hosts called (-want +got):\n%s", diff)
			}
			if got := sts.NewFromConfig(cfg).Options().EndpointOptions.UseFIPSEndpoint; got == aws.FIPSEndpointStateEnabled {
				t.Errorf("FIPS endpoint state of a client built from the config: got = %v, want not enabled", got)
			}
		})
	}
}

func TestGoogleRejectsInvalidMetadata(t *testing.T) {
	for _, kind := range []string{"empty", "oversized", "redirect", "cancelled"} {
		t.Run(kind, func(t *testing.T) {
			clearEnvironment(t)
			var metadataCalls atomic.Int32
			var downstreamCalls atomic.Int32
			downstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { downstreamCalls.Add(1) }))
			t.Cleanup(downstream.Close)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				metadataCalls.Add(1)
				switch kind {
				case "oversized":
					fmt.Fprint(w, strings.Repeat("x", (64<<10)+1))
				case "redirect":
					http.Redirect(w, r, downstream.URL, http.StatusFound)
				}
			}))
			t.Cleanup(server.Close)
			t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(server.URL, "http://"))
			t.Setenv("AWS_ENDPOINT_URL_STS", downstream.URL)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if kind == "cancelled" {
				cancel()
			}
			_, err := (Config{Region: "us-east-1", Google: GoogleConfig{RoleARN: googleTestRole, Audience: "aud"}}).LoadAWSConfig(ctx)
			if err == nil {
				t.Fatal("invalid metadata accepted")
			}
			if kind == "cancelled" && !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation lost: %v", err)
			}
			if kind == "cancelled" && metadataCalls.Load() != 0 {
				t.Fatal("cancelled construction requested a metadata token")
			}
			if downstreamCalls.Load() != 0 {
				t.Fatal("invalid metadata reached redirect target or STS")
			}
		})
	}
}

// writeADC points Application Default Credentials at a fake authorized_user
// file whose refresh token is exchanged at tokenURL.
func writeADC(t *testing.T, tokenURL string) {
	t.Helper()
	credentials, err := json.Marshal(map[string]string{
		"type": "authorized_user", "client_id": "client", "client_secret": "secret",
		"refresh_token": "refresh", "token_uri": tokenURL,
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "adc.json")
	if err := os.WriteFile(path, credentials, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", path)
}

const metadataTokenPath = "/computeMetadata/v1/instance/service-accounts/default/token"

func TestGoogleServiceAccountIDToken(t *testing.T) {
	const account = "code-reviewer-bedrock@example-project.iam.gserviceaccount.com"
	audience := "https://aws.example/workload?name=a&b=c"
	tests := []struct {
		name           string
		serviceAccount string
		// adc writes an ADC file that must never authorize the call.
		adc          bool
		wantToken    string
		wantIdentity int32
		wantIAM      int32
	}{
		{name: "metadata server", wantToken: "metadata-identity", wantIdentity: 2},
		{name: "service account", serviceAccount: account, wantToken: "service-account-identity", wantIAM: 2},
		{name: "service account ignores ADC", serviceAccount: account, adc: true, wantToken: "service-account-identity", wantIAM: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearEnvironment(t)
			// Services such as github-bots wrap the default transport with metrics.
			previousTransport := http.DefaultTransport
			http.DefaultTransport = httpmetrics.WrapTransport(previousTransport)
			t.Cleanup(func() { http.DefaultTransport = previousTransport })
			// The SDK's debug logs go to stderr and must never carry a token.
			t.Setenv("GOOGLE_SDK_GO_LOGGING_LEVEL", "debug")
			stderr, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
			if err != nil {
				t.Fatal(err)
			}
			previousStderr := os.Stderr
			os.Stderr = stderr
			t.Cleanup(func() {
				os.Stderr = previousStderr
				// An open file keeps t.TempDir from removing it on Windows.
				if err := stderr.Close(); err != nil {
					t.Errorf("closing stderr capture: %v", err)
				}
			})

			var identityCalls, tokenCalls, iamCalls, adcCalls atomic.Int32
			var rejectIAM atomic.Bool
			metadataServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Metadata-Flavor") != "Google" {
					t.Errorf("metadata request without Metadata-Flavor: %s", r.URL)
				}
				if r.URL.Path == metadataTokenPath {
					n := tokenCalls.Add(1)
					if r.URL.Query().Get("scopes") != iamcredentials.CloudPlatformScope {
						t.Errorf("unexpected metadata token scopes: %s", r.URL)
					}
					// Expires inside the refresh window, so every IAM call needs a new token.
					fmt.Fprintf(w, `{"access_token":"metadata-access-%d","token_type":"Bearer","expires_in":30}`, n)
					return
				}
				identityCalls.Add(1)
				if r.URL.Path != "/computeMetadata/v1/instance/service-accounts/default/identity" || r.URL.Query().Get("audience") != audience || r.URL.Query().Get("format") != "full" {
					t.Errorf("unexpected metadata request: %s", r.URL)
				}
				fmt.Fprint(w, "metadata-identity")
			}))
			t.Cleanup(metadataServer.Close)
			t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(metadataServer.URL, "http://"))
			if tt.adc {
				adcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					adcCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"access_token":"adc-access","token_type":"Bearer","expires_in":3600}`)
				}))
				t.Cleanup(adcServer.Close)
				writeADC(t, adcServer.URL)
			}
			// Mirrors iamcredentials.projects.serviceAccounts.generateIdToken.
			iamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				iamCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				if r.Method != http.MethodPost || r.URL.Path != "/v1/projects/-/serviceAccounts/"+account+":generateIdToken" {
					t.Errorf("unexpected IAM Credentials request: %s %s", r.Method, r.URL.Path)
				}
				if got, want := r.Header.Get("Authorization"), fmt.Sprintf("Bearer metadata-access-%d", tokenCalls.Load()); got != want {
					t.Errorf("Authorization: got = %q, want = %q", got, want)
				}
				var got iamcredentials.GenerateIdTokenRequest
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Error(err)
				}
				if diff := cmp.Diff(iamcredentials.GenerateIdTokenRequest{Audience: audience, IncludeEmail: true}, got); diff != "" {
					t.Errorf("generateIdToken body (-want +got):\n%s", diff)
				}
				if rejectIAM.Load() {
					w.WriteHeader(http.StatusForbidden)
					fmt.Fprint(w, `{"error":{"code":403,"message":"sensitive-token","status":"PERMISSION_DENIED"}}`)
					return
				}
				fmt.Fprint(w, `{"token":"service-account-identity"}`)
			}))
			t.Cleanup(iamServer.Close)
			previous := iamCredentialsOptions
			iamCredentialsOptions = []option.ClientOption{option.WithEndpoint(iamServer.URL + "/")}
			t.Cleanup(func() { iamCredentialsOptions = previous })
			var stsCalls atomic.Int32
			stsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				stsCalls.Add(1)
				if err := r.ParseForm(); err != nil {
					t.Error(err)
				}
				if got := r.Form.Get("WebIdentityToken"); got != tt.wantToken {
					t.Errorf("WebIdentityToken: got = %q, want = %q", got, tt.wantToken)
				}
				w.Header().Set("Content-Type", "application/xml")
				fmt.Fprintf(w, `<AssumeRoleWithWebIdentityResponse><AssumeRoleWithWebIdentityResult><Credentials><AccessKeyId>key</AccessKeyId><SecretAccessKey>secret</SecretAccessKey><SessionToken>session</SessionToken><Expiration>%s</Expiration></Credentials></AssumeRoleWithWebIdentityResult></AssumeRoleWithWebIdentityResponse>`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
			}))
			t.Cleanup(stsServer.Close)
			t.Setenv("AWS_ENDPOINT_URL_STS", stsServer.URL)

			ctx, cancel := context.WithCancel(t.Context())
			cfg, err := (Config{Region: "us-east-1", Google: GoogleConfig{RoleARN: googleTestRole, Audience: audience, ServiceAccount: tt.serviceAccount}}).LoadAWSConfig(ctx)
			cancel()
			if err != nil {
				t.Fatal(err)
			}
			cache, ok := cfg.Credentials.(*aws.CredentialsCache)
			if !ok {
				t.Fatalf("credential provider: got = %T, want *aws.CredentialsCache", cfg.Credentials)
			}
			// Refresh after the construction context ends; the access token must refresh too.
			cache.Invalidate()
			if _, err := cache.Retrieve(t.Context()); err != nil {
				t.Fatal(err)
			}
			if identityCalls.Load() != tt.wantIdentity || iamCalls.Load() != tt.wantIAM || tokenCalls.Load() != tt.wantIAM || stsCalls.Load() != 2 {
				t.Fatalf("calls: identity = %d, IAM = %d, access token = %d, STS = %d; want %d, %d, %d, 2",
					identityCalls.Load(), iamCalls.Load(), tokenCalls.Load(), stsCalls.Load(), tt.wantIdentity, tt.wantIAM, tt.wantIAM)
			}
			if adcCalls.Load() != 0 {
				t.Fatalf("ADC token endpoint called %d times; only the metadata server may authorize", adcCalls.Load())
			}
			if tt.serviceAccount != "" {
				cache.Invalidate()
				rejectIAM.Store(true)
				_, err = cache.Retrieve(t.Context())
				if err == nil || strings.Contains(err.Error(), "sensitive-token") || !strings.Contains(err.Error(), "HTTP 403") {
					t.Fatalf("credential error: got = %v, want sanitized HTTP 403", err)
				}
				if stsCalls.Load() != 2 {
					t.Fatal("failed ID token reached STS")
				}
			}
			logs, err := os.ReadFile(stderr.Name())
			if err != nil {
				t.Fatal(err)
			}
			for _, secret := range []string{tt.wantToken, "metadata-access", "adc-access", "sensitive-token"} {
				if strings.Contains(string(logs), secret) {
					t.Errorf("stderr contains %q:\n%s", secret, logs)
				}
			}
		})
	}
}

func TestGoogleServiceAccountAccessTokenIsBounded(t *testing.T) {
	clearEnvironment(t)
	release := make(chan struct{})
	var iamCalls atomic.Int32
	metadataServer := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(metadataServer.Close)
	t.Cleanup(func() { close(release) })
	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(metadataServer.URL, "http://"))
	iamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		iamCalls.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(iamServer.Close)
	previous := iamCredentialsOptions
	iamCredentialsOptions = []option.ClientOption{option.WithEndpoint(iamServer.URL + "/")}
	t.Cleanup(func() { iamCredentialsOptions = previous })
	cfg, err := (Config{Region: "us-east-1", Google: GoogleConfig{
		RoleARN: googleTestRole, Audience: "aud", ServiceAccount: "code-reviewer-bedrock@example-project.iam.gserviceaccount.com",
	}}).loadGoogleConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := cfg.Credentials.Retrieve(t.Context())
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("stalled access token request produced credentials")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("stalled metadata access token request was not bounded")
	}
	if iamCalls.Load() != 0 {
		t.Fatal("IAM Credentials was called without an access token")
	}
}

// TestGoogleSTSErrorSaysWhy checks that a failed exchange names STS's error code
// or the host that did not answer, and never what STS echoed.
func TestGoogleSTSErrorSaysWhy(t *testing.T) {
	const failed = "exchanging Google workload identity with AWS STS failed"
	for _, tc := range []struct {
		name, code string
		status     int
		want       string
	}{
		{name: "refused trust policy", code: "AccessDenied", status: http.StatusForbidden, want: failed + ": AssumeRoleWithWebIdentity returned AccessDenied (HTTP 403)"},
		{name: "token in the code", code: "eyJhbGciOiJSUzI1NiJ9.sensitive-token", status: http.StatusBadRequest, want: failed + ": AssumeRoleWithWebIdentity returned an unrecognized error (HTTP 400)"},
		{name: "unreachable", want: failed + ": could not reach "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearEnvironment(t)
			metadataServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, "sensitive-token")
			}))
			t.Cleanup(metadataServer.Close)
			t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(metadataServer.URL, "http://"))
			stsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(tc.status)
				fmt.Fprintf(w, "<ErrorResponse><Error><Code>%s</Code><Message>sensitive-token</Message></Error></ErrorResponse>", tc.code)
			}))
			t.Cleanup(stsServer.Close)
			want := tc.want
			if tc.status == 0 {
				stsServer.Close()
				want += strings.TrimPrefix(stsServer.URL, "http://")
			}
			t.Setenv("AWS_ENDPOINT_URL_STS", stsServer.URL)
			t.Setenv("AWS_MAX_ATTEMPTS", "1")
			cfg, err := (Config{Region: "us-east-1", Google: GoogleConfig{RoleARN: googleTestRole, Audience: "audience"}}).LoadAWSConfig(t.Context())
			if err == nil {
				_, err = cfg.Credentials.Retrieve(t.Context())
			}
			// The credentials cache adds its own prefix.
			if err == nil || !strings.HasSuffix(err.Error(), want) || strings.Contains(err.Error(), "sensitive-token") {
				t.Errorf("error: got = %v, wanted a suffix of %q and no token", err, want)
			}
		})
	}
}
