/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metaagent

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"chainguard.dev/driftlessaf/agents/modelrouter"
	"github.com/openai/openai-go/v3/option"
)

// ErrUnsupportedServiceTier reports a route that a backend's service tier
// does not serve.
var ErrUnsupportedServiceTier = errors.New("unsupported service tier")

// ServiceTier is the capacity tier a backend requests from its provider.
type ServiceTier string

const (
	// ServiceTierStandard is the provider's ordinary on-demand capacity. It
	// serves every route.
	ServiceTierStandard ServiceTier = "standard"
	// ServiceTierFlex bills less than standard but responds more slowly and
	// throttles more often.
	ServiceTierFlex ServiceTier = "flex"
	// ServiceTierPriority requests capacity ahead of standard traffic.
	ServiceTierPriority ServiceTier = "priority"
	// ServiceTierDeferred accepts delayed responses in exchange for cost.
	ServiceTierDeferred ServiceTier = "deferred"
	// ServiceTierBatch submits requests as asynchronous batch jobs.
	ServiceTierBatch ServiceTier = "batch"
)

var serviceTiers = []ServiceTier{ServiceTierStandard, ServiceTierFlex, ServiceTierPriority, ServiceTierDeferred, ServiceTierBatch}

// Validate returns an error unless t is one of the named service tiers.
func (t ServiceTier) Validate() error {
	if slices.Contains(serviceTiers, t) {
		return nil
	}
	names := make([]string, 0, len(serviceTiers))
	for _, tier := range serviceTiers {
		names = append(names, string(tier))
	}
	return fmt.Errorf("service tier %q is not one of %s", t, strings.Join(names, ", "))
}

// tierSupport is one provider and protocol pair that serves a tier, limited
// to the models serves accepts.
type tierSupport struct {
	provider modelrouter.Provider
	protocol modelrouter.Protocol
	serves   func(modelrouter.Plan) bool
}

// serviceTierSupport lists, for each tier other than standard, every
// provider, protocol, and model it serves. A tier with no entry serves no
// route. Serving a tier also needs the provider's adapter to request it, as
// newVertexFlexGoogleGenAIAdapter does for Vertex AI Flex PayGo.
var serviceTierSupport = map[ServiceTier][]tierSupport{
	ServiceTierFlex: {
		{provider: modelrouter.ProviderVertexAI, protocol: modelrouter.ProtocolGoogleGenAI, serves: vertexFlexServes},
		{provider: modelrouter.ProviderAWSBedrock, protocol: modelrouter.ProtocolOpenAIChatCompletions, serves: bedrockFlexServes},
		{provider: modelrouter.ProviderAWSBedrock, protocol: modelrouter.ProtocolOpenAIResponses, serves: bedrockFlexServes},
		{provider: modelrouter.ProviderOpenAI, protocol: modelrouter.ProtocolOpenAIResponses, serves: openAIFlexServes},
	},
	ServiceTierDeferred: {{provider: modelrouter.ProviderOpenAI, protocol: modelrouter.ProtocolOpenAIResponses, serves: openAIBackgroundWindowServes}},
}

// checkServiceTier returns an error wrapping ErrUnsupportedServiceTier when
// tier does not serve plan. An empty tier is standard.
func checkServiceTier(tier ServiceTier, plan modelrouter.Plan) error {
	if tier == "" || tier == ServiceTierStandard {
		return nil
	}
	for _, s := range serviceTierSupport[tier] {
		if s.provider == plan.Provider() && s.protocol == plan.Protocol() && s.serves(plan) {
			return nil
		}
	}
	return fmt.Errorf("%w: service tier %q does not serve provider %q model %q on protocol %q",
		ErrUnsupportedServiceTier, tier, plan.Provider(), plan.LogicalModel(), plan.Protocol())
}

// vertexFlexModels are the provider model IDs that Vertex AI Flex PayGo
// serves. Google lists them individually, so a model absent here is
// unserved even when its generation has served models.
// See: https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/flex-paygo#supported-models
var vertexFlexModels = []string{
	"gemini-3.8-flash-cyber",
	"gemini-3.8-flash",
	"gemini-3.7-flash",
	"gemini-3.6-flash",
	"gemini-3.5-flash-lite",
	"gemini-3.5-flash",
	"gemini-3.1-flash-lite-image",
	"gemini-3.1-flash-lite",
	"gemini-3.1-flash-image",
	"gemini-3.1-pro-preview",
	"gemini-3-pro-image",
	"gemini-3-flash-preview",
}

// vertexFlexServes reports whether Vertex AI Flex PayGo serves the plan's
// provider model ID, the model Google receives. The logical model may be an
// alias, so it is not checked.
func vertexFlexServes(plan modelrouter.Plan) bool {
	model, ok := googlePublisherModel(plan.ProviderModelID())
	return ok && slices.Contains(vertexFlexModels, model)
}

// googlePublisherModel returns the bare model ID of a Vertex AI model name that
// names a Google publisher model Flex can serve. It accepts the forms the Gen
// AI SDK sends to Google's publisher: a bare ID, google/<id>,
// publishers/google/models/<id>, and the full
// projects/<p>/locations/global/publishers/google/models/<id>. A full name in
// any other location is refused because Flex serves only the global endpoint.
func googlePublisherModel(name string) (string, bool) {
	const publisher = "publishers/google/models/"
	var model string
	if rest, ok := strings.CutPrefix(name, "projects/"); ok {
		project, rest, ok := strings.Cut(rest, "/")
		if !ok || project == "" {
			return "", false
		}
		if model, ok = strings.CutPrefix(rest, "locations/global/"+publisher); !ok {
			return "", false
		}
	} else if m, ok := strings.CutPrefix(name, publisher); ok {
		model = m
	} else if m, ok := strings.CutPrefix(name, "google/"); ok {
		model = m
	} else {
		model = name
	}
	if model == "" || strings.Contains(model, "/") {
		return "", false
	}
	return model, true
}

// bedrockFlexModels are the Bedrock model and inference profile IDs whose
// model cards list the Flex service tier. No Anthropic model on Bedrock
// serves Flex.
// See: https://docs.aws.amazon.com/bedrock/latest/userguide/service-tiers-inference.html
var bedrockFlexModels = []string{
	"amazon.ergo-1.0",
	"us.amazon.ergo-1.0",
	"global.amazon.ergo-1.0",
}

// bedrockFlexServes reports whether Bedrock serves the plan's provider model
// ID on Flex.
func bedrockFlexServes(plan modelrouter.Plan) bool {
	return slices.Contains(bedrockFlexModels, plan.ProviderModelID())
}

// bedrockServiceTierOptions sets the Bedrock service_tier request field for
// tier. An unset tier sends nothing, and Standard sends Bedrock's "default".
func bedrockServiceTierOptions(tier ServiceTier) []option.RequestOption {
	switch tier {
	case "":
		return nil
	case ServiceTierStandard:
		return []option.RequestOption{option.WithJSONSet("service_tier", "default")}
	default:
		return []option.RequestOption{option.WithJSONSet("service_tier", string(tier))}
	}
}
