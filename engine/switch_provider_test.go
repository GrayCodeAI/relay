package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/config"
	"github.com/GrayCodeAI/relay/credentials"
)

// The saved model belongs to the provider that was chosen before, so it must
// not keep the requests there after the user switched.
func TestRequestsGoToTheProviderSwitchedTo(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	cat := catalog.BootstrapCatalog()
	cat.Provenance.Source = "published"
	store, asked := &credentials.MapStore{}, ""
	serve := func(name string) string {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			asked = name
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
		}))
		t.Cleanup(server.Close)
		return server.URL
	}
	for _, provider := range []string{"openai", "groq"} {
		id, deployment := provider+"/model-of-"+provider, provider+"-direct"
		cat.Models[id] = catalog.Model{ID: id, ProviderID: provider, Name: "Model"}
		cat.Offerings = append(cat.Offerings, catalog.ModelOffering{
			ID: deployment + ":model-of-" + provider, CanonicalModelID: id, DeploymentID: deployment,
			NativeModelID: "model-of-" + provider, Pricing: catalog.Pricing{Status: catalog.PricingUnknown},
		})
	}
	for _, env := range []string{"OPENAI_API_KEY", "GROQ_API_KEY"} {
		if err := store.Set(ctx, credentials.AccountForEnv(env), "synthetic-key-1234567890"); err != nil {
			t.Fatal(err)
		}
	}
	if err := catalog.WriteCatalogCache(filepath.Join(dir, "model_catalog.json"), &cat); err != nil {
		t.Fatal(err)
	}
	eng, err := New(Options{SecretStore: store, StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	writeProviderConfigFixture(t, eng.providerConfigPath, &config.ProviderConfig{
		OpenAIBaseURL: serve("openai"), GroqBaseURL: serve("groq"), OllamaBaseURL: "http://127.0.0.1:1", OllamaModel: "llama",
	})

	ask := func() error {
		asked = ""
		_, err := eng.Generate(ctx, GenerateRequest{Messages: []Message{{Role: "user", Content: "hi"}}})
		return err
	}
	switchTo := func(t *testing.T, provider string) {
		t.Helper()
		if err := eng.SetActiveProvider(ctx, provider); err != nil {
			t.Fatal(err)
		}
		if got := eng.EffectiveSelection(ctx, SelectionOptions{}); got.Provider != provider || got.Model != provider+"/model-of-"+provider {
			t.Errorf("after switching to %s the selection is %s with %q", provider, got.Provider, got.Model)
		}
		if err := ask(); err != nil || asked != provider {
			t.Errorf("after switching to %s the request went to %q: %v", provider, asked, err)
		}
	}
	t.Run("no model saved", func(t *testing.T) { switchTo(t, "openai") })
	t.Run("a model of another provider saved", func(t *testing.T) {
		if err := eng.SetSelection(ctx, "openai", "model-of-openai"); err != nil {
			t.Fatal(err)
		}
		switchTo(t, "groq")
		switchTo(t, "openai")
	})
	t.Run("a local provider", func(t *testing.T) {
		if err := eng.SetActiveProvider(ctx, "ollama"); err != nil {
			t.Fatal(err)
		}
		if err := ask(); err == nil || asked != "" {
			t.Errorf("a prompt for the local provider went to %q: %v", asked, err)
		}
	})
}
