package engine

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/config"
	"github.com/GrayCodeAI/relay/credentials"
)

// The address saved for one provider must not receive another one's requests
// and key, not even through a model list that still says so.
func TestAnAddressIsNotUsedForAnotherProvider(t *testing.T) {
	const own = "http://127.0.0.1:1/v1"
	for name, tt := range map[string]struct {
		config     config.ProviderConfig
		deployment string
		listed     []string
	}{
		"Z.AI coding plan":                 {config.ProviderConfig{ZAIBaseURL: own}, "zai_coding-direct", nil},
		"Z.AI coding plan, old model list": {config.ProviderConfig{ZAIBaseURL: own}, "zai_coding-direct", []string{"ZAI_CODING_BASE_URL", "ZAI_BASE_URL"}},
		"Anthropic, old model list":        {config.ProviderConfig{OpenAIBaseURL: own}, "anthropic-direct", []string{"ANTHROPIC_BASE_URL", "OPENAI_BASE_URL"}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, dir, models := context.Background(), t.TempDir(), catalog.SeedCatalog()
			if tt.listed != nil {
				d := models.Deployments[tt.deployment]
				d.EnvFallbacks = append([]catalog.EnvFallback{{Field: "base_url", Env: tt.listed}}, d.EnvFallbacks...)
				models.Deployments[tt.deployment] = d
			}
			if err := catalog.WriteCatalogCache(filepath.Join(dir, "model_catalog.json"), &models); err != nil {
				t.Fatal(err)
			}
			store := &credentials.MapStore{}
			for _, env := range []string{"ZAI_CODING_API_KEY", "ANTHROPIC_API_KEY"} {
				if err := store.Set(ctx, credentials.AccountForEnv(env), "synthetic-key-1234567890"); err != nil {
					t.Fatal(err)
				}
			}
			eng, err := New(Options{SecretStore: store, StateDir: dir})
			if err != nil {
				t.Fatal(err)
			}
			writeProviderConfigFixture(t, eng.providerConfigPath, &tt.config)
			_, state, err := eng.loadRuntimeState(ctx)
			if err != nil {
				t.Fatal(err)
			}
			got, configured := state.Deployments[tt.deployment]
			if !configured || got.BaseURL != "" {
				t.Errorf("requests of %s go to %q (configured: %v), want its own address", tt.deployment, got.BaseURL, configured)
			}
		})
	}
}
