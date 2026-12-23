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

// Many providers list only the ids of their models. What the published list
// knows about them must not turn into "unknown", nor into what a gateway that
// resells the same model says.
func TestARefreshKeepsWhatIsKnownAboutAModel(t *testing.T) {
	published := catalog.BootstrapCatalog()
	published.Provenance.Source = "published"
	for id, deployment := range map[string]string{
		"groq/llama-new": "groq-direct", "groq/llama-big": "groq-direct", "openai/gpt-new": "openai-direct", "google/gemini-new": "gemini-direct",
	} {
		provider, native, _ := strings.Cut(id, "/")
		published.Models[id] = catalog.Model{ID: id, ProviderID: provider, Name: "Published name", ContextWindow: 32_000, MaxOutput: 4_000}
		published.Offerings = append(published.Offerings, catalog.ModelOffering{
			ID: deployment + ":" + native, CanonicalModelID: id, DeploymentID: deployment, NativeModelID: native,
			Capabilities: catalog.CapabilitySet{FunctionCalling: catalog.CapabilitySupported},
			Pricing: catalog.Pricing{
				Status: catalog.PricingKnown, Currency: "USD", RatesPer1M: map[string]float64{"input_tokens": 3, "output_tokens": 15},
			},
		})
	}
	serve := func(answer string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(answer)) }))
	}
	encoded, err := json.Marshal(published)
	if err != nil {
		t.Fatal(err)
	}
	remote := serve(string(encoded))
	defer remote.Close()
	groq := serve(`{"data":[{"id":"llama-new"},{"id":"llama-big","context_window":64000}]}`)
	defer groq.Close()
	openai := serve(`{"data":[{"id":"gpt-new"},{"id":"gpt-unpublished"}]}`)
	defer openai.Close()
	gemini := serve(`{"models":[{"name":"models/gemini-new","inputTokenLimit":48000,"supportedGenerationMethods":["generateContent"]}]}`)
	defer gemini.Close()
	openrouter := serve(`{"data":[{"id":"openai/gpt-new","context_length":999},{"id":"openai/gpt-unpublished"},{"id":"google/gemini-new","context_length":999}]}`)
	defer openrouter.Close()

	for name, refreshes := range map[string][]string{
		"every provider": {""}, "one by one": {"groq", "openai", "gemini", "openrouter"}, "the gateway first": {"openrouter", "gemini", "openai", "groq"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, dir := context.Background(), t.TempDir()
			if err := catalog.WriteCatalogCache(filepath.Join(dir, "model_catalog.json"), &published); err != nil {
				t.Fatal(err)
			}
			store := &credentials.MapStore{}
			for _, env := range []string{"GROQ_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY", "OPENROUTER_API_KEY"} {
				if err := store.Set(ctx, credentials.AccountForEnv(env), "synthetic-key-1234567890"); err != nil {
					t.Fatal(err)
				}
			}
			eng, err := New(Options{SecretStore: store, StateDir: dir, RemoteCatalogURL: remote.URL})
			if err != nil {
				t.Fatal(err)
			}
			writeProviderConfigFixture(t, eng.providerConfigPath, &config.ProviderConfig{
				GroqBaseURL: groq.URL, OpenAIBaseURL: openai.URL, GeminiBaseURL: gemini.URL, OpenRouterBaseURL: openrouter.URL,
			})
			for _, provider := range refreshes {
				if _, err := eng.RefreshCatalog(ctx, provider); err != nil {
					t.Fatal(err)
				}
			}
			type details struct {
				Provider, Name          string
				Window, Output          int
				PriceKnown, Tools       bool
				InputPrice, OutputPrice float64
			}
			for id, want := range map[string]details{
				"groq/llama-new":         {"groq", "Published name", 32_000, 4_000, true, true, 3, 15},
				"groq/llama-big":         {"groq", "Published name", 64_000, 4_000, true, true, 3, 15},
				"openai/gpt-new":         {"openai", "Published name", 32_000, 4_000, true, true, 3, 15},
				"google/gemini-new":      {"google", "Published name", 48_000, 4_000, true, true, 3, 15},
				"openai/gpt-unpublished": {"openai", "gpt-unpublished", 0, 0, false, false, 0, 0},
			} {
				provider, native, _ := strings.Cut(id, "/")
				models, err := eng.ListModels(ctx, provider, false)
				if err != nil {
					t.Fatal(err)
				}
				var got details
				for _, model := range models {
					if model.ID == native {
						got = details{
							model.ProviderID, model.DisplayName, model.ContextWindow, model.MaxOutputTokens, model.PriceKnown,
							slices.Contains(model.Capabilities, "tools"), model.InputPricePer1M, model.OutputPricePer1M,
						}
					}
				}
				if got != want {
					t.Errorf("%s is now\n%+v, want\n%+v", id, got, want)
				}
			}
		})
	}
}
