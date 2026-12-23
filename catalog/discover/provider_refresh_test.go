package discover_test

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/catalog/discover"
)

func TestRefreshProvider_MergesLiveModelsIntoCache(t *testing.T) {
	body, err := os.ReadFile("../live/testdata/canopywave_models.json")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	// RefreshProvider writes the default cache, which must not be the user's.
	cachePath := filepath.Join(t.TempDir(), "model_catalog.json")
	t.Setenv("RELAY_MODEL_CATALOG_PATH", cachePath)
	base := catalog.SeedCatalog()
	if err := catalog.WriteCatalogCache(cachePath, &base); err != nil {
		t.Fatal(err)
	}

	result, err := discover.RefreshProvider(context.Background(), "canopywave", catalog.Credentials{APIKeys: map[string]string{
		"CANOPYWAVE_API_KEY":  "test-key-12345678",
		"CANOPYWAVE_BASE_URL": srv.URL,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil || result.Compiled == nil {
		t.Fatal("expected compiled catalog")
	}
	if result.CachePath != cachePath {
		t.Fatalf("wrote %s, want %s", result.CachePath, cachePath)
	}
	entries := catalog.ModelEntriesForProvider(result.Compiled, "canopywave")
	if len(entries) != 2 {
		t.Fatalf("expected 2 canopywave models, got %d", len(entries))
	}
	if len(entries[0].LiveMetadata) == 0 {
		t.Fatal("expected live metadata on cached offering")
	}
}

func TestAnOldListTakesTheModelsOfANewerProvider(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			_, _ = w.Write([]byte(`{"models": [{"name": "qwen3-coder:latest"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"capabilities": ["tools"]}`))
	}))
	defer srv.Close()

	// Saved when there was one provider with one protocol.
	cachePath := filepath.Join(t.TempDir(), "model_catalog.json")
	old := catalog.SeedCatalog()
	maps.DeleteFunc(old.Deployments, func(id string, _ catalog.Deployment) bool { return id != "openai-direct" })
	maps.DeleteFunc(old.Protocols, func(id string, _ catalog.Protocol) bool { return id != "openai-chat-completions" })
	old.Offerings = slices.DeleteFunc(old.Offerings, func(o catalog.ModelOffering) bool { return o.DeploymentID != "openai-direct" })
	old.OfferingTemplates = nil
	if err := catalog.WriteCatalogCache(cachePath, &old); err != nil {
		t.Fatal(err)
	}

	result, err := discover.RefreshProviderWithOptions(context.Background(), "ollama", discover.ProviderRefreshOptions{
		Credentials: catalog.Credentials{APIKeys: map[string]string{"OLLAMA_BASE_URL": srv.URL}},
		CachePath:   cachePath, DisableCredentialFallback: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if entries := catalog.ModelEntriesForProvider(result.Compiled, "ollama"); len(entries) != 1 || entries[0].ID != "qwen3-coder:latest" {
		t.Fatalf("models of Ollama = %+v", entries)
	}
}

func TestRefreshProvider_QualifiesUnpricedConcentrateModelIDs(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			t.Errorf("request path = %q, want /models", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{
			"data": [{
				"id": "claude-fable-5",
				"display_name": "Claude Fable 5",
				"owned_by": "anthropic",
				"max_input_tokens": 200000,
				"max_tokens": 8192
			}]
		}`))
	}))
	defer srv.Close()

	cachePath := filepath.Join(t.TempDir(), "model_catalog.json")
	base := catalog.SeedCatalog()
	if err := catalog.WriteCatalogCache(cachePath, &base); err != nil {
		t.Fatal(err)
	}

	result, err := discover.RefreshProviderWithOptions(context.Background(), "concentrate", discover.ProviderRefreshOptions{
		Credentials: catalog.Credentials{APIKeys: map[string]string{
			"CONCENTRATE_API_KEY":  "test-key-12345678",
			"CONCENTRATE_BASE_URL": srv.URL,
		}},
		CachePath:                 cachePath,
		DisableCredentialFallback: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil || result.Compiled == nil {
		t.Fatal("expected compiled catalog")
	}
	const canonicalID = "concentrate/claude-fable-5"
	if _, ok := result.Compiled.ModelsByID[canonicalID]; !ok {
		t.Fatalf("compiled catalog is missing canonical model %q", canonicalID)
	}
	if got, ok := catalog.CanonicalModelForProviderNative(result.Compiled, "concentrate", "claude-fable-5"); !ok || got != canonicalID {
		t.Fatalf("native model mapping = %q, %v; want %q, true", got, ok, canonicalID)
	}
}
