/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package googleexecutor_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/go-cmp/cmp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/executor/googleexecutor"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/googletool"
	"chainguard.dev/driftlessaf/workqueue"
	"google.golang.org/genai"
)

const (
	// capacityBody is the error Vertex AI returns when it rejects a request
	// for capacity.
	capacityBody = `{"error":{"code":429,"message":"Resource exhausted. Please try again later.","status":"RESOURCE_EXHAUSTED"}}`
	// unavailableBody is a transient error that is not a capacity rejection.
	unavailableBody = `{"error":{"code":503,"message":"The service is currently unavailable.","status":"UNAVAILABLE"}}`

	// clientHeader tells the fake server which client sent a request.
	clientHeader = "X-Test-Client"
)

// fakeAnswer is one scripted generateContent answer.
type fakeAnswer struct {
	status int
	body   string
}

// tieredServer answers requests by the client that sent them: the primary
// client's nth request gets primary's nth answer and the fallback client's
// nth request gets fallback's nth answer, the last answer repeating. It
// records each request body by client.
type tieredServer struct {
	mu       sync.Mutex
	requests map[string][]string
}

func newTieredServer(t *testing.T, primary, fallback []fakeAnswer) (*tieredServer, string) {
	t.Helper()
	s := &tieredServer{requests: make(map[string][]string, 2)}
	scripts := map[string][]fakeAnswer{"primary": primary, "fallback": fallback}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading request body: %v", err)
		}
		name := r.Header.Get(clientHeader)
		s.mu.Lock()
		s.requests[name] = append(s.requests[name], string(body))
		n := len(s.requests[name])
		s.mu.Unlock()
		script := scripts[name]
		if len(script) == 0 {
			t.Errorf("unexpected request from client %q", name)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		answer := script[min(n, len(script))-1]
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(answer.status)
		_, _ = io.WriteString(w, answer.body)
	}))
	t.Cleanup(srv.Close)
	return s, srv.URL
}

// bodies returns the request bodies the named client sent.
func (s *tieredServer) bodies(name string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests[name]...)
}

// newNamedTestClient builds a client for baseURL that names itself to the
// tiered server.
func newNamedTestClient(t *testing.T, baseURL, name string) *genai.Client {
	t.Helper()
	client, err := genai.NewClient(t.Context(), &genai.ClientConfig{
		Backend: genai.BackendGeminiAPI,
		APIKey:  "test",
		HTTPOptions: genai.HTTPOptions{
			BaseURL: baseURL,
			Headers: http.Header{clientHeader: []string{name}},
		},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	return client
}

// fallbackRun is what one runCapacityFallback run produced.
type fallbackRun struct {
	resp    errCapResponse
	err     error
	trace   *agenttrace.Trace[errCapResponse]
	lookups int32
}

// runCapacityFallback runs an executor on the tiered server at url with a
// lookup tool and the given extra options. It reports how many times the
// lookup tool ran alongside the run's result and trace.
func runCapacityFallback(t *testing.T, url string, opts ...googleexecutor.Option[errCapRequest, errCapResponse]) fallbackRun {
	t.Helper()
	return runCapacityFallbackContext(t, t.Context(), url, opts...)
}

// runCapacityFallbackContext is runCapacityFallback under ctx.
func runCapacityFallbackContext(t *testing.T, ctx context.Context, url string, opts ...googleexecutor.Option[errCapRequest, errCapResponse]) fallbackRun {
	t.Helper()
	prompt, err := promptbuilder.NewPrompt("hello")
	if err != nil {
		t.Fatalf("NewPrompt: %v", err)
	}
	opts = append([]googleexecutor.Option[errCapRequest, errCapResponse]{
		googleexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(1)),
		googleexecutor.WithMaxTurns[errCapRequest, errCapResponse](5),
		googleexecutor.WithoutCacheControl[errCapRequest, errCapResponse](),
		// The fallback serves only Gemini 1 through 3, so pin one rather than
		// take the executor's default model.
		googleexecutor.WithModel[errCapRequest, errCapResponse]("gemini-3.8-flash"),
		googleexecutor.WithSubmitResultProvider[errCapRequest, errCapResponse](func() (googletool.SubmitMetadata[errCapResponse], error) {
			return googletool.SubmitMetadata[errCapResponse]{
				Definition: &genai.FunctionDeclaration{Name: "submit_result"},
				Handler: func(_ context.Context, call *genai.FunctionCall, _ *agenttrace.Trace[errCapResponse]) toolcall.SubmitOutcome[errCapResponse] {
					answer, _ := call.Args["answer"].(string)
					return toolcall.SubmitOutcome[errCapResponse]{
						Accepted:   true,
						Response:   errCapResponse{Answer: answer},
						ToolResult: map[string]any{"success": true},
					}
				},
			}, nil
		}),
	}, opts...)
	exec, err := googleexecutor.New[errCapRequest, errCapResponse](newNamedTestClient(t, url, "primary"), prompt, opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var lookups atomic.Int32
	tools := map[string]googletool.Metadata[errCapResponse]{
		"lookup": {
			Definition: &genai.FunctionDeclaration{Name: "lookup"},
			Handler: func(_ context.Context, call *genai.FunctionCall, _ *agenttrace.Trace[errCapResponse], _ *errCapResponse) *genai.FunctionResponse {
				lookups.Add(1)
				return &genai.FunctionResponse{ID: call.ID, Name: call.Name, Response: map[string]any{"ok": true}}
			},
		},
	}
	tracer := &recordingTracer{}
	resp, err := exec.Execute(agenttrace.WithTracer[errCapResponse](ctx, tracer), errCapRequest{}, tools)
	if got, want := len(tracer.traces), 1; got != want {
		t.Fatalf("recorded traces: got = %d, want = %d", got, want)
	}
	return fallbackRun{resp: resp, err: err, trace: tracer.traces[0], lookups: lookups.Load()}
}

// TestCapacityFallbackAfterCapacityRejection checks that a request the
// primary client keeps getting rejected for capacity is sent once through the
// fallback client with the same history, that the tool call an earlier turn
// completed is not run again, that the next turn returns to the primary
// client, and that the turn records the rejection naming the fallback.
func TestCapacityFallbackAfterCapacityRejection(t *testing.T) {
	srv, url := newTieredServer(t,
		[]fakeAnswer{
			{http.StatusOK, withTraffic(lookupTurnJSON, "ON_DEMAND_FLEX")},
			{http.StatusTooManyRequests, capacityBody},
			{http.StatusTooManyRequests, capacityBody},
			{http.StatusOK, withTraffic(submitTurnJSON, "ON_DEMAND_FLEX")},
		},
		[]fakeAnswer{{http.StatusOK, withTraffic(lookupTurnJSON, "ON_DEMAND")}},
	)

	run := runCapacityFallback(t, url,
		googleexecutor.WithCapacityFallback[errCapRequest, errCapResponse](newNamedTestClient(t, url, "fallback")),
		googleexecutor.WithAttribution[errCapRequest, errCapResponse](agenttrace.Attribution{
			ProviderName: "gcp.vertex_ai",
			System:       agenttrace.SystemGoogleVertex,
			LogicalModel: "gemini-3.8-flash",
			Protocol:     "google-genai",
			Serving:      agenttrace.ServingContext{ServiceTier: "flex"},
		}))
	resp, err, trace, lookups := run.resp, run.err, run.trace, run.lookups
	if err != nil {
		t.Fatalf("Execute: %v, want the fallback to answer the rejected request", err)
	}
	if got, want := resp.Answer, "42"; got != want {
		t.Errorf("resp.Answer: got = %q, want = %q", got, want)
	}
	// One lookup per model call that asked for it: the fallback's answer asks
	// again, but the first turn's call is not replayed.
	if got, want := lookups, int32(2); got != want {
		t.Errorf("lookup calls: got = %d, want = %d", got, want)
	}

	primary, fallback := srv.bodies("primary"), srv.bodies("fallback")
	if got, want := len(primary), 4; got != want {
		t.Fatalf("primary requests: got = %d, want = %d (one turn, a rejection and its retry, then the turn after the fallback)", got, want)
	}
	if got, want := len(fallback), 1; got != want {
		t.Fatalf("fallback requests: got = %d, want = %d", got, want)
	}
	if got, want := fallback[0], primary[2]; got != want {
		t.Errorf("fallback request body:\ngot  = %s\nwant = %s (the rejected request)", got, want)
	}
	if !strings.Contains(primary[3], `"call_lookup"`) || strings.Count(primary[3], `"functionResponse"`) != 2 {
		t.Errorf("turn after the fallback: got body %s, want the history to carry both lookup exchanges", primary[3])
	}

	if got, want := len(trace.Turns), 3; got != want {
		t.Fatalf("trace turns: got = %d, want = %d", got, want)
	}
	turn := trace.Turns[1]
	if turn.Failed {
		t.Error("fallback turn: got Failed = true, want false")
	}
	if got, want := len(turn.Errors), 2; got != want {
		t.Fatalf("fallback turn errors: got = %d (%q), want = %d (the retried rejection and the one handed to the fallback)", got, turn.Errors, want)
	}
	if got := turn.Errors[1]; !strings.Contains(got, "capacity fallback") || !strings.Contains(got, "RESOURCE_EXHAUSTED") {
		t.Errorf("fallback turn error: got = %q, want it to name the fallback and the rejection", got)
	}
	// Each turn records the tier its own response reports.
	for i, want := range []string{"flex", "standard", "flex"} {
		if got := trace.Turns[i].ServiceTier; got != want {
			t.Errorf("turn %d service tier: got = %q, want = %q", i, got, want)
		}
	}
}

// withTraffic returns answer with its usage reporting the traffic type.
func withTraffic(answer, traffic string) string {
	return strings.Replace(answer, `"usageMetadata":{`, `"usageMetadata":{"trafficType":"`+traffic+`",`, 1)
}

// TestCapacityFallbackAfterRolelessPrimaryAnswer checks that a primary answer
// whose content omits the role, recorded in the chat history as received,
// does not keep the fallback from sending a later rejected request: the tool
// call runs once and the fallback sends the rejected request with that answer
// under the model role.
func TestCapacityFallbackAfterRolelessPrimaryAnswer(t *testing.T) {
	const rolelessLookup = `{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call_lookup","name":"lookup","args":{}}}]}}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}`
	srv, url := newTieredServer(t,
		[]fakeAnswer{
			{http.StatusOK, rolelessLookup},
			{http.StatusTooManyRequests, capacityBody},
			{http.StatusTooManyRequests, capacityBody},
		},
		[]fakeAnswer{{http.StatusOK, submitTurnJSON}},
	)
	run := runCapacityFallback(t, url,
		googleexecutor.WithCapacityFallback[errCapRequest, errCapResponse](newNamedTestClient(t, url, "fallback")))
	if run.err != nil {
		t.Fatalf("Execute: %v, want the fallback to answer the rejected request", run.err)
	}
	if got, want := run.resp.Answer, "42"; got != want {
		t.Errorf("resp.Answer: got = %q, want = %q", got, want)
	}
	if got, want := run.lookups, int32(1); got != want {
		t.Errorf("lookup calls: got = %d, want = %d", got, want)
	}
	primary, fallback := srv.bodies("primary"), srv.bodies("fallback")
	if got, want := len(primary), 3; got != want {
		t.Fatalf("primary requests: got = %d, want = %d", got, want)
	}
	if got, want := len(fallback), 1; got != want {
		t.Fatalf("fallback requests: got = %d, want = %d", got, want)
	}
	// The primary request carries the answer as received; the fallback's
	// differs from it only by the model role.
	const asReceived = `{"parts":[{"functionCall":{"id":"call_lookup","name":"lookup"}}]}`
	const withRole = `{"parts":[{"functionCall":{"id":"call_lookup","name":"lookup"}}],"role":"model"}`
	if !strings.Contains(primary[2], asReceived) {
		t.Fatalf("rejected request: got body %s, want the role-less answer", primary[2])
	}
	if got, want := fallback[0], strings.Replace(primary[2], asReceived, withRole, 1); got != want {
		t.Errorf("fallback request body:\ngot  = %s\nwant = %s (the rejected request with the model role)", got, want)
	}
}

// TestCapacityFallbackKeepsFilteredAnswer checks that a fallback answer cut
// off at the output limit with filtered content still moves back onto the
// primary chat, so the executor nudges on the primary client instead of
// dropping the billed answer and requeueing.
func TestCapacityFallbackKeepsFilteredAnswer(t *testing.T) {
	srv, url := newTieredServer(t,
		[]fakeAnswer{{http.StatusTooManyRequests, capacityBody}, {http.StatusTooManyRequests, capacityBody}, {http.StatusOK, submitTurnJSON}},
		[]fakeAnswer{{http.StatusOK, maxTokensFilteredJSON}},
	)
	run := runCapacityFallback(t, url,
		googleexecutor.WithCapacityFallback[errCapRequest, errCapResponse](newNamedTestClient(t, url, "fallback")))
	if run.err != nil {
		t.Fatalf("Execute: %v, want the nudge on the primary client to answer", run.err)
	}
	if got, want := len(srv.bodies("fallback")), 1; got != want {
		t.Errorf("fallback requests: got = %d, want = %d", got, want)
	}
	primary := srv.bodies("primary")
	if got, want := len(primary), 3; got != want {
		t.Fatalf("primary requests: got = %d, want = %d (two rejections, then the nudge)", got, want)
	}
	// The SDK drops a filtered answer with the input that produced it, so the
	// nudge must carry that input again, as it does when the primary itself
	// returns the filtered answer.
	assertCarriesInputAndNudge(t, primary[2])
}

// TestPrimaryFilteredAnswerResendsInput is the primary-only counterpart of
// TestCapacityFallbackKeepsFilteredAnswer: the nudge after the primary's own
// filtered answer carries the original input, so both paths leave the next
// turn in the same state.
func TestPrimaryFilteredAnswerResendsInput(t *testing.T) {
	srv, url := newTieredServer(t,
		[]fakeAnswer{{http.StatusOK, maxTokensFilteredJSON}, {http.StatusOK, submitTurnJSON}},
		nil,
	)
	if run := runCapacityFallback(t, url); run.err != nil {
		t.Fatalf("Execute: %v, want the nudge to answer", run.err)
	}
	primary := srv.bodies("primary")
	if got, want := len(primary), 2; got != want {
		t.Fatalf("primary requests: got = %d, want = %d (the filtered answer, then the nudge)", got, want)
	}
	assertCarriesInputAndNudge(t, primary[1])
}

// maxTokensFilteredJSON is an answer cut off at the output limit whose
// content the provider filtered to nothing.
const maxTokensFilteredJSON = `{"candidates":[{"content":{},"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}`

// assertCarriesInputAndNudge checks that body carries the run's prompt and
// the max-tokens nudge.
func assertCarriesInputAndNudge(t *testing.T, body string) {
	t.Helper()
	if !strings.Contains(body, `"text":"hello"`) {
		t.Errorf("nudge request: got body %s, want the original input", body)
	}
	if !strings.Contains(body, "exceeded the maximum output token limit") {
		t.Errorf("nudge request: got body %s, want the max-tokens nudge", body)
	}
}

// TestCapacityFallbackKeepsRolelessAnswer checks that a fallback answer whose
// content omits the role but carries usable parts is kept: the run continues
// on the primary client, the answer's usage is recorded, and the next
// request carries the answer with the model role.
func TestCapacityFallbackKeepsRolelessAnswer(t *testing.T) {
	srv, url := newTieredServer(t,
		[]fakeAnswer{{http.StatusTooManyRequests, capacityBody}, {http.StatusTooManyRequests, capacityBody}, {http.StatusOK, submitTurnJSON}},
		[]fakeAnswer{{http.StatusOK, `{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call_lookup","name":"lookup","args":{}}}]}}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":5,"totalTokenCount":12}}`}},
	)
	run := runCapacityFallback(t, url,
		googleexecutor.WithCapacityFallback[errCapRequest, errCapResponse](newNamedTestClient(t, url, "fallback")))
	if run.err != nil {
		t.Fatalf("Execute: %v, want the role-less answer kept", run.err)
	}
	if got, want := run.lookups, int32(1); got != want {
		t.Errorf("lookup calls: got = %d, want = %d", got, want)
	}
	if got, want := len(run.trace.Turns), 2; got != want {
		t.Fatalf("trace turns: got = %d, want = %d", got, want)
	}
	if turn := run.trace.Turns[0]; turn.InputTokens != 7 || turn.OutputTokens != 5 {
		t.Errorf("fallback turn tokens: got = %d in, %d out, want = 7 in, 5 out", turn.InputTokens, turn.OutputTokens)
	}
	primary := srv.bodies("primary")
	if got, want := len(primary), 3; got != want {
		t.Fatalf("primary requests: got = %d, want = %d", got, want)
	}
	if body := primary[2]; !strings.Contains(body, `{"functionCall":{"id":"call_lookup","name":"lookup"}}],"role":"model"`) || !strings.Contains(body, `"functionResponse"`) {
		t.Errorf("request after the fallback: got body %s, want the answer under the model role and its tool result", body)
	}
}

// TestCapacityFallbackFilteredAfterRolelessPrimaryAnswer checks that when the
// fallback's answer to a request whose history holds a role-less primary
// answer is cut off with its content filtered, the nudge on the primary
// client resends the tool result instead of failing to rebuild the chat.
func TestCapacityFallbackFilteredAfterRolelessPrimaryAnswer(t *testing.T) {
	const rolelessLookup = `{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call_lookup","name":"lookup","args":{}}}]}}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}`
	srv, url := newTieredServer(t,
		[]fakeAnswer{
			{http.StatusOK, rolelessLookup},
			{http.StatusTooManyRequests, capacityBody},
			{http.StatusTooManyRequests, capacityBody},
			{http.StatusOK, submitTurnJSON},
		},
		[]fakeAnswer{{http.StatusOK, maxTokensFilteredJSON}},
	)
	run := runCapacityFallback(t, url,
		googleexecutor.WithCapacityFallback[errCapRequest, errCapResponse](newNamedTestClient(t, url, "fallback")))
	if run.err != nil {
		t.Fatalf("Execute: %v, want the nudge on the primary client to answer", run.err)
	}
	if got, want := run.lookups, int32(1); got != want {
		t.Errorf("lookup calls: got = %d, want = %d", got, want)
	}
	if got, want := len(srv.bodies("fallback")), 1; got != want {
		t.Errorf("fallback requests: got = %d, want = %d", got, want)
	}
	primary := srv.bodies("primary")
	if got, want := len(primary), 4; got != want {
		t.Fatalf("primary requests: got = %d, want = %d", got, want)
	}
	body := primary[3]
	if !strings.Contains(body, "exceeded the maximum output token limit") || !strings.Contains(body, `"functionResponse"`) {
		t.Errorf("nudge request: got body %s, want the max-tokens nudge with the tool result", body)
	}
	if !strings.Contains(body, `{"functionCall":{"id":"call_lookup","name":"lookup"}}],"role":"model"`) {
		t.Errorf("nudge request: got body %s, want the earlier answer under the model role", body)
	}
}

// TestCapacityFallbackRecordsInputStandardSaw checks that, with payload
// capture on, the fallback turn's PromptMessages carries the input the
// fallback client sent, even when its answer was filtered. It installs the
// process-global span sink, so it does not run in parallel.
func TestCapacityFallbackRecordsInputStandardSaw(t *testing.T) {
	var mu sync.Mutex
	var spans []agenttrace.RecordedSpan
	t.Cleanup(agenttrace.SetLocalSpanSink(func(_ context.Context, span agenttrace.RecordedSpan) error {
		mu.Lock()
		defer mu.Unlock()
		spans = append(spans, span)
		return nil
	}))

	_, url := newTieredServer(t,
		[]fakeAnswer{{http.StatusTooManyRequests, capacityBody}, {http.StatusTooManyRequests, capacityBody}, {http.StatusOK, submitTurnJSON}},
		[]fakeAnswer{{http.StatusOK, maxTokensFilteredJSON}},
	)
	run := runCapacityFallbackContext(t, agenttrace.WithPayloadsEnabled(t.Context(), true), url,
		googleexecutor.WithCapacityFallback[errCapRequest, errCapResponse](newNamedTestClient(t, url, "fallback")))
	if run.err != nil {
		t.Fatalf("Execute: %v", run.err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(spans) == 0 {
		t.Fatal("recorded spans: got none, want the fallback turn's span")
	}
	if got := string(spans[0].PromptMessages); !strings.Contains(got, `"text":"hello"`) {
		t.Errorf("fallback turn PromptMessages: got %s, want the input the fallback client sent", got)
	}
}

// TestCapacityFallbackSkipsBilledContinuation checks that a long-decode send
// whose first segment succeeded and whose continuation was then rejected for
// capacity is not sent through the fallback, which would generate the billed
// segment again. The primary client answers from an in-memory transport, so
// the guard cannot rely on HTTP trace hooks.
func TestCapacityFallbackSkipsBilledContinuation(t *testing.T) {
	const segment = `{"candidates":[{"content":{"role":"model","parts":[{"text":"first "}]},"finishReason":"CONTINUATION","continuationToken":"Y29udGludWU="}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}`
	var mu sync.Mutex
	var primaryRequests int
	primary, err := genai.NewClient(t.Context(), &genai.ClientConfig{
		Backend:     genai.BackendGeminiAPI,
		APIKey:      "test",
		HTTPOptions: genai.HTTPOptions{BaseURL: "https://genai.invalid"},
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			defer r.Body.Close()
			mu.Lock()
			primaryRequests++
			n := primaryRequests
			mu.Unlock()
			status, body := http.StatusOK, segment
			if n%2 == 0 {
				status, body = http.StatusTooManyRequests, capacityBody
			}
			return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		})},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	srv, url := newTieredServer(t, nil, []fakeAnswer{{http.StatusOK, submitTurnJSON}})

	prompt, err := promptbuilder.NewPrompt("hello")
	if err != nil {
		t.Fatalf("NewPrompt: %v", err)
	}
	exec, err := googleexecutor.New[errCapRequest, errCapResponse](primary, prompt,
		googleexecutor.WithModel[errCapRequest, errCapResponse]("gemini-4-argon"),
		googleexecutor.WithMaxOutputTokens[errCapRequest, errCapResponse](200000),
		googleexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(1)),
		googleexecutor.WithMaxTurns[errCapRequest, errCapResponse](1),
		googleexecutor.WithCapacityFallback[errCapRequest, errCapResponse](newNamedTestClient(t, url, "fallback")),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = exec.Execute(t.Context(), errCapRequest{}, nil)
	if _, ok := workqueue.GetRequeueDelay(err); !ok {
		t.Errorf("Execute error %v: got no requeue delay, want one", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got, want := primaryRequests, 4; got != want {
		t.Errorf("primary requests: got = %d, want = %d (a segment and a rejected continuation, twice)", got, want)
	}
	if got := len(srv.bodies("fallback")); got != 0 {
		t.Errorf("fallback requests: got = %d, want = 0", got)
	}
}

// TestCapacityFallbackKeepsContinuationForUnidentifiedModel routes a Gemini 4
// provider model under a logical name the capability lookup does not
// recognize as long decode: a misspelling, an id with no valid Gemini
// version, and a Gemini 3 name; and an endpoint whose Gemini 3 name does not
// reveal the model it serves. With a fallback
// configured, the executor must still let the SDK
// continue, so the two segments assemble into the full answer, and a
// rejected continuation must not reach the fallback.
func TestCapacityFallbackKeepsContinuationForUnidentifiedModel(t *testing.T) {
	const (
		token = "Y29udGludWUtMQ=="
		head  = `{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"answer\": \"4"}]},"finishReason":"CONTINUATION","continuationToken":"` + token + `"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":32768,"totalTokenCount":32778}}`
		tail  = `{"candidates":[{"content":{"role":"model","parts":[{"text":"2\"}"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":3,"totalTokenCount":13}}`
	)
	for _, tc := range []struct {
		name       string
		primary    []fakeAnswer
		wantAnswer string
	}{
		{name: "continuation assembles the answer", primary: []fakeAnswer{{http.StatusOK, head}, {http.StatusOK, tail}}, wantAnswer: "42"},
		{name: "rejected continuation does not fall back", primary: []fakeAnswer{{http.StatusOK, head}, {http.StatusTooManyRequests, capacityBody}}},
	} {
		for _, route := range []struct{ provider, logical string }{
			{"publishers/google/models/gemini-4-argon", "Gemini-4-argon"},
			{"publishers/google/models/gemini-4-argon", "gemini-3.preview-flash"},
			{"publishers/google/models/gemini-4-argon", "gemini-3.6-flash"},
			{"projects/p/locations/global/endpoints/gemini-3.8-flash", "gemini-3.8-flash"},
		} {
			logical := route.logical
			t.Run(route.provider+" "+logical+" "+tc.name, func(t *testing.T) {
				srv, url := newTieredServer(t, tc.primary, []fakeAnswer{{http.StatusOK, submitTurnJSON}})
				prompt, err := promptbuilder.NewPrompt("hello")
				if err != nil {
					t.Fatalf("NewPrompt: %v", err)
				}
				exec, err := googleexecutor.New[errCapRequest, errCapResponse](newNamedTestClient(t, url, "primary"), prompt,
					googleexecutor.WithRoutedModel[errCapRequest, errCapResponse](route.provider, logical),
					googleexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
					googleexecutor.WithMaxTurns[errCapRequest, errCapResponse](1),
					googleexecutor.WithoutCacheControl[errCapRequest, errCapResponse](),
					googleexecutor.WithCapacityFallback[errCapRequest, errCapResponse](newNamedTestClient(t, url, "fallback")),
				)
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				resp, err := exec.Execute(t.Context(), errCapRequest{}, nil)
				if tc.wantAnswer != "" {
					if err != nil {
						t.Fatalf("Execute: %v, want the continued answer", err)
					}
					if resp.Answer != tc.wantAnswer {
						t.Errorf("resp.Answer: got = %q, want = %q", resp.Answer, tc.wantAnswer)
					}
				} else if _, ok := workqueue.GetRequeueDelay(err); !ok {
					t.Errorf("Execute error %v: got no requeue delay, want one", err)
				}
				bodies := srv.bodies("primary")
				if got, want := len(bodies), 2; got != want {
					t.Fatalf("primary requests: got = %d, want = %d (a segment and its continuation)", got, want)
				}
				if !strings.Contains(bodies[1], token) {
					t.Errorf("second primary request: got body %s, want the continuation token", bodies[1])
				}
				if got := len(srv.bodies("fallback")); got != 0 {
					t.Errorf("fallback requests: got = %d, want = 0", got)
				}
			})
		}
	}
}

// TestCapacityFallbackForAliasedProviderModel checks that a routed logical
// name aliasing a Gemini 3 provider model falls back, including a name the
// capability lookup reads as long decode: eligibility follows the provider
// model the request names, not the logical name.
func TestCapacityFallbackForAliasedProviderModel(t *testing.T) {
	for _, logical := range []string{"gemini-fast", "gemini-4-neon"} {
		t.Run(logical, func(t *testing.T) { testCapacityFallbackForAlias(t, logical) })
	}
}

func testCapacityFallbackForAlias(t *testing.T, logical string) {
	srv, url := newTieredServer(t,
		[]fakeAnswer{{http.StatusTooManyRequests, capacityBody}, {http.StatusTooManyRequests, capacityBody}},
		[]fakeAnswer{{http.StatusOK, `{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"answer\": \"42\"}"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}`}},
	)
	prompt, err := promptbuilder.NewPrompt("hello")
	if err != nil {
		t.Fatalf("NewPrompt: %v", err)
	}
	exec, err := googleexecutor.New[errCapRequest, errCapResponse](newNamedTestClient(t, url, "primary"), prompt,
		googleexecutor.WithRoutedModel[errCapRequest, errCapResponse]("publishers/google/models/gemini-3.8-flash", logical),
		googleexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(1)),
		googleexecutor.WithMaxTurns[errCapRequest, errCapResponse](1),
		googleexecutor.WithoutCacheControl[errCapRequest, errCapResponse](),
		googleexecutor.WithCapacityFallback[errCapRequest, errCapResponse](newNamedTestClient(t, url, "fallback")),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	resp, err := exec.Execute(t.Context(), errCapRequest{}, nil)
	if err != nil {
		t.Fatalf("Execute: %v, want the fallback to answer", err)
	}
	if got, want := resp.Answer, "42"; got != want {
		t.Errorf("resp.Answer: got = %q, want = %q", got, want)
	}
	if got, want := len(srv.bodies("fallback")), 1; got != want {
		t.Errorf("fallback requests: got = %d, want = %d", got, want)
	}
}

// requestCounter installs a global meter provider for the test and returns a
// function that reads genai.api.requests by response code. A test that uses
// it must not run in parallel.
func requestCounter(t *testing.T) func() map[string]int64 {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(previous)
		if err := provider.Shutdown(context.WithoutCancel(t.Context())); err != nil {
			t.Error(err)
		}
	})
	return func() map[string]int64 {
		t.Helper()
		var data metricdata.ResourceMetrics
		if err := reader.Collect(t.Context(), &data); err != nil {
			t.Fatal(err)
		}
		got := map[string]int64{}
		for _, scope := range data.ScopeMetrics {
			for _, metric := range scope.Metrics {
				if metric.Name != "genai.api.requests" {
					continue
				}
				sum, ok := metric.Data.(metricdata.Sum[int64])
				if !ok {
					t.Fatalf("genai.api.requests data = %T, want Sum[int64]", metric.Data)
				}
				for _, point := range sum.DataPoints {
					code, _ := point.Attributes.Value(attribute.Key("response_code"))
					got[code.AsString()] += point.Value
				}
			}
		}
		return got
	}
}

// TestCapacityFallbackCountsStatusOnlyRejection checks that a rejection whose
// body names RESOURCE_EXHAUSTED without a code still falls back, and that the
// request counter records it as a 429 and the fallback's answer as a 200.
func TestCapacityFallbackCountsStatusOnlyRejection(t *testing.T) {
	counts := requestCounter(t)
	srv, url := newTieredServer(t,
		[]fakeAnswer{{http.StatusTooManyRequests, `{"error":{"message":"Resource exhausted.","status":"RESOURCE_EXHAUSTED"}}`}},
		[]fakeAnswer{{http.StatusOK, submitTurnJSON}},
	)
	run := runCapacityFallback(t, url,
		googleexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
		googleexecutor.WithCapacityFallback[errCapRequest, errCapResponse](newNamedTestClient(t, url, "fallback")))
	if run.err != nil {
		t.Fatalf("Execute: %v, want the fallback to answer", run.err)
	}
	if got, want := len(srv.bodies("fallback")), 1; got != want {
		t.Errorf("fallback requests: got = %d, want = %d", got, want)
	}
	if diff := cmp.Diff(map[string]int64{"429": 1, "200": 1}, counts()); diff != "" {
		t.Errorf("genai.api.requests by response_code (-want, +got):\n%s", diff)
	}
}

// TestCapacityFallbackCountsFailedFallbackOnce checks that a fallback that
// fails with an error that is not retryable counts each request once and
// requeues the capacity rejection.
func TestCapacityFallbackCountsFailedFallbackOnce(t *testing.T) {
	counts := requestCounter(t)
	_, url := newTieredServer(t,
		[]fakeAnswer{{http.StatusTooManyRequests, capacityBody}},
		[]fakeAnswer{{http.StatusForbidden, `{"error":{"code":403,"message":"Permission denied.","status":"PERMISSION_DENIED"}}`}},
	)
	run := runCapacityFallback(t, url,
		googleexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
		googleexecutor.WithCapacityFallback[errCapRequest, errCapResponse](newNamedTestClient(t, url, "fallback")))
	if _, ok := workqueue.GetRequeueDelay(run.err); !ok {
		t.Errorf("Execute error %v: got no requeue delay, want one", run.err)
	}
	if diff := cmp.Diff(map[string]int64{"429": 1, "403": 1}, counts()); diff != "" {
		t.Errorf("genai.api.requests by response_code (-want, +got):\n%s", diff)
	}
}

// TestCapacityFallbackCancelledDuringFallback checks that a caller who
// cancels while the fallback request is in flight gets the cancellation, not
// a requeue of the capacity rejection, and that the fallback request is
// counted once.
func TestCapacityFallbackCancelledDuringFallback(t *testing.T) {
	counts := requestCounter(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Header.Get(clientHeader) == "fallback" {
			cancel()
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, capacityBody)
	}))
	t.Cleanup(srv.Close)

	run := runCapacityFallbackContext(t, ctx, srv.URL,
		googleexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
		googleexecutor.WithCapacityFallback[errCapRequest, errCapResponse](newNamedTestClient(t, srv.URL, "fallback")))
	if !errors.Is(run.err, context.Canceled) {
		t.Errorf("Execute error %v: want one matching context.Canceled", run.err)
	}
	if _, ok := workqueue.GetRequeueDelay(run.err); ok {
		t.Errorf("Execute error %v: got a requeue delay, want none", run.err)
	}
	var total int64
	for _, n := range counts() {
		total += n
	}
	if got := counts()["429"]; got != 1 || total != 2 {
		t.Errorf("genai.api.requests: got %v, want the Flex 429 and the cancelled fallback counted once each", counts())
	}
}

// TestCapacityFallbackSkipsOtherErrors checks that a transient error that is
// not a capacity rejection never reaches the fallback client and still
// requeues.
func TestCapacityFallbackSkipsOtherErrors(t *testing.T) {
	srv, url := newTieredServer(t,
		[]fakeAnswer{{http.StatusServiceUnavailable, unavailableBody}},
		[]fakeAnswer{{http.StatusOK, submitTurnJSON}},
	)

	err := runCapacityFallback(t, url,
		googleexecutor.WithCapacityFallback[errCapRequest, errCapResponse](newNamedTestClient(t, url, "fallback"))).err
	if err == nil {
		t.Fatal("Execute: got nil error, want the 503 to fail the run")
	}
	if _, ok := workqueue.GetRequeueDelay(err); !ok {
		t.Errorf("Execute error %q: got no requeue delay, want one", err)
	}
	if got := len(srv.bodies("fallback")); got != 0 {
		t.Errorf("fallback requests: got = %d, want = 0", got)
	}
}

// TestCapacityFallbackFailureRequeues checks that a failed fallback attempt
// requeues the capacity rejection, whether the fallback is also rejected for
// capacity or fails with an error that is not retryable, with the rejection,
// the fallback entry, the fallback's failure, and the requeue on the turn.
func TestCapacityFallbackFailureRequeues(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fallback fakeAnswer
	}{
		{name: "capacity rejection", fallback: fakeAnswer{http.StatusTooManyRequests, capacityBody}},
		{name: "permission denied", fallback: fakeAnswer{http.StatusForbidden, `{"error":{"code":403,"message":"Permission denied.","status":"PERMISSION_DENIED"}}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, url := newTieredServer(t,
				[]fakeAnswer{{http.StatusTooManyRequests, capacityBody}},
				[]fakeAnswer{tc.fallback},
			)

			run := runCapacityFallback(t, url,
				googleexecutor.WithCapacityFallback[errCapRequest, errCapResponse](newNamedTestClient(t, url, "fallback")))
			err, trace := run.err, run.trace
			if _, ok := workqueue.GetRequeueDelay(err); !ok {
				t.Errorf("Execute error %v: got no requeue delay, want one", err)
			}
			if got, want := len(srv.bodies("fallback")), 1; got != want {
				t.Errorf("fallback requests: got = %d, want = %d", got, want)
			}
			if got, want := len(trace.Turns), 1; got != want {
				t.Fatalf("trace turns: got = %d, want = %d", got, want)
			}
			if turn := trace.Turns[0]; !turn.Failed || len(turn.Errors) != 4 || !strings.HasPrefix(turn.Errors[2], "capacity fallback failed: ") {
				t.Errorf("turn: got Failed = %t, Errors = %q, want a failed turn with the rejection, the fallback entry, the fallback's failure and the requeue", turn.Failed, turn.Errors)
			}
		})
	}
}

// TestCapacityFallbackDisabledByDefault checks that without the option a
// capacity rejection is retried and requeued on the primary client alone.
func TestCapacityFallbackDisabledByDefault(t *testing.T) {
	srv, url := newTieredServer(t, []fakeAnswer{{http.StatusTooManyRequests, capacityBody}}, nil)

	err := runCapacityFallback(t, url).err
	if _, ok := workqueue.GetRequeueDelay(err); !ok {
		t.Errorf("Execute error %v: got no requeue delay, want one", err)
	}
	if got, want := len(srv.bodies("primary")), 2; got != want {
		t.Errorf("primary requests: got = %d, want = %d (one attempt and one retry)", got, want)
	}
}

// TestWithCapacityFallbackRejectsNilClient checks that a nil fallback client
// fails construction rather than disabling the fallback silently.
func TestWithCapacityFallbackRejectsNilClient(t *testing.T) {
	prompt, err := promptbuilder.NewPrompt("hello")
	if err != nil {
		t.Fatalf("NewPrompt: %v", err)
	}
	if _, err := googleexecutor.New[errCapRequest, errCapResponse](newTestClient(t, "http://127.0.0.1:0"), prompt,
		googleexecutor.WithCapacityFallback[errCapRequest, errCapResponse](nil)); err == nil {
		t.Error("New: got nil error, want a nil fallback client rejected")
	}
}
