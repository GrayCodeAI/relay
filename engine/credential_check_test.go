package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"testing"

	"github.com/GrayCodeAI/relay/config"
	"github.com/GrayCodeAI/relay/credentials"
)

// A new key is checked where the requests will go: at the saved address.
func TestAKeyIsCheckedAtTheSavedAddress(t *testing.T) {
	const key = "synthetic-key-1234567890"
	for provider, saved := range map[string]func(base string) config.ProviderConfig{
		"openai":     func(base string) config.ProviderConfig { return config.ProviderConfig{OpenAIBaseURL: base + "/v1"} },
		"anthropic":  func(base string) config.ProviderConfig { return config.ProviderConfig{AnthropicBaseURL: base} },
		"gemini":     func(base string) config.ProviderConfig { return config.ProviderConfig{GeminiBaseURL: base + "/v1"} },
		"zai_coding": func(base string) config.ProviderConfig { return config.ProviderConfig{ZAICodingBaseURL: base + "/v1"} },
	} {
		t.Run(provider, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer "+key && r.Header.Get("X-Api-Key") != key {
					w.WriteHeader(http.StatusUnauthorized)
				}
			}))
			defer server.Close()
			eng, err := New(Options{SecretStore: &credentials.MapStore{}, StateDir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			cfg := saved(server.URL)
			writeProviderConfigFixture(t, eng.providerConfigPath, &cfg)
			ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{GetConn: func(host string) {
				if "http://"+host != server.URL {
					t.Fatalf("the key was sent to %s, not to the saved address", host)
				}
			}})
			if status, err := eng.SaveCredential(ctx, provider, key); err != nil || !status.Verified {
				t.Fatalf("SaveCredential = %+v, %v", status, err)
			}
		})
	}
}
