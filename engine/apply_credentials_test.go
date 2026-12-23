package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GrayCodeAI/relay/config"
	"github.com/GrayCodeAI/relay/credentials"
)

// watchedStore calls read before it returns a key.
type watchedStore struct {
	credentials.MapStore
	read func()
}

func (s *watchedStore) Get(ctx context.Context, account string) (string, error) {
	s.read()
	return s.MapStore.Get(ctx, account)
}

// Reading the keys can wait for the user to unlock the keychain, long enough
// to choose a model in another window.
func TestApplyingAKeyKeepsAChoiceMadeMeanwhile(t *testing.T) {
	ctx, listed, chosen := context.Background(), false, false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		listed = true
		_, _ = w.Write([]byte(`{"data":[{"id":"llama-new"}]}`))
	}))
	defer server.Close()
	store := &watchedStore{read: func() {}}
	if err := store.Set(ctx, credentials.AccountForEnv("GROQ_API_KEY"), "synthetic-key-1234567890"); err != nil {
		t.Fatal(err)
	}
	eng, err := New(Options{SecretStore: store, StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	writeProviderConfigFixture(t, eng.providerConfigPath, &config.ProviderConfig{GroqBaseURL: server.URL, ActiveProvider: "openai", ActiveModel: "openai/before"})
	store.read = func() {
		if listed && !chosen {
			chosen = true
			writeProviderConfigFixture(t, eng.providerConfigPath, &config.ProviderConfig{GroqBaseURL: server.URL, ActiveProvider: "groq", ActiveModel: "groq/chosen"})
		}
	}

	if _, err := eng.ApplyCredentials(ctx, "groq"); err != nil {
		t.Fatal(err)
	}
	cfg, err := eng.loadProviderConfigStrict()
	if err != nil {
		t.Fatal(err)
	}
	if !chosen || cfg.ActiveModel != "groq/chosen" || cfg.ActiveProvider != "groq" {
		t.Errorf("the choice made meanwhile (%v) became %s with %q", chosen, cfg.ActiveProvider, cfg.ActiveModel)
	}
	if _, ok := cfg.Deployments["groq-direct"]; !ok {
		t.Errorf("groq is not set up: %v", cfg.Deployments)
	}
}
