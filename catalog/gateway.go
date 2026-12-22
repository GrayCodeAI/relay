package catalog

import (
	"strings"

	"github.com/GrayCodeAI/relay/catalog/registry"
)

// IsSetupGateway reports whether id is a registered API-key gateway (not an aggregator owner slug).
func IsSetupGateway(providerID string) bool {
	providerID = CanonicalProviderID(providerID)
	if providerID == "" {
		return false
	}
	_, ok := registry.SpecByProviderID(providerID)
	return ok
}

// GatewayForModel returns the setup gateway that serves a model (e.g. openrouter for openrouter/auto).
func GatewayForModel(compiled *CompiledCatalog, modelID string) string {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return ""
	}
	if prefix, _, ok := strings.Cut(modelID, "/"); ok && IsSetupGateway(prefix) {
		return CanonicalProviderID(prefix)
	}
	if compiled == nil {
		return ""
	}
	canonical, ok := compiled.CanonicalModelForAliasOrID(modelID)
	if !ok {
		return ""
	}
	for _, offering := range compiled.OfferingsByCanonicalModel[canonical] {
		dep, ok := compiled.DeploymentsByID[offering.DeploymentID]
		if !ok {
			continue
		}
		gw := CanonicalProviderID(dep.ProviderID)
		if IsSetupGateway(gw) {
			return gw
		}
	}
	if m, ok := compiled.ModelsByID[canonical]; ok {
		gw := CanonicalProviderID(m.ProviderID)
		if IsSetupGateway(gw) {
			return gw
		}
	}
	return ""
}

// ProviderForDeployment returns the provider a user chooses to use a
// deployment. The catalog files a cloud platform's deployment under the maker
// of its models, such as Bedrock's under "anthropic".
func ProviderForDeployment(compiled *CompiledCatalog, deploymentID string) string {
	if spec, ok := registry.SpecByDeploymentID(deploymentID); ok {
		return spec.ProviderID
	}
	if deploymentID == "gemini-vertex" { // the second deployment of "vertex"
		return "vertex"
	}
	if compiled == nil {
		return ""
	}
	return compiled.DeploymentsByID[deploymentID].ProviderID
}
