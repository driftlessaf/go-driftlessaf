/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package googleexecutor

import (
	"cmp"
	"slices"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"google.golang.org/genai"
)

func TestWithAttribution(t *testing.T) {
	t.Parallel()

	want := agenttrace.Attribution{
		ProviderName: "test.provider",
		System:       "test.system",
		LogicalModel: "test-model",
		Protocol:     "test-protocol",
		Serving:      agenttrace.ServingContext{Location: "global", ServiceTier: "flex", InferenceMode: "flex"},
	}
	e := &executor[*testBindable, *testResponse]{}
	if err := WithAttribution[*testBindable, *testResponse](want)(e); err != nil {
		t.Fatalf("WithAttribution: %v", err)
	}
	if e.attribution != want {
		t.Errorf("attribution = %#v, want %#v", e.attribution, want)
	}
	if got, want := e.servingAttribution(false).Serving, (agenttrace.ServingContext{Location: "global"}); got != want {
		t.Errorf("serving context before response = %+v, want %+v", got, want)
	}

	invalid := want
	invalid.Protocol = ""
	if err := WithAttribution[*testBindable, *testResponse](invalid)(e); err == nil {
		t.Fatal("WithAttribution accepted an empty protocol")
	}
}

func TestWithMaxTurns(t *testing.T) {
	t.Parallel()

	prompt, err := promptbuilder.NewPrompt("test prompt")
	if err != nil {
		t.Fatalf("NewPrompt() error = %v", err)
	}

	tests := []struct {
		name    string
		turns   int
		wantErr bool
	}{
		{name: "valid turns", turns: 10, wantErr: false},
		{name: "one turn", turns: 1, wantErr: false},
		{name: "large turns", turns: 100, wantErr: false},
		{name: "zero turns", turns: 0, wantErr: true},
		{name: "negative turns", turns: -1, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := New[*testBindable, *testResponse](
				nil, // client not needed for option validation
				prompt,
				WithMaxTurns[*testBindable, *testResponse](tt.turns),
			)

			if (err != nil) != tt.wantErr {
				t.Errorf("WithMaxTurns(%d) error = %v, wantErr %v", tt.turns, err, tt.wantErr)
			}
		})
	}
}

func TestDefaultMaxTurns(t *testing.T) {
	t.Parallel()

	if DefaultMaxTurns <= 0 {
		t.Errorf("DefaultMaxTurns = %d, want > 0", DefaultMaxTurns)
	}
}

func TestMaxTurnsApplied(t *testing.T) {
	t.Parallel()

	prompt, err := promptbuilder.NewPrompt("test prompt")
	if err != nil {
		t.Fatalf("NewPrompt() error = %v", err)
	}

	// Without option: should get default
	exec, err := New[*testBindable, *testResponse](nil, prompt)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	e := exec.(*executor[*testBindable, *testResponse])
	if e.maxTurns != DefaultMaxTurns {
		t.Errorf("default maxTurns = %d, want %d", e.maxTurns, DefaultMaxTurns)
	}
	if got, want := e.attribution.ProviderName, "gcp.vertex_ai"; got != want {
		t.Errorf("default attribution provider: got = %q, want = %q", got, want)
	}
	if got, want := e.attribution.System, agenttrace.SystemGoogleVertex; got != want {
		t.Errorf("default attribution system: got = %q, want = %q", got, want)
	}

	// With option: should override
	exec2, err := New[*testBindable, *testResponse](nil, prompt,
		WithMaxTurns[*testBindable, *testResponse](25),
	)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	e2 := exec2.(*executor[*testBindable, *testResponse])
	if e2.maxTurns != 25 {
		t.Errorf("custom maxTurns = %d, want 25", e2.maxTurns)
	}
}

func TestCacheControlDefault(t *testing.T) {
	t.Parallel()

	prompt, err := promptbuilder.NewPrompt("test prompt")
	if err != nil {
		t.Fatalf("NewPrompt() error = %v", err)
	}

	// Default: cacheControl should be true (enabled by default)
	exec, err := New[*testBindable, *testResponse](nil, prompt)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	e := exec.(*executor[*testBindable, *testResponse])
	if !e.cacheControl {
		t.Error("default cacheControl = false, want true (context caching should be on by default)")
	}
	if e.cacheTTL != 30*time.Minute {
		t.Errorf("default cacheTTL = %v, want 30m", e.cacheTTL)
	}

	// WithoutCacheControl: should disable
	exec2, err := New[*testBindable, *testResponse](nil, prompt,
		WithoutCacheControl[*testBindable, *testResponse](),
	)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	e2 := exec2.(*executor[*testBindable, *testResponse])
	if e2.cacheControl {
		t.Error("WithoutCacheControl() cacheControl = true, want false")
	}
}

func TestWithUserPromptSuffix(t *testing.T) {
	t.Parallel()

	prompt, err := promptbuilder.NewPrompt("test prompt")
	if err != nil {
		t.Fatalf("NewPrompt() error = %v", err)
	}
	suffix, err := promptbuilder.NewPrompt("lens suffix body")
	if err != nil {
		t.Fatalf("NewPrompt(suffix) error = %v", err)
	}

	// Nil suffix: option must fail at construction.
	if _, err := New[*testBindable, *testResponse](nil, prompt,
		WithUserPromptSuffix[*testBindable, *testResponse](nil),
	); err == nil {
		t.Error("New(WithUserPromptSuffix(nil)): got = nil, want error")
	}

	// Valid suffix: stored on the executor for concatenation at Execute time.
	exec, err := New[*testBindable, *testResponse](nil, prompt,
		WithUserPromptSuffix[*testBindable, *testResponse](suffix),
	)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	e := exec.(*executor[*testBindable, *testResponse])
	if got, want := e.userPromptSuffix, suffix; got != want {
		t.Errorf("userPromptSuffix: got = %p, want = %p", got, want)
	}

	// Default: no suffix.
	execDefault, err := New[*testBindable, *testResponse](nil, prompt)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if got := execDefault.(*executor[*testBindable, *testResponse]).userPromptSuffix; got != nil {
		t.Errorf("default userPromptSuffix: got = %p, want = nil", got)
	}
}

func TestWithCacheTTL(t *testing.T) {
	t.Parallel()

	prompt, err := promptbuilder.NewPrompt("test prompt")
	if err != nil {
		t.Fatalf("NewPrompt() error = %v", err)
	}

	tests := []struct {
		name    string
		ttl     time.Duration
		wantErr bool
	}{
		{name: "valid 1 hour", ttl: time.Hour, wantErr: false},
		{name: "valid 5 minutes", ttl: 5 * time.Minute, wantErr: false},
		{name: "valid 1 minute", ttl: time.Minute, wantErr: false},
		{name: "valid 61 seconds", ttl: 61 * time.Second, wantErr: false},
		{name: "fractional seconds", ttl: 60*time.Second + 500*time.Millisecond, wantErr: true},
		{name: "subsecond remainder", ttl: time.Minute + time.Nanosecond, wantErr: true},
		{name: "too short 30s", ttl: 30 * time.Second, wantErr: true},
		{name: "zero", ttl: 0, wantErr: true},
		{name: "negative", ttl: -time.Minute, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := New[*testBindable, *testResponse](nil, prompt,
				WithCacheTTL[*testBindable, *testResponse](tt.ttl),
			)
			if (err != nil) != tt.wantErr {
				t.Errorf("WithCacheTTL(%v) error = %v, wantErr %v", tt.ttl, err, tt.wantErr)
			}
			if err == nil {
				exec := got.(*executor[*testBindable, *testResponse])
				if seconds := exec.servingAttribution(false).Serving.CacheTTLSeconds; seconds != nil {
					t.Errorf("uncached turn TTL: got = %v, want = nil", seconds)
				}
				seconds := exec.servingAttribution(true).Serving.CacheTTLSeconds
				if seconds == nil || *seconds != int64(tt.ttl/time.Second) {
					t.Errorf("recorded cache TTL seconds: got = %v, want = %d", seconds, int64(tt.ttl/time.Second))
				}
				if seconds := exec.attribution.Serving.CacheTTLSeconds; seconds != nil {
					t.Errorf("executor attribution TTL: got = %v, want = nil", seconds)
				}
			}
		})
	}
	withoutCache, err := New[*testBindable, *testResponse](nil, prompt,
		WithoutCacheControl[*testBindable, *testResponse](),
	)
	if err != nil {
		t.Fatal(err)
	}
	if got := withoutCache.(*executor[*testBindable, *testResponse]).servingAttribution(true).Serving.CacheTTLSeconds; got != nil {
		t.Errorf("disabled cache TTL: got = %v, want = nil", got)
	}
}

func TestToolDeclarationsSorted(t *testing.T) {
	t.Parallel()

	// Build declarations from a map (non-deterministic order)
	tools := map[string]string{
		"zebra":  "zebra tool",
		"alpha":  "alpha tool",
		"middle": "middle tool",
		"beta":   "beta tool",
	}

	// Run multiple times to verify sorting overcomes map randomness
	for range 10 {
		defs := make([]*genai.FunctionDeclaration, 0, len(tools))
		for name, desc := range tools {
			defs = append(defs, &genai.FunctionDeclaration{
				Name:        name,
				Description: desc,
			})
		}

		// Apply the same sort the executor uses
		slices.SortFunc(defs, func(a, b *genai.FunctionDeclaration) int {
			return cmp.Compare(a.Name, b.Name)
		})

		expected := []string{"alpha", "beta", "middle", "zebra"}
		for i, def := range defs {
			if def.Name != expected[i] {
				t.Errorf("tool[%d] = %q, want %q", i, def.Name, expected[i])
			}
		}
	}
}

// testBindable implements promptbuilder.Bindable for testing.
type testBindable struct{}

func (t *testBindable) Bind(p *promptbuilder.Prompt) (*promptbuilder.Prompt, error) {
	return p, nil
}

// testResponse is a simple response type for testing.
type testResponse struct {
	Result string `json:"result"`
}

func TestWithAppendedSystemInstructions(t *testing.T) {
	t.Parallel()

	frame := promptbuilder.MustNewPrompt("caller frame")
	contract := promptbuilder.MustNewPrompt("closing contract")
	tests := []struct {
		name string
		opts []Option[*testBindable, *testResponse]
		want string
	}{{
		name: "alone sets the system instructions",
		opts: []Option[*testBindable, *testResponse]{
			WithAppendedSystemInstructions[*testBindable, *testResponse](contract),
		},
		want: "closing contract",
	}, {
		name: "after WithSystemInstructions composes after them",
		opts: []Option[*testBindable, *testResponse]{
			WithSystemInstructions[*testBindable, *testResponse](frame),
			WithAppendedSystemInstructions[*testBindable, *testResponse](contract),
		},
		want: "caller frame\n\nclosing contract",
	}, {
		name: "a later WithSystemInstructions still replaces",
		opts: []Option[*testBindable, *testResponse]{
			WithAppendedSystemInstructions[*testBindable, *testResponse](contract),
			WithSystemInstructions[*testBindable, *testResponse](frame),
		},
		want: "caller frame",
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// New joins the appended prompts, so build through it.
			i, err := New(nil, promptbuilder.MustNewPrompt("go"), tt.opts...)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			e := i.(*executor[*testBindable, *testResponse])
			got, err := e.systemInstructions.Build()
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			if got != tt.want {
				t.Errorf("system instructions: got = %q, want = %q", got, tt.want)
			}
			for want, p := range map[string]*promptbuilder.Prompt{"caller frame": frame, "closing contract": contract} {
				if got, err := p.Build(); err != nil || got != want {
					t.Errorf("input prompt after composing: got = %q (err %v), want = %q", got, err, want)
				}
			}
		})
	}

	if err := WithAppendedSystemInstructions[*testBindable, *testResponse](nil)(&executor[*testBindable, *testResponse]{}); err == nil {
		t.Error("WithAppendedSystemInstructions(nil): got = nil, want error")
	}
}
