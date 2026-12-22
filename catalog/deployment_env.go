package catalog

import (
	"slices"
	"strings"

	"github.com/GrayCodeAI/relay/catalog/registry"
)

// extraDeploymentEnvFallbacks are env fallbacks for deployments that have no
// corresponding ProviderSpec (proxy/gateway deployments like Bedrock, Vertex, Azure).
// All provider-spec-derived deployments come from registry.DeploymentEnvFallbacks.
var extraDeploymentEnvFallbacks = map[string][]EnvFallback{
	"anthropic-bedrock": {
		{Field: "access_key_id", Env: []string{"AWS_ACCESS_KEY_ID"}},
		{Field: "secret_access_key", Env: []string{"AWS_SECRET_ACCESS_KEY"}},
		{Field: "session_token", Env: []string{"AWS_SESSION_TOKEN"}},
		{Field: "region", Env: []string{"AWS_REGION", "AWS_DEFAULT_REGION"}},
	},
	"anthropic-vertex": {
		{Field: "project_id", Env: []string{"VERTEX_PROJECT_ID"}},
		{Field: "region", Env: []string{"VERTEX_REGION"}},
		{Field: "token", Env: []string{"VERTEX_ACCESS_TOKEN", "GOOGLE_OAUTH_ACCESS_TOKEN"}},
	},
	"openai-azure": {
		{Field: "api_key", Env: []string{"AZURE_OPENAI_API_KEY"}},
		{Field: "endpoint", Env: []string{"AZURE_OPENAI_ENDPOINT"}},
		{Field: "api_version", Env: []string{"AZURE_OPENAI_API_VERSION"}},
	},
	"gemini-vertex": {
		{Field: "project_id", Env: []string{"VERTEX_PROJECT_ID"}},
		{Field: "region", Env: []string{"VERTEX_REGION"}},
		{Field: "token", Env: []string{"VERTEX_ACCESS_TOKEN", "GOOGLE_OAUTH_ACCESS_TOKEN"}},
	},
}

// DefaultDeploymentEnvFallbacks seeds env_fallbacks per deployment until the published catalog includes them.
var DefaultDeploymentEnvFallbacks = func() map[string][]EnvFallback {
	result := make(map[string][]EnvFallback, len(registry.DeploymentEnvFallbacks())+len(extraDeploymentEnvFallbacks))
	// Cloud/platform deployments ship richer, field-specific fallbacks (access
	// keys, regions, tokens, ...) in extraDeploymentEnvFallbacks. Apply them
	// first so the registry's coarse, single-field fallbacks cannot shadow
	// them.
	for id, fbs := range extraDeploymentEnvFallbacks {
		copied := make([]EnvFallback, len(fbs))
		copy(copied, fbs)
		result[id] = copied
	}
	for id, fbs := range registry.DeploymentEnvFallbacks() {
		if _, ok := result[id]; ok {
			// Keep the cloud-specific fallbacks; do not overwrite with the
			// registry's coarse-grained view.
			continue
		}
		var converted []EnvFallback
		for _, fb := range fbs {
			converted = append(converted, EnvFallback{Field: fb.Field, Env: fb.Env})
		}
		result[id] = converted
	}
	// Propagate Z.AI regions through engine/deployment state instead of
	// relying on process env alone.
	for _, id := range []string{"zai_payg-direct", "zai_coding-direct"} {
		fbs, ok := result[id]
		if !ok {
			continue
		}
		hasRegion := false
		for _, fb := range fbs {
			if fb.Field == "region" {
				hasRegion = true
				break
			}
		}
		if hasRegion {
			continue
		}
		env := "ZAI_REGION"
		if strings.Contains(id, "coding") {
			env = "ZAI_CODING_REGION"
		}
		result[id] = append(fbs, EnvFallback{Field: "region", Env: []string{env}})
	}
	return result
}()

// EnsureDeploymentEnvFallbacks fills missing env_fallbacks from the embedded seed.
// Published catalogs with env_fallbacks set are left unchanged, except that a
// deployment never falls back to another provider's key or address: model lists
// saved by older versions sent the OpenAI key to Ollama and Azure addresses.
func EnsureDeploymentEnvFallbacks(c *Catalog) {
	if c == nil || c.Deployments == nil {
		return
	}
	for id, dep := range c.Deployments {
		if len(dep.EnvFallbacks) == 0 {
			if fb, ok := DefaultDeploymentEnvFallbacks[id]; ok {
				dep.EnvFallbacks = fb
				c.Deployments[id] = dep
			}
			continue
		}
		if own, found := withoutForeignEnv(id, dep.EnvFallbacks); found {
			dep.EnvFallbacks = own
			c.Deployments[id] = dep
		}
	}
}

// withoutForeignEnv drops the variables that hold the key or address of a
// provider other than the deployment's, and reports whether there were any.
func withoutForeignEnv(deploymentID string, fallbacks []EnvFallback) ([]EnvFallback, bool) {
	found := false
	own := slices.Clone(fallbacks)
	for i := range own {
		own[i].Env = slices.DeleteFunc(slices.Clone(own[i].Env), func(env string) bool {
			foreign := isForeignEnv(deploymentID, env)
			found = found || foreign
			return foreign
		})
	}
	return own, found
}

func isForeignEnv(deploymentID, env string) bool {
	if slices.Contains(EnvVarsForDeployment(deploymentID), env) {
		return false
	}
	owner, isKey := registry.SpecByEnvVar(env)
	return isKey && owner.DeploymentID != deploymentID ||
		slices.ContainsFunc(registry.All(), func(spec registry.ProviderSpec) bool { return slices.Contains(spec.BaseURLEnv, env) })
}

// DiscoveryEnvKeysFromCatalog returns env var names needed for catalog discovery
// (API keys, base URLs) from deployment env_fallbacks in the compiled catalog.
func DiscoveryEnvKeysFromCatalog(compiled *CompiledCatalog) []string {
	if compiled == nil || compiled.Catalog == nil {
		return nil
	}
	seen := map[string]bool{}
	var keys []string
	add := func(k string) {
		if k == "" || seen[k] {
			return
		}
		seen[k] = true
		keys = append(keys, k)
	}
	for _, dep := range compiled.Catalog.Deployments {
		for _, fb := range dep.EnvFallbacks {
			for _, env := range fb.Env {
				add(env)
			}
		}
	}
	return keys
}

// EnvVarsForDeployment returns env var names for a deployment ID from the seed catalog.
func EnvVarsForDeployment(deploymentID string) []string {
	fb, ok := DefaultDeploymentEnvFallbacks[deploymentID]
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, f := range fb {
		for _, env := range f.Env {
			if env != "" && !seen[env] {
				seen[env] = true
				out = append(out, env)
			}
		}
	}
	return out
}
