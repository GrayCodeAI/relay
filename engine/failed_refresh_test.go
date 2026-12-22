package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/config"
	"github.com/GrayCodeAI/relay/credentials"
)

// Published models come from the remote list, a provider's own ones from its
// API. When only one of the two answers, the models of the other must stay.
func TestAFailedRefreshKeepsTheListedModels(t *testing.T) {
	list := func(models ...string) *catalog.Catalog {
		cat := catalog.BootstrapCatalog()
		cat.Provenance.Source = "published"
		for _, model := range models {
			provider, deployment, id := "anthropic", "anthropic-direct", "anthropic/"+model
			if model == "llama-new" {
				provider, deployment, id = "groq", "groq-direct", "groq/"+model
			}
			cat.Models[id] = catalog.Model{ID: id, ProviderID: provider, Name: model}
			cat.Aliases[model] = id
			cat.Offerings = append(cat.Offerings, catalog.ModelOffering{
				ID: deployment + ":" + model, CanonicalModelID: id, DeploymentID: deployment,
				NativeModelID: model, Pricing: catalog.Pricing{Status: catalog.PricingUnknown},
			})
		}
		return &cat
	}
	remoteDown, groqDown := false, false
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if remoteDown {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(list("claude-new"))
	}))
	defer remote.Close()
	groq := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if groqDown {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"llama-new"}]}`))
	}))
	defer groq.Close()

	for _, tt := range []struct {
		name                 string
		remoteDown, groqDown bool
		wantErr              bool
	}{
		{"both answer", false, false, false},
		{"the provider is down", false, true, false},
		{"the published list is down", true, false, false},
		{"both are down", true, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			remoteDown, groqDown = tt.remoteDown, tt.groqDown
			ctx, dir := context.Background(), t.TempDir()
			if err := catalog.WriteCatalogCache(filepath.Join(dir, "model_catalog.json"), list("claude-new", "llama-new")); err != nil {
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
			if _, err := eng.RefreshCatalog(ctx, ""); (err != nil) != tt.wantErr || err != nil && !strings.Contains(err.Error(), "503") {
				t.Errorf("RefreshCatalog = %v, want the cause of a failure: %v", err, tt.wantErr)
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
				t.Errorf("the model list now offers %q, want %q", got, want)
			}
		})
	}
}
