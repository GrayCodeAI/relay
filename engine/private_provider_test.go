package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/config"
	"github.com/GrayCodeAI/relay/credentials"
)

// enginePreferring returns an engine whose saved selection is provider and
// model, with a working OpenAI key beside it.
func enginePreferring(t *testing.T, provider, model string, custom ...CustomGateway) *Engine {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	seed := catalog.SeedCatalog()
	if err := catalog.WriteCatalogCache(filepath.Join(dir, "model_catalog.json"), &seed); err != nil {
		t.Fatal(err)
	}
	store := &credentials.MapStore{}
	if err := store.Set(ctx, credentials.AccountForEnv("OPENAI_API_KEY"), "openai-synthetic-key-1234567890"); err != nil {
		t.Fatal(err)
	}
	eng, err := New(Options{SecretStore: store, StateDir: dir, CustomGateways: custom})
	if err != nil {
		t.Fatal(err)
	}
	// Written as saved: SetSelection refuses a model the catalog doesn't list
	// now, but one saved earlier can drop out of a refreshed catalog.
	writeProviderConfigFixture(t, eng.providerConfigPath, &config.ProviderConfig{ActiveProvider: provider, ActiveModel: model})
	return eng
}

func TestResolveKeepsPromptsOnTheSavedPrivateProvider(t *testing.T) {
	eng := enginePreferring(t, "ollama", "my-local-model:latest")
	for name, req := range map[string]Requirements{
		"no requirements": {},
		"tools":           {Tools: true},
		"context":         {MinimumContext: 1000},
	} {
		t.Run(name, func(t *testing.T) {
			route, err := eng.Resolve(context.Background(), SelectionRequest{Requirements: req})
			if err == nil && route.Provider != "ollama" {
				t.Fatalf("a request for the local provider was routed to %q (%s)", route.Provider, route.Model)
			}
			if err == nil && name != "no requirements" {
				t.Fatalf("no local model is known to fit, yet it resolved to %+v", route)
			}
		})
	}
}

func TestEffectiveSelectionKeepsTheSavedPrivateProvider(t *testing.T) {
	private := CustomGateway{ID: "private", BaseURL: "https://private.example.test/v1", CredentialEnv: "PRIVATE_KEY", DefaultModel: "m"}
	for name, eng := range map[string]*Engine{
		"local":  enginePreferring(t, "ollama", "my-local-model:latest"),
		"custom": enginePreferring(t, "private", "m", private),
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			saved := eng.ActiveSelection(ctx)
			got := eng.EffectiveSelection(ctx, SelectionOptions{})
			if got.Provider != saved.Provider || got.Model != saved.Model {
				t.Fatalf("saved %s/%s was replaced by %s/%s", saved.Provider, saved.Model, got.Provider, got.Model)
			}
		})
	}
}

func TestEffectiveSelectionReportsAReplacedProvider(t *testing.T) {
	eng := enginePreferring(t, "anthropic", "claude-opus-4-6")
	got := eng.EffectiveSelection(context.Background(), SelectionOptions{})
	if got.Provider != "openai" || got.ReplacedProvider != "anthropic" {
		t.Fatalf("got %+v, want openai standing in for anthropic", got)
	}
}

func TestResolveSendsANamedModelToAProviderThatServesIt(t *testing.T) {
	eng := enginePreferring(t, "ollama", "my-local-model:latest")
	route, err := eng.Resolve(context.Background(), SelectionRequest{Preference: Preference{PreferredModelID: "openai/gpt-4o"}})
	if err != nil {
		t.Fatal(err)
	}
	if route.Provider != "openai" {
		t.Fatalf("openai/gpt-4o was routed to %q", route.Provider)
	}
}

// A local server that fails must not have its prompt retried on a cloud
// provider offering the same model.
func TestAFailingLocalProviderDoesNotFallBackToTheCloud(t *testing.T) {
	for name, configured := range map[string]bool{"local server failing": true, "local server not configured": false} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			var local, cloud atomic.Int32
			localServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				local.Add(1)
				http.Error(w, `{"error":{"message":"down"}}`, http.StatusServiceUnavailable)
			}))
			defer localServer.Close()
			cloudServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				cloud.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"from the cloud"},"finish_reason":"stop"}]}`))
			}))
			defer cloudServer.Close()

			dir := t.TempDir()
			seed := catalog.SeedCatalog()
			seed.Offerings = append(seed.Offerings, catalog.ModelOffering{
				ID: "ollama-local:gpt-4o", CanonicalModelID: "openai/gpt-4o", DeploymentID: "ollama-local",
				NativeModelID: "gpt-4o", Pricing: catalog.Pricing{Status: catalog.PricingUnknown},
			})
			if err := catalog.WriteCatalogCache(filepath.Join(dir, "model_catalog.json"), &seed); err != nil {
				t.Fatal(err)
			}
			store := &credentials.MapStore{}
			secrets := map[string]string{"OPENAI_API_KEY": "openai-synthetic-key-1234567890"}
			if configured {
				secrets["OLLAMA_BASE_URL"] = localServer.URL + "/v1"
			}
			for env, value := range secrets {
				if err := store.Set(ctx, credentials.AccountForEnv(env), value); err != nil {
					t.Fatal(err)
				}
			}
			eng, err := New(Options{SecretStore: store, StateDir: dir})
			if err != nil {
				t.Fatal(err)
			}
			saved := &config.ProviderConfig{
				ActiveProvider: "ollama", ActiveModel: "openai/gpt-4o",
				Deployments: map[string]config.DeploymentConfig{"openai-direct": {BaseURL: cloudServer.URL + "/v1"}},
			}
			writeProviderConfigFixture(t, eng.providerConfigPath, saved)
			ask := func(p Preference) error {
				reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
				defer cancel()
				_, err := eng.Generate(reqCtx, GenerateRequest{Messages: []Message{{Role: "user", Content: "secret"}}, Preference: p})
				return err
			}

			// The cloud server is reachable when it is the one asked for.
			if err := ask(Preference{PreferredProvider: "openai", PreferredModelID: "openai/gpt-4o"}); err != nil && cloud.Load() == 0 {
				t.Fatalf("test setup: the cloud provider can't be reached: %v", err)
			}
			local.Store(0)
			cloud.Store(0)
			if err := ask(Preference{}); err == nil {
				t.Error("want an error from the failing local provider")
			}
			if got := cloud.Load(); got != 0 {
				t.Errorf("the prompt reached the cloud provider %d times", got)
			}
			if configured && local.Load() == 0 {
				t.Error("the local provider was never asked")
			}
		})
	}
}
