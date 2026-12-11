/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metaagent

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"chainguard.dev/driftlessaf/agents/modelrouter"
	"github.com/openai/openai-go/v3/responses"
)

// OpenAICompletionWindow is how long OpenAI may take to finish a background
// request. A longer window bills less.
type OpenAICompletionWindow string

const (
	// OpenAICompletionWindow2h is the shorter completion window.
	OpenAICompletionWindow2h OpenAICompletionWindow = "2h"
	// OpenAICompletionWindow8h is the longer completion window.
	OpenAICompletionWindow8h OpenAICompletionWindow = "8h"
)

// WithOpenAIFlexStandardFallback makes an OpenAI backend on ServiceTierFlex
// resend a request once at the standard tier when Flex answers 429 Resource
// Unavailable after the executor's retries. Flex does not bill that error,
// and the resent request bills at the standard rate. The turn's errors record
// the rejection and its serving tier becomes default. Other errors, including
// ordinary rate limits, never fall back. It requires
// WithServiceTier(ServiceTierFlex), and only OpenAI backends accept it.
func WithOpenAIFlexStandardFallback() BackendOption {
	return func(options *backendOptions) { options.openAIFlexStandardFallback = true }
}

// WithOpenAICompletionWindow sets the completion window of an OpenAI backend
// on ServiceTierDeferred. ServiceTierDeferred requires it, and no other tier
// accepts it.
//
// Each model step is sent as a background request on the default service tier
// and polled until it finishes or the caller's context ends. A request still
// pending then is cancelled on a best-effort basis. OpenAI retains background
// request data temporarily even for a store=false request.
//
// An agent makes one such request per turn. Config.ResponsesExecutionTimeout
// defaults to 30 minutes, so it must be raised to the window times the turns
// the run takes. Config.ResponsesRequestTimeout bounds each HTTP call, not the
// wait. Background requests cannot suspend. A route whose model OpenAI does not
// serve windows for fails with ErrUnsupportedServiceTier when its target is
// resolved.
func WithOpenAICompletionWindow(window OpenAICompletionWindow) BackendOption {
	return func(options *backendOptions) {
		if window != OpenAICompletionWindow2h && window != OpenAICompletionWindow8h {
			options.err = fmt.Errorf("OpenAI completion window %q is not %q or %q", window, OpenAICompletionWindow2h, OpenAICompletionWindow8h)
			return
		}
		options.openAICompletionWindow = window
	}
}

// openAIFlexModels are the OpenAI model IDs served on Flex processing. It
// does not serve GPT-6.2 Astra or GPT-6.2 Sol, and OpenAI will not add it to
// future models.
// See: https://developers.openai.com/api/docs/guides/flex-processing
var openAIFlexModels = []string{
	"gpt-6-astra", "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-luna", "gpt-6-sol",
	"gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna",
	"gpt-5.5", "gpt-5.5-pro", "gpt-5.4", "gpt-5.4-pro", "gpt-5.4-mini", "gpt-5.4-nano",
	"gpt-5.2", "gpt-5.1", "gpt-5", "gpt-5-mini", "gpt-5-nano", "o3",
}

// openAIBackgroundWindowModels are the OpenAI model IDs that serve the
// discounted background completion windows.
// See: https://developers.openai.com/api/docs/guides/background
var openAIBackgroundWindowModels = []string{"gpt-6.2-astra", "gpt-6.2-sol", "gpt-6.1-terra", "gpt-6-luna"}

func openAIFlexServes(plan modelrouter.Plan) bool {
	return slices.Contains(openAIFlexModels, plan.ProviderModelID())
}

func openAIBackgroundWindowServes(plan modelrouter.Plan) bool {
	return slices.Contains(openAIBackgroundWindowModels, plan.ProviderModelID())
}

// openAIServing is the tier an OpenAI backend asks of the Responses API.
type openAIServing struct {
	tier         ServiceTier
	window       OpenAICompletionWindow
	flexFallback bool
	pollInterval time.Duration
}

// openAIServing returns the serving an OpenAI backend's options select.
func (o backendOptions) openAIServing() (openAIServing, error) {
	if o.err != nil {
		return openAIServing{}, o.err
	}
	if o.vertexFlex || o.vertexFlexStandardFallback || o.systemOne != nil {
		return openAIServing{}, errors.New("OpenAI backends accept only WithServiceTier and the OpenAI options")
	}
	return openAIServing{tier: o.serviceTier, window: o.openAICompletionWindow, flexFallback: o.openAIFlexStandardFallback}, nil
}

// apiTier is the service_tier the Responses API receives, or "" to send none.
func (s openAIServing) apiTier() responses.ResponseNewParamsServiceTier {
	switch s.tier {
	case ServiceTierFlex:
		return responses.ResponseNewParamsServiceTierFlex
	case ServiceTierStandard, ServiceTierDeferred:
		return responses.ResponseNewParamsServiceTierDefault
	}
	return ""
}

// rejectOpenAIOptions fails a non-OpenAI backend given an OpenAI-only option.
func (o backendOptions) rejectOpenAIOptions() error {
	if o.openAIFlexStandardFallback || o.openAICompletionWindow != "" {
		return errors.New("OpenAI service tier options require an OpenAI backend")
	}
	return nil
}
