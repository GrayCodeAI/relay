package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/catalog/registry"
	"github.com/GrayCodeAI/relay/config"
	"github.com/GrayCodeAI/relay/credentials"
)

// Both the requests and the model list, with their key, go to the address that
// is saved for a provider.
func TestEveryProviderUsesItsSavedAddress(t *testing.T) {
	for field, provider := range map[string]string{
		"anthropic_base_url": "anthropic", "openai_base_url": "openai", "gemini_base_url": "gemini", "deepseek_base_url": "deepseek",
		"grok_base_url": "grok", "xai_base_url": "grok", "moonshot_base_url": "kimi", "zai_coding_base_url": "zai_coding", "zai_base_url": "zai_payg",
		"xiaomi_mimo_base_url": "xiaomi_mimo_payg", "xiaomi_mimo_payg_base_url": "xiaomi_mimo_payg",
		"minimax_token_plan_base_url": "minimax_token_plan", "minimax_payg_base_url": "minimax_payg",
		"openrouter_base_url": "openrouter", "concentrate_base_url": "concentrate", "opengateway_base_url": "opengateway",
		"stepfun_base_url": "stepfun", "agnes_base_url": "agnes", "fireworks_base_url": "fireworks", "reflection_base_url": "reflection",
		"canopywave_base_url": "canopywave", "poolside_base_url": "poolside", "groq_base_url": "groq", "opencodego_base_url": "opencodego",
		"deployment": "longcat",
	} {
		spec, _ := registry.SpecByProviderID(provider)
		var asked atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			asked.Add(1)
			_, _ = w.Write([]byte(`{"data":[{"id":"some-model"}],"models":[{"name":"models/some-model"}]}`))
		}))
		t.Cleanup(server.Close)
		saved := map[string]config.ProviderConfig{
			"deployment": {Deployments: map[string]config.DeploymentConfig{spec.DeploymentID: {BaseURL: server.URL}}},
		}
		if field != "deployment" {
			var cfg config.ProviderConfig
			if err := json.Unmarshal([]byte(`{"`+field+`":"`+server.URL+`"}`), &cfg); err != nil {
				t.Fatal(err)
			}
			saved[field] = cfg
		}
		for name, cfg := range saved {
			t.Run(provider+" "+name, func(t *testing.T) {
				ctx, dir, models := context.Background(), t.TempDir(), catalog.SeedCatalog()
				if err := catalog.WriteCatalogCache(filepath.Join(dir, "model_catalog.json"), &models); err != nil {
					t.Fatal(err)
				}
				store := &credentials.MapStore{}
				if err := store.Set(ctx, credentials.AccountForEnv(spec.CredentialEnv), "synthetic-key-1234567890"); err != nil {
					t.Fatal(err)
				}
				eng, err := New(Options{SecretStore: store, StateDir: dir})
				if err != nil {
					t.Fatal(err)
				}
				writeProviderConfigFixture(t, eng.providerConfigPath, &cfg)
				_, state, err := eng.loadRuntimeState(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if got := state.Deployments[spec.DeploymentID].BaseURL; got != server.URL {
					t.Errorf("requests go to %q, want the saved %s", got, server.URL)
				}
				asked.Store(0)
				if _, err := eng.RefreshCatalog(ctx, provider); asked.Load() == 0 {
					t.Errorf("the model list was not read from the saved address: %v", err)
				}
			})
		}
	}
}
