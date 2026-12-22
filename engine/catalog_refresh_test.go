package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/config"
	"github.com/GrayCodeAI/relay/credentials"
)

// Asking one provider for its models must not change what the others offer.
func TestARefreshKeepsTheModelsOfOtherProviders(t *testing.T) {
	published := catalog.BootstrapCatalog()
	published.Provenance.Source = "published"
	published.Models["anthropic/claude-new"] = catalog.Model{ID: "anthropic/claude-new", ProviderID: "anthropic", Name: "Claude New"}
	published.Offerings = []catalog.ModelOffering{{
		ID: "anthropic-direct:claude-new", CanonicalModelID: "anthropic/claude-new", DeploymentID: "anthropic-direct",
		NativeModelID: "claude-new", Pricing: catalog.Pricing{Status: catalog.PricingUnknown},
	}}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(published) }))
	defer remote.Close()
	groq := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"llama-new"}]}`))
	}))
	defer groq.Close()

	for name, provider := range map[string]string{"every provider": "", "one provider": "groq"} {
		t.Run(name, func(t *testing.T) {
			ctx, dir := context.Background(), t.TempDir()
			if err := catalog.WriteCatalogCache(filepath.Join(dir, "model_catalog.json"), &published); err != nil {
				t.Fatal(err)
			}
			store := &credentials.MapStore{}
			if err := store.Set(ctx, credentials.AccountForEnv("GROQ_API_KEY"), "groq-synthetic-key-1234567890"); err != nil {
				t.Fatal(err)
			}
			eng, err := New(Options{SecretStore: store, StateDir: dir, RemoteCatalogURL: remote.URL})
			if err != nil {
				t.Fatal(err)
			}
			writeProviderConfigFixture(t, eng.providerConfigPath, &config.ProviderConfig{GroqBaseURL: groq.URL})
			if _, err := eng.RefreshCatalog(ctx, provider); err != nil {
				t.Fatal(err)
			}
			compiled, err := eng.loadCatalog(ctx, true)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, offering := range compiled.Catalog.Offerings {
				got = append(got, offering.ID)
			}
			slices.Sort(got)
			if want := []string{"anthropic-direct:claude-new", "groq-direct:llama-new"}; !slices.Equal(got, want) {
				t.Errorf("after the refresh the model list offers\n%q, want\n%q", got, want)
			}
		})
	}
}
