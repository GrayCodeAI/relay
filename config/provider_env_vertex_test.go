package config

import "testing"

func TestApplyProviderEnvVertexUsesAnthropicDeployment(t *testing.T) {
	cfg := &ProviderConfig{Deployments: map[string]DeploymentConfig{
		"anthropic-vertex": {ProjectID: "proj-1", Region: "us-east5", Token: "token-1"},
	}}
	env := ApplyProviderEnv(ProviderVertex, cfg, "claude-sonnet-4-5", true, nil)

	if got := env["VERTEX_ACCESS_TOKEN"]; got != "token-1" {
		t.Fatalf("VERTEX_ACCESS_TOKEN = %q", got)
	}
	if got := env["VERTEX_PROJECT_ID"]; got != "proj-1" {
		t.Fatalf("VERTEX_PROJECT_ID = %q", got)
	}
	if got := env["VERTEX_REGION"]; got != "us-east5" {
		t.Fatalf("VERTEX_REGION = %q", got)
	}
	if got := env["VERTEX_MODEL"]; got != "claude-sonnet-4-5" {
		t.Fatalf("VERTEX_MODEL = %q", got)
	}
}

func TestApplyProviderEnvVertexFallsBackToLegacyDeployment(t *testing.T) {
	cfg := &ProviderConfig{Deployments: map[string]DeploymentConfig{
		"gemini-vertex": {ProjectID: "legacy", Region: "europe-west4", Token: "token-2"},
	}}
	env := ApplyProviderEnv(ProviderVertex, cfg, "gemini-2.0-flash", true, nil)

	if got := env["VERTEX_ACCESS_TOKEN"]; got != "token-2" {
		t.Fatalf("VERTEX_ACCESS_TOKEN = %q", got)
	}
	if got := env["VERTEX_PROJECT_ID"]; got != "legacy" {
		t.Fatalf("VERTEX_PROJECT_ID = %q", got)
	}
}

func TestIsProviderConfiguredVertexAcceptsAnthropicDeployment(t *testing.T) {
	cfg := &ProviderConfig{Deployments: map[string]DeploymentConfig{
		"anthropic-vertex": {ProjectID: "proj-1", Region: "us-east5", Token: "token-1"},
	}}
	if !IsProviderConfigured(cfg, ProviderVertex) {
		t.Fatal("vertex with anthropic-vertex credentials should be configured")
	}
}

func TestIsProviderConfiguredVertexAcceptsLegacyDeployment(t *testing.T) {
	cfg := &ProviderConfig{Deployments: map[string]DeploymentConfig{
		"gemini-vertex": {ProjectID: "proj-1", Region: "us-east5", Token: "token-1"},
	}}
	if !IsProviderConfigured(cfg, ProviderVertex) {
		t.Fatal("vertex with legacy gemini-vertex credentials should be configured")
	}
}
