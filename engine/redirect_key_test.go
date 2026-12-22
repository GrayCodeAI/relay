package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GrayCodeAI/relay/config"
	"github.com/GrayCodeAI/relay/credentials"
)

// Go drops the Authorization header when a server redirects to another host,
// but not the headers in which Anthropic and MiMo expect the key.
func TestAKeyDoesNotFollowARedirectToAnotherHost(t *testing.T) {
	const key = "synthetic-key-1234567890"
	var reached int
	stranger := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached++
		for name, values := range r.Header {
			if strings.Contains(strings.Join(values, " "), key) {
				t.Errorf("another host received the key in %s", name)
			}
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"some-model"}]}`))
	}))
	defer stranger.Close()
	// 127.0.0.1 and localhost are the same machine, but different hosts.
	target := strings.Replace(stranger.URL, "127.0.0.1", "localhost", 1)
	own := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target, http.StatusFound) }))
	defer own.Close()

	for provider, env := range map[string]string{"anthropic": "ANTHROPIC_API_KEY", "xiaomi_mimo_payg": "XIAOMI_MIMO_PAYG_API_KEY"} {
		t.Run(provider, func(t *testing.T) {
			ctx, store := context.Background(), &credentials.MapStore{}
			if err := store.Set(ctx, credentials.AccountForEnv(env), key); err != nil {
				t.Fatal(err)
			}
			eng, err := New(Options{SecretStore: store, StateDir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			writeProviderConfigFixture(t, eng.providerConfigPath, &config.ProviderConfig{AnthropicBaseURL: own.URL, XiaomiMimoPaygBaseURL: own.URL})
			reached = 0
			if _, err := eng.RefreshCatalog(ctx, provider); err != nil || reached == 0 {
				t.Fatalf("the redirect was not followed: %v", err)
			}
		})
	}
}
