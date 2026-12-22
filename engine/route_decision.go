package engine

import (
	"context"

	"github.com/GrayCodeAI/relay/catalog"
)

// RouteReason says why a request goes to its provider and model.
type RouteReason string

const (
	// ReasonRequested: the request named the provider or the model.
	ReasonRequested RouteReason = "requested"
	// ReasonSaved: the request named neither, so the saved choice applies.
	ReasonSaved RouteReason = "saved"
	// ReasonModelElsewhere: the request named a model that the saved local or
	// custom provider doesn't serve.
	ReasonModelElsewhere RouteReason = "saved_provider_lacks_model"
	// ReasonCapabilities: the wanted model lacks something that the request
	// needs, or none was wanted, so another was chosen.
	ReasonCapabilities RouteReason = "capabilities"
)

// RouteDecision explains where a request would go. It holds no credential,
// address or prompt, so it can be logged.
type RouteDecision struct {
	Provider string      `json:"provider"`
	Model    string      `json:"model"`
	Reason   RouteReason `json:"reason"`
	// Private is set when the request never leaves Provider: it runs on the
	// user's machine or the host defined it.
	Private bool `json:"private"`
	// Candidates are the deployments that may serve the request, in the order
	// they are tried. One stage is tried after every earlier one failed;
	// within a stage the choice is by weight, or by measured performance with
	// adaptive routing. It is empty for a custom gateway, which has no
	// deployments.
	Candidates []RouteOption `json:"candidates"`
	// Excluded are deployments that serve the model but can't take this request.
	Excluded []RouteExclusion `json:"excluded,omitempty"`
}

// RouteOption is one deployment that may serve a request.
type RouteOption struct {
	Stage        int    `json:"stage"`
	DeploymentID string `json:"deployment_id"`
	Provider     string `json:"provider"`
	NativeModel  string `json:"native_model"`
	Weight       int    `json:"weight"`
	Local        bool   `json:"local,omitempty"`
	// Paused is set while the deployment is skipped after repeated failures.
	Paused bool `json:"paused,omitempty"`
	// Prices in USD per million tokens; nil when unknown, 0 when free.
	InputPricePer1M  *float64 `json:"input_price_per_1m"`
	OutputPricePer1M *float64 `json:"output_price_per_1m"`
}

// RouteExclusion is a deployment that can't take a request, and why.
type RouteExclusion struct {
	DeploymentID string `json:"deployment_id"`
	Provider     string `json:"provider"`
	// Reason is "not_configured" or "private_request".
	Reason string `json:"reason"`
}

// ExplainRoute reports where a request with these requirements and preferences
// would go, and why, without sending anything to a provider.
func (e *Engine) ExplainRoute(ctx context.Context, req SelectionRequest) (RouteDecision, error) {
	ctx = nonNilContext(ctx)
	route, reason, err := e.resolveSelection(ctx, req)
	if err != nil {
		return RouteDecision{}, err
	}
	decision := RouteDecision{
		Provider: route.Provider, Model: route.Model, Reason: reason,
		Private: e.isPrivateProvider(route.Provider), Candidates: []RouteOption{},
	}
	if _, custom, err := e.customGatewayTransport(ctx, route); custom {
		return decision, err
	}
	deployments, compiled, err := e.deploymentRouter(ctx, route)
	if err != nil {
		return decision, classify("explain_route", route, err)
	}
	candidates, err := deployments.Candidates(route.Model)
	if err != nil {
		return decision, classify("explain_route", route, err)
	}
	listed := map[string]bool{}
	canonical := route.Model
	for _, candidate := range candidates {
		listed[candidate.DeploymentID] = true
		canonical = candidate.Offering.CanonicalModelID
		option := RouteOption{
			Stage: candidate.Stage, DeploymentID: candidate.DeploymentID, Provider: candidate.ProviderID,
			NativeModel: candidate.Offering.NativeModelID, Weight: candidate.Weight, Paused: candidate.Paused,
			Local: compiled.DeploymentsByID[candidate.DeploymentID].Local,
		}
		if input, output, known := offeringPrice(compiled, candidate.Offering); known {
			option.InputPricePer1M, option.OutputPricePer1M = &input, &output
		}
		decision.Candidates = append(decision.Candidates, option)
	}
	if resolved, ok := compiled.CanonicalModelForAliasOrID(canonical); ok {
		canonical = resolved
	}
	decision.Excluded = e.excludedDeployments(ctx, compiled, canonical, listed)
	return decision, nil
}

func (e *Engine) excludedDeployments(ctx context.Context, compiled *catalog.CompiledCatalog, canonical string, listed map[string]bool) []RouteExclusion {
	_, cfg, err := e.loadRuntimeState(ctx)
	if err != nil {
		return nil
	}
	var out []RouteExclusion
	for _, offering := range compiled.OfferingsByCanonicalModel[canonical] {
		if listed[offering.DeploymentID] {
			continue
		}
		listed[offering.DeploymentID] = true
		reason := "not_configured"
		if _, configured := cfg.Deployments[offering.DeploymentID]; configured {
			reason = "private_request"
		}
		out = append(out, RouteExclusion{
			DeploymentID: offering.DeploymentID, Reason: reason,
			Provider: catalog.ProviderForDeployment(compiled, offering.DeploymentID),
		})
	}
	return out
}
