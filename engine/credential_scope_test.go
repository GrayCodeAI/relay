package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/config"
	"github.com/GrayCodeAI/relay/credentials"
)

// The OpenAI key must never be sent to an Ollama or Azure address, not even by
// a model list that an older Relay saved.
func TestTheOpenAIKeyIsNotSentToOtherProviders(t *testing.T) {
	const key, model = "openai-synthetic-key-1234567890", "openai/gpt-4o"
	for provider, deployment := range map[string]string{"ollama": "ollama-local", "azure": "openai-azure"} {
		for name, fromOlderVersion := range map[string]bool{"new model list": false, "model list of an older version": true} {
			t.Run(provider+", "+name, func(t *testing.T) {
				ctx := context.Background()
				var otherCalls atomic.Int32
				answer := func(w http.ResponseWriter) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`))
				}
				other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					otherCalls.Add(1)
					if r.Header.Get("Authorization") == "Bearer "+key || r.Header.Get("Api-Key") == key {
						t.Errorf("%s received the OpenAI key", provider)
					}
					answer(w)
				}))
				defer other.Close()
				openAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { answer(w) }))
				defer openAI.Close()

				dir := t.TempDir()
				seed := catalog.SeedCatalog()
				if provider == "ollama" {
					seed.Offerings = append(seed.Offerings, catalog.ModelOffering{
						ID: "ollama-local:gpt-4o", CanonicalModelID: model, DeploymentID: deployment,
						NativeModelID: "gpt-4o", Pricing: catalog.Pricing{Status: catalog.PricingUnknown},
					})
				}
				if fromOlderVersion {
					d := seed.Deployments[deployment]
					d.EnvFallbacks = append([]catalog.EnvFallback{{Field: "api_key", Env: []string{"OPENAI_API_KEY"}}}, d.EnvFallbacks...)
					seed.Deployments[deployment] = d
				}
				if err := catalog.WriteCatalogCache(filepath.Join(dir, "model_catalog.json"), &seed); err != nil {
					t.Fatal(err)
				}
				store := &credentials.MapStore{}
				if err := store.Set(ctx, credentials.AccountForEnv("OPENAI_API_KEY"), key); err != nil {
					t.Fatal(err)
				}
				eng, err := New(Options{SecretStore: store, StateDir: dir})
				if err != nil {
					t.Fatal(err)
				}
				writeProviderConfigFixture(t, eng.providerConfigPath, &config.ProviderConfig{
					OpenAIBaseURL: openAI.URL + "/v1", OllamaBaseURL: other.URL,
					Deployments: map[string]config.DeploymentConfig{"openai-azure": {
						Endpoint: other.URL, ModelMappings: map[string]string{model: "my-gpt-4o"},
					}},
				})
				// Enough requests to reach every deployment that shares the work.
				for range 20 {
					if _, err := eng.Generate(ctx, GenerateRequest{
						Messages:   []Message{{Role: "user", Content: "hi"}},
						Preference: Preference{PreferredProvider: provider, PreferredModelID: model},
					}); err != nil {
						t.Fatal(err)
					}
				}
				if provider == "ollama" && otherCalls.Load() != 20 {
					t.Errorf("Ollama needs no key, but served only %d of 20 requests", otherCalls.Load())
				}
			})
		}
	}
}
