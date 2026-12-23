package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/config"
	"github.com/GrayCodeAI/relay/credentials"
)

// The published list and a provider's API may name the same model differently.
// The model a user chose must keep working whichever of them answers.
func TestAChosenModelStillWorksAfterARefresh(t *testing.T) {
	listing := func(id string) *catalog.Catalog {
		cat := catalog.BootstrapCatalog()
		cat.Provenance.Source = "published"
		cat.Models["xai/other"] = catalog.Model{ID: "xai/other", ProviderID: "xai", Name: "Other"}
		cat.Offerings = []catalog.ModelOffering{{
			ID: "grok-direct:other", CanonicalModelID: "xai/other", DeploymentID: "grok-direct",
			NativeModelID: "other", Pricing: catalog.Pricing{Status: catalog.PricingUnknown},
		}}
		if id != "" {
			cat.Models[id] = catalog.Model{ID: id, ProviderID: "xai", Name: "Grok New"}
			cat.Offerings = append(cat.Offerings, catalog.ModelOffering{
				ID: "grok-direct:grok-new", CanonicalModelID: id, DeploymentID: "grok-direct",
				NativeModelID: "grok-new", Pricing: catalog.Pricing{Status: catalog.PricingUnknown},
			})
		}
		return &cat
	}
	var asked string
	listDown := false
	grok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if listDown {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"grok-new"},{"id":"other"}]}`))
			return
		}
		var request struct{ Model string }
		_ = json.NewDecoder(r.Body).Decode(&request)
		asked = request.Model
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer grok.Close()

	for _, tt := range []struct {
		name            string
		before, after   string // the model's id in the published list
		chosen, refresh string
		listDown        bool
	}{
		{"full refresh", "xai/grok-new", "xai/grok-new", "xai/grok-new", "", false},
		{"refresh of the provider", "xai/grok-new", "xai/grok-new", "xai/grok-new", "grok", false},
		{"chosen when only the provider listed it", "", "xai/grok-new", "grok/grok-new", "", false},
		{"no longer published", "xai/grok-new", "", "xai/grok-new", "", false},
		{"renamed", "xai/grok-new", "xai/grok-new-1", "xai/grok-new", "", false},
		{"renamed while the provider is down", "xai/grok-new", "xai/grok-new-1", "xai/grok-new", "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			asked, listDown = "", tt.listDown
			ctx, dir := context.Background(), t.TempDir()
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(listing(tt.after))
			}))
			defer remote.Close()
			if err := catalog.WriteCatalogCache(filepath.Join(dir, "model_catalog.json"), listing(tt.before)); err != nil {
				t.Fatal(err)
			}
			store := &credentials.MapStore{}
			if err := store.Set(ctx, credentials.AccountForEnv("XAI_API_KEY"), "xai-synthetic-key-1234567890"); err != nil {
				t.Fatal(err)
			}
			eng, err := New(Options{SecretStore: store, StateDir: dir, RemoteCatalogURL: remote.URL})
			if err != nil {
				t.Fatal(err)
			}
			writeProviderConfigFixture(t, eng.providerConfigPath, &config.ProviderConfig{
				ActiveProvider: "grok", ActiveModel: tt.chosen, GrokBaseURL: grok.URL,
			})
			if _, err := eng.RefreshCatalog(ctx, tt.refresh); err != nil {
				t.Fatal(err)
			}
			_, err = eng.Generate(ctx, GenerateRequest{Messages: []Message{{Role: "user", Content: "hi"}}})
			if err != nil || asked != "grok-new" {
				t.Errorf("the provider was asked for %q: %v", asked, err)
			}
		})
	}
}
