/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package chatcompletionexecutor_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/executor/openai/chatcompletionexecutor"
	"chainguard.dev/driftlessaf/agents/model"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/submitresult"
	"github.com/chainguard-dev/clog"
	"github.com/google/go-cmp/cmp"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
)

type sysOption = chatcompletionexecutor.Option[errCapRequest, errCapResponse]

// configuredModel and otherModel are two GPT logical models.
const (
	configuredModel = "gpt-5.6-sol"
	otherModel      = "gpt-5.5"
)

// notesByModel is a base with one fixed line and the notes slot, whose
// default is "default notes", and one overlay per selector, whose text names
// the selector.
func notesByModel(t *testing.T, sels ...promptbuilder.Selector) *promptbuilder.ByModel {
	t.Helper()
	overlays := make([]promptbuilder.Overlay, 0, len(sels))
	for _, sel := range sels {
		overlays = append(overlays, overlayFor(sel))
	}
	b, err := promptbuilder.NewByModel(
		promptbuilder.MustNewPrompt("Fixed rules.\n{{notes}}"),
		[]promptbuilder.Slot{promptbuilder.NewSlot("notes", "default notes")},
		overlays...,
	)
	if err != nil {
		t.Fatalf("NewByModel: %v", err)
	}
	return b
}

// overlayFor is the notes overlay whose text names sel. NewOverlay takes only
// literals, so each selector a test uses is listed here.
func overlayFor(sel promptbuilder.Selector) promptbuilder.Overlay {
	switch sel {
	case promptbuilder.ModelID(configuredModel):
		return promptbuilder.NewOverlay("notes", sel, "notes for "+configuredModel)
	case promptbuilder.Backend(model.BackendOpenAICompat):
		return promptbuilder.NewOverlay("notes", sel, "notes for openai-compat")
	}
	panic("overlayFor: no overlay text for " + sel.String())
}

// attributedTo is a valid attribution for logicalModel.
func attributedTo(logicalModel string) sysOption {
	return chatcompletionexecutor.WithAttribution[errCapRequest, errCapResponse](agenttrace.Attribution{
		ProviderName: "openai",
		System:       "openai",
		LogicalModel: logicalModel,
		Protocol:     "openai-chat-completions",
	})
}

// countingResolver counts calls to Resolve and answers each from the
// Resolver it wraps.
type countingResolver struct {
	promptbuilder.Resolver
	calls atomic.Int32
}

func (c *countingResolver) Resolve(logicalModel string) (*promptbuilder.Prompt, promptbuilder.Variant, error) {
	c.calls.Add(1)
	return c.Resolver.Resolve(logicalModel)
}

// failingResolver fails to resolve every model.
type failingResolver struct{}

func (failingResolver) Resolve(string) (*promptbuilder.Prompt, promptbuilder.Variant, error) {
	return nil, "", errors.New("synthetic resolve failure")
}

// nilResolver resolves every model to no prompt and no error.
type nilResolver struct{}

func (nilResolver) Resolve(string) (*promptbuilder.Prompt, promptbuilder.Variant, error) {
	return nil, "", nil
}

// submittingServer answers every request with an accepted submission and
// returns the request bodies it has seen.
func submittingServer(t *testing.T) (*httptest.Server, func() [][]byte) {
	t.Helper()
	var mu sync.Mutex
	var bodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, submitCompletionJSON(t, "chatcmpl-1", "call_s1", "done"))
	}))
	t.Cleanup(srv.Close)
	return srv, func() [][]byte {
		mu.Lock()
		defer mu.Unlock()
		return bodies
	}
}

// newSystemExecutor builds an executor against srv with opts after the
// defaults every test here shares.
func newSystemExecutor(t *testing.T, srv *httptest.Server, opts ...sysOption) (chatcompletionexecutor.Interface[errCapRequest, errCapResponse], error) {
	t.Helper()
	client := openai.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))
	return chatcompletionexecutor.New[errCapRequest, errCapResponse](client, promptbuilder.MustNewPrompt("go"),
		append([]sysOption{
			chatcompletionexecutor.WithSubmitResultProvider[errCapRequest, errCapResponse](submitresult.OpenAIToolForResponse[errCapResponse]),
			chatcompletionexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
		}, opts...)...)
}

// systemMessages returns the content of each system message in a request
// body.
func systemMessages(t *testing.T, body []byte) []string {
	t.Helper()
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("decoding a request: %v", err)
	}
	var system []string
	for _, m := range req.Messages {
		if m.Role == "system" {
			system = append(system, m.Content)
		}
	}
	return system
}

// startVariant returns the variant field of the one start-of-run log line in
// logs.
func startVariant(t *testing.T, logs *bytes.Buffer) any {
	t.Helper()
	var starts []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decoding log line %q: %v", line, err)
		}
		if rec["msg"] == "Starting OpenAI-compatible agent execution" {
			starts = append(starts, rec)
		}
	}
	if len(starts) != 1 {
		t.Fatalf("start-of-run log lines: got = %d, want = 1", len(starts))
	}
	return starts[0]["variant"]
}

// TestSystemInstructionsResolveForTheLogicalModel pins that a ByModel's
// overlay reaches only the logical model it names, that New resolves against
// the logical model rather than the provider model, and that with no
// attribution every slot gets its default.
func TestSystemInstructionsResolveForTheLogicalModel(t *testing.T) {
	t.Parallel()
	notes := notesByModel(t, promptbuilder.ModelID(configuredModel))
	// Both overlays would match configuredModel if it were the logical model.
	everyGPT := notesByModel(t, promptbuilder.ModelID(configuredModel), promptbuilder.Backend(model.BackendOpenAICompat))
	for _, tc := range []struct {
		name        string
		opts        []sysOption
		want        []string
		wantVariant string
	}{{
		name: "the model the overlay names gets the overlay",
		opts: []sysOption{
			chatcompletionexecutor.WithModel[errCapRequest, errCapResponse]("opaque-provider-deployment"),
			// Before WithAttribution: New resolves after every option has run.
			chatcompletionexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notes),
			attributedTo(configuredModel),
		},
		want:        []string{"Fixed rules.\nnotes for " + configuredModel},
		wantVariant: "notes=" + promptbuilder.ModelID(configuredModel).String(),
	}, {
		name: "another model gets the slot default",
		opts: []sysOption{
			attributedTo(otherModel),
			chatcompletionexecutor.WithSystemInstructions[errCapRequest, errCapResponse](notes),
		},
		want:        []string{"Fixed rules.\ndefault notes"},
		wantVariant: "notes=default",
	}, {
		name: "no attribution resolves the empty logical model to every default",
		opts: []sysOption{
			chatcompletionexecutor.WithModel[errCapRequest, errCapResponse](configuredModel),
			chatcompletionexecutor.WithSystemInstructions[errCapRequest, errCapResponse](everyGPT),
		},
		want:        []string{"Fixed rules.\ndefault notes"},
		wantVariant: "notes=default",
	}, {
		name: "a plain prompt sends its own bytes",
		opts: []sysOption{
			attributedTo(configuredModel),
			chatcompletionexecutor.WithSystemInstructions[errCapRequest, errCapResponse](promptbuilder.MustNewPrompt("Plain rules.")),
		},
		want: []string{"Plain rules."},
	}, {
		name: "no system instructions sends no system message",
		opts: []sysOption{attributedTo(configuredModel)},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv, requests := submittingServer(t)
			exec, err := newSystemExecutor(t, srv, tc.opts...)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			var logs bytes.Buffer
			ctx := clog.WithLogger(t.Context(), clog.New(slog.NewJSONHandler(&logs, nil)))
			if _, err := exec.Execute(ctx, errCapRequest{}, nil); err != nil {
				t.Fatalf("Execute: %v", err)
			}

			bodies := requests()
			if len(bodies) != 1 {
				t.Fatalf("requests: got = %d, want = 1", len(bodies))
			}
			if diff := cmp.Diff(tc.want, systemMessages(t, bodies[0])); diff != "" {
				t.Errorf("system messages (-want, +got):\n%s", diff)
			}
			if got := startVariant(t, &logs); got != tc.wantVariant {
				t.Errorf("start line variant: got = %v, want = %q", got, tc.wantVariant)
			}
		})
	}
}

// TestSystemInstructionsResolvedOnce pins that New resolves the system
// instructions and Execute does not: two runs send the prompt New resolved,
// and Resolve runs once.
func TestSystemInstructionsResolvedOnce(t *testing.T) {
	t.Parallel()
	srv, requests := submittingServer(t)
	resolver := &countingResolver{Resolver: notesByModel(t, promptbuilder.ModelID(configuredModel))}
	exec, err := newSystemExecutor(t, srv,
		attributedTo(configuredModel),
		chatcompletionexecutor.WithSystemInstructions[errCapRequest, errCapResponse](resolver),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for i := range 2 {
		if _, err := exec.Execute(t.Context(), errCapRequest{}, nil); err != nil {
			t.Fatalf("Execute %d: %v", i+1, err)
		}
	}

	if got := resolver.calls.Load(); got != 1 {
		t.Errorf("Resolve calls: got = %d, want = 1", got)
	}
	bodies := requests()
	if len(bodies) != 2 {
		t.Fatalf("requests: got = %d, want = 2", len(bodies))
	}
	want := []string{"Fixed rules.\nnotes for " + configuredModel}
	for i, body := range bodies {
		if diff := cmp.Diff(want, systemMessages(t, body)); diff != "" {
			t.Errorf("request %d system messages (-want, +got):\n%s", i+1, diff)
		}
	}
}

// TestSystemInstructionsNewErrors pins the errors New returns for system
// instructions: a nil *Prompt is still rejected, and a failed resolution
// names the logical model.
func TestSystemInstructionsNewErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		instructions promptbuilder.Resolver
		wantErr      string
	}{{
		name:         "a nil *Prompt",
		instructions: (*promptbuilder.Prompt)(nil),
		wantErr:      "system instructions prompt cannot be nil",
	}, {
		name:    "a nil Resolver",
		wantErr: "system instructions prompt cannot be nil",
	}, {
		name:         "a failed resolution",
		instructions: failingResolver{},
		wantErr:      `resolving system instructions for model "` + configuredModel + `": synthetic resolve failure`,
	}, {
		name:         "a resolver that returns no prompt",
		instructions: nilResolver{},
		wantErr:      `resolving system instructions for model "` + configuredModel + `": the resolver returned no prompt`,
	}, {
		name:         "a ByModel not built with NewByModel",
		instructions: &promptbuilder.ByModel{},
		wantErr:      `resolving system instructions for model "` + configuredModel + `"`,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv, _ := submittingServer(t)
			_, err := newSystemExecutor(t, srv,
				attributedTo(configuredModel),
				chatcompletionexecutor.WithSystemInstructions[errCapRequest, errCapResponse](tc.instructions),
			)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("New error: got = %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}
