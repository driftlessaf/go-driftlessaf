/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metaagent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"chainguard.dev/driftlessaf/agents/executor/openai/chatcompletionexecutor"
	"chainguard.dev/driftlessaf/agents/modelrouter"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"github.com/google/go-cmp/cmp"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"
)

// The texts a ByModel resolves to. Each test compares the requests a
// ByModel produces with those of a plain *Prompt holding the text it should
// resolve to, so it needs no knowledge of where each protocol puts the system
// prompt.
const (
	systemOverlaidText  = "Review the change. Follow the overlay note."
	systemDefaultedText = "Review the change. Keep the default note."
	systemOverlayNote   = "Follow the overlay note."
	// systemOtherModel is a logical model no path in these tests routes to.
	systemOtherModel = "claude-haiku-5-5"
)

// systemByModel returns a ByModel whose notes slot carries an overlay for
// overlaidModel.
func systemByModel(t *testing.T, overlaidModel string) *promptbuilder.ByModel {
	t.Helper()
	base, err := promptbuilder.NewPrompt("Review the change. {{notes}}")
	if err != nil {
		t.Fatal(err)
	}
	b, err := promptbuilder.NewByModel(base,
		[]promptbuilder.Slot{promptbuilder.NewSlot("notes", "Keep the default note.")},
		promptbuilder.NewOverlay("notes", promptbuilder.ModelID(overlaidModel), systemOverlayNote),
	)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// systemPath builds an agent through one constructor and protocol, runs it to
// a submitted result, and returns the request bodies it sent.
type systemPath struct {
	name string
	// logicalModel is the model the path's executor resolves against.
	logicalModel string
	// resolvers reports whether the path accepts a Resolver other than a
	// *Prompt.
	resolvers bool
	run       func(*testing.T, Config[*basetenTestResponse, toolcall.EmptyTools]) []map[string]any
}

func systemPaths() []systemPath {
	paths := make([]systemPath, 0, 6)
	for _, protocol := range []modelrouter.Protocol{modelrouter.ProtocolGoogleGenAI, modelrouter.ProtocolAnthropicMessages, modelrouter.ProtocolOpenAIChatCompletions} {
		route := systemRoute(protocol)
		for _, routed := range []bool{false, true} {
			constructor := "New"
			if routed {
				constructor = "NewRouted"
			}
			paths = append(paths, systemPath{
				name:         fmt.Sprintf("%s/%s", protocol, constructor),
				logicalModel: route.Selection.LogicalModel,
				// New sends a publisher/model id down the legacy
				// OpenAI-compatible path, which knows no logical model.
				resolvers: routed || protocol != modelrouter.ProtocolOpenAIChatCompletions,
				run: func(t *testing.T, cfg Config[*basetenTestResponse, toolcall.EmptyTools]) []map[string]any {
					return runMigrationPath(t, protocol, routed, route, cfg)
				},
			})
		}
	}
	return append(paths, systemPath{
		name:         string(modelrouter.ProtocolOpenAIResponses) + "/NewRouted",
		logicalModel: responsesRoute().Selection.LogicalModel,
		resolvers:    true,
		run:          runResponsesPath,
	})
}

// systemRoute is migrationRoute, except that Gemini serves a gemini-4 model.
// Those send the system instruction inline in each request; other Gemini
// models send it in a cachedContents request, which migrationHTTP answers
// without passing it to the test.
func systemRoute(protocol modelrouter.Protocol) modelrouter.Route {
	route := migrationRoute(protocol)
	if protocol == modelrouter.ProtocolGoogleGenAI {
		route.Selection.LogicalModel = "gemini-4-argon"
		route.ProviderModelID = "gemini-4-argon"
	}
	return route
}

func runMigrationPath(t *testing.T, protocol modelrouter.Protocol, routed bool, route modelrouter.Route, cfg Config[*basetenTestResponse, toolcall.EmptyTools]) []map[string]any {
	t.Helper()
	var mu sync.Mutex
	var bodies []map[string]any
	migrationHTTP(t, func(r *http.Request) (string, string, error) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return "", "", err
		}
		mu.Lock()
		bodies = append(bodies, body)
		turn := len(bodies)
		mu.Unlock()
		return migrationResponse(t, protocol, turn, "submit_result", `{"reasoning":"complete","result":{"answer":"done"}}`)
	})
	result, err := migrationAgent(t, routed, route, cfg).Execute(t.Context(), &testRequest{}, toolcall.EmptyTools{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Answer != "done" {
		t.Fatalf("answer: got = %q, want = %q", result.Answer, "done")
	}
	mu.Lock()
	defer mu.Unlock()
	return bodies
}

func runResponsesPath(t *testing.T, cfg Config[*basetenTestResponse, toolcall.EmptyTools]) []map[string]any {
	t.Helper()
	var mu sync.Mutex
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		event, err := json.Marshal(map[string]any{"type": "response.completed", "response": map[string]any{
			"id": "resp-1", "status": "completed",
			"output": []any{map[string]any{"type": "function_call", "id": "fc-1", "call_id": "call-1", "name": "submit_result", "arguments": `{"reasoning":"complete","result":{"answer":"done"}}`, "status": "completed"}},
			"usage":  map[string]any{"input_tokens": 7, "output_tokens": 3},
		}})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "event: response.completed\ndata: %s\n\n", event)
	}))
	t.Cleanup(server.Close)
	service := responses.NewResponseService(option.WithBaseURL(server.URL), option.WithHTTPClient(server.Client()), option.WithMaxRetries(0))
	registry, err := NewOpenAIResponsesAdapterRegistry(OpenAIResponsesRegistration{
		Provider: modelrouter.ProviderAWSBedrock,
		Adapter: func(_ context.Context, plan modelrouter.Plan) (OpenAIResponsesBinding, error) {
			return NewOpenAIResponsesBinding(plan, service, nil)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	route := responsesRoute()
	router := mustRouter(t, mustRouteRegistry(t, route), AdapterRegistries{OpenAIResponses: registry})
	agent, err := NewRouted[*testRequest](t.Context(), router, route.Selection, cfg)
	if err != nil {
		t.Fatalf("NewRouted: %v", err)
	}
	result, err := agent.Execute(t.Context(), &testRequest{}, toolcall.EmptyTools{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Answer != "done" {
		t.Fatalf("answer: got = %q, want = %q", result.Answer, "done")
	}
	mu.Lock()
	defer mu.Unlock()
	return bodies
}

// requestsWith runs path with instructions as Config.SystemInstructions.
func requestsWith(t *testing.T, path systemPath, instructions promptbuilder.Resolver) []map[string]any {
	t.Helper()
	cfg := routedTestConfig(t)
	cfg.SystemInstructions = instructions
	bodies := path.run(t, cfg)
	if len(bodies) == 0 {
		t.Fatal("no request captured")
	}
	return bodies
}

// TestSystemInstructionsResolverReachesEveryProtocol checks that a ByModel
// in Config.SystemInstructions reaches each protocol's executor unchanged,
// and that the executor resolves it against the path's logical model: the
// requests match those of a plain *Prompt holding the resolved text.
func TestSystemInstructionsResolverReachesEveryProtocol(t *testing.T) {
	for _, path := range systemPaths() {
		if !path.resolvers {
			continue
		}
		t.Run(path.name, func(t *testing.T) {
			for _, tc := range []struct {
				name          string
				overlaidModel string
				// want holds the text the ByModel should resolve to.
				want         *promptbuilder.Prompt
				wantOverlaid bool
			}{
				{name: "overlay for the route's model", overlaidModel: path.logicalModel, want: promptbuilder.MustNewPrompt(systemOverlaidText), wantOverlaid: true},
				{name: "overlay for another model", overlaidModel: systemOtherModel, want: promptbuilder.MustNewPrompt(systemDefaultedText)},
			} {
				t.Run(tc.name, func(t *testing.T) {
					got := requestsWith(t, path, systemByModel(t, tc.overlaidModel))
					want := requestsWith(t, path, tc.want)
					if diff := cmp.Diff(want, got); diff != "" {
						t.Errorf("requests with a ByModel differ from the plain prompt it resolves to (-want, +got):\n%s", diff)
					}
					raw, err := json.Marshal(got[0])
					if err != nil {
						t.Fatal(err)
					}
					if overlaid := strings.Contains(string(raw), systemOverlayNote); overlaid != tc.wantOverlaid {
						t.Errorf("first request carries the overlay: got = %t, want = %t", overlaid, tc.wantOverlaid)
					}
				})
			}
		})
	}
}

// TestSystemInstructionsNilPromptIsUnset checks that a nil *Prompt stored in
// Config.SystemInstructions, a non-nil interface, still means no system
// instructions on every path: the requests match those of an unset field.
func TestSystemInstructionsNilPromptIsUnset(t *testing.T) {
	for _, path := range systemPaths() {
		t.Run(path.name, func(t *testing.T) {
			got := requestsWith(t, path, (*promptbuilder.Prompt)(nil))
			want := requestsWith(t, path, nil)
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("requests with a nil *Prompt differ from an unset field (-want, +got):\n%s", diff)
			}
		})
	}
}

// TestLegacyOpenAICompatibleRejectsResolvers checks that the constructors
// with no logical model refuse system instructions that would need one,
// rather than silently sending every slot's default.
func TestLegacyOpenAICompatibleRejectsResolvers(t *testing.T) {
	provider := OpenAICompatibleProvider{
		BaseURL:             "https://openai-compatible.invalid/v1",
		APIKey:              "placeholder",
		Provider:            chatcompletionexecutor.ProviderOpenAICompatible,
		TokenLimitParameter: chatcompletionexecutor.TokenLimitMaxCompletionTokens,
	}
	const model = "google/gemini-2.5-flash"
	constructors := []struct {
		name string
		new  func(Config[*basetenTestResponse, toolcall.EmptyTools]) error
	}{{
		name: "New",
		new: func(cfg Config[*basetenTestResponse, toolcall.EmptyTools]) error {
			_, err := New[*testRequest](t.Context(), "test-project", "global", model, cfg)
			return err
		},
	}, {
		name: "NewOpenAICompatible",
		new: func(cfg Config[*basetenTestResponse, toolcall.EmptyTools]) error {
			_, err := NewOpenAICompatible[*testRequest](provider, model, cfg)
			return err
		},
	}}
	for _, c := range constructors {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", fakeGoogleCredentials(t))
			for _, tc := range []struct {
				name         string
				instructions promptbuilder.Resolver
				wantErr      bool
			}{
				{name: "ByModel", instructions: systemByModel(t, model), wantErr: true},
				{name: "plain prompt", instructions: promptbuilder.MustNewPrompt(systemDefaultedText)},
				{name: "nil prompt", instructions: (*promptbuilder.Prompt)(nil)},
				{name: "unset"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					cfg := routedTestConfig(t)
					cfg.SystemInstructions = tc.instructions
					err := c.new(cfg)
					if gotErr := err != nil; gotErr != tc.wantErr {
						t.Fatalf("error: got = %v, want error = %t", err, tc.wantErr)
					}
					if tc.wantErr && !strings.Contains(err.Error(), "*promptbuilder.ByModel") {
						t.Errorf("error: got = %q, want it to name the rejected type", err)
					}
				})
			}
		})
	}
}
