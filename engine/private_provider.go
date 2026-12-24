package engine

import (
	"fmt"
	"strings"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/catalog/registry"
	"github.com/GrayCodeAI/relay/config"
)

// isPrivateProvider reports whether requests for providerID must not move to
// another provider unless the caller names one: a provider on the user's own
// machine, one the host defined (CustomGateways), or one Relay doesn't know,
// such as a custom gateway the host no longer defines.
func (e *Engine) isPrivateProvider(providerID string) bool {
	providerID = NormalizeProviderID(providerID)
	if providerID == "" {
		return false
	}
	if _, custom := e.customGateway(providerID); custom {
		return true
	}
	spec, known := registry.SpecByProviderID(providerID)
	return !known || spec.IsLocal
}

// providerOffering returns the provider that serves modelID, preferring
// current when it is one of them; "" when the catalog doesn't know the model.
func providerOffering(compiled *catalog.CompiledCatalog, modelID, current string) string {
	if compiled == nil {
		return ""
	}
	if canonical, ok := compiled.CanonicalModelForAliasOrID(modelID); ok {
		for _, offering := range compiled.OfferingsByCanonicalModel[canonical] {
			deployment := compiled.DeploymentsByID[offering.DeploymentID]
			if NormalizeProviderID(deployment.ProviderID) == NormalizeProviderID(current) {
				return current
			}
		}
	}
	if provider := catalog.GatewayForModel(compiled, modelID); provider != "" {
		return provider
	}
	return catalog.ProviderForModel(compiled, modelID)
}

// keepOnlyProvider leaves cfg just the deployments of providerID, so the
// deployment router can't fall back to anyone else's.
func keepOnlyProvider(cfg *config.ProviderConfig, compiled *catalog.CompiledCatalog, providerID string) error {
	own := make(map[string]config.DeploymentConfig, 1)
	for id, deployment := range cfg.Deployments {
		if NormalizeProviderID(compiled.DeploymentsByID[id].ProviderID) == NormalizeProviderID(providerID) {
			own[id] = deployment
		}
	}
	if len(own) == 0 {
		return &Error{
			Code: ErrorCredentialMissing, Operation: "resolve_transport", Provider: strings.TrimSpace(providerID),
			Message: fmt.Sprintf("relay engine: provider %q is not configured, and its requests are not sent to another provider", providerID),
		}
	}
	cfg.Deployments = own
	return nil
}
