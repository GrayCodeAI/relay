package engine

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/config"
	"github.com/GrayCodeAI/relay/credentials"
)

// The reported savings come from the listed price: nothing is saved where
// nothing is charged, and nothing is claimed where the price isn't known.
func TestCacheSavingsFollowTheListedPrice(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":1000000,"completion_tokens":1,"total_tokens":1000001,"prompt_tokens_details":{"cached_tokens":1000000}}}`))
	}))
	defer server.Close()

	cat := catalog.BootstrapCatalog()
	cat.Provenance.Source = "published"
	for native, pricing := range map[string]catalog.Pricing{"priced": rates(3, 15), "unpriced": {Status: catalog.PricingUnknown}} {
		cat.Models["openai/"+native] = catalog.Model{ID: "openai/" + native, ProviderID: "openai", Name: native}
		cat.Offerings = append(cat.Offerings, catalog.ModelOffering{
			ID: "openai-direct:" + native, CanonicalModelID: "openai/" + native, DeploymentID: "openai-direct", NativeModelID: native, Pricing: pricing,
		})
	}
	cat.Models["ollama/llama"] = catalog.Model{ID: "ollama/llama", ProviderID: "ollama", Name: "llama"}
	cat.Offerings = append(cat.Offerings, catalog.ModelOffering{
		ID: "ollama-local:llama", CanonicalModelID: "ollama/llama", DeploymentID: "ollama-local", NativeModelID: "llama",
		Pricing: catalog.Pricing{Status: catalog.PricingUnknown},
	})
	if err := catalog.WriteCatalogCache(filepath.Join(dir, "model_catalog.json"), &cat); err != nil {
		t.Fatal(err)
	}
	store := &credentials.MapStore{}
	if err := store.Set(ctx, credentials.AccountForEnv("OPENAI_API_KEY"), "synthetic-key-1234567890"); err != nil {
		t.Fatal(err)
	}
	eng, err := New(Options{SecretStore: store, StateDir: dir, CustomGateways: []CustomGateway{{ID: "office", BaseURL: server.URL}}})
	if err != nil {
		t.Fatal(err)
	}
	writeProviderConfigFixture(t, eng.providerConfigPath, &config.ProviderConfig{OpenAIBaseURL: server.URL, OllamaBaseURL: server.URL})

	for _, tt := range []struct {
		provider, model string
		want            float64
	}{
		{"openai", "priced", 2.7},
		{"openai", "unpriced", 0},
		{"ollama", "llama", 0},
		{"office", "priced", 0},
	} {
		eng.ResetCacheTelemetry()
		if _, err := eng.Generate(ctx, GenerateRequest{
			Preference: Preference{PreferredProvider: tt.provider, PreferredModelID: tt.model},
			Messages:   []Message{{Role: "user", Content: "hi"}},
		}); err != nil {
			t.Fatalf("%s/%s: %v", tt.provider, tt.model, err)
		}
		got := eng.CacheTelemetry()
		if got.CacheReadTokens != 1_000_000 || math.Abs(got.EstimatedSavingsUSD-tt.want) > 1e-9 {
			t.Errorf("%s/%s: %d cached tokens are said to save $%.2f, want $%.2f", tt.provider, tt.model, got.CacheReadTokens, got.EstimatedSavingsUSD, tt.want)
		}
	}
}
