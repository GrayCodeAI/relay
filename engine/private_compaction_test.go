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

// Compacting a conversation sends all of it, so it must go where the user's
// requests go and nowhere else.
func TestCompactionStaysAtTheChosenAddress(t *testing.T) {
	const model = "claude-sonnet-4-6"
	var paths []string
	own := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"the summary"}]}`))
	}))
	defer own.Close()
	ctx := context.Background()
	store := &credentials.MapStore{}
	if err := store.Set(ctx, credentials.AccountForEnv("ANTHROPIC_API_KEY"), "synthetic-key-1234567890"); err != nil {
		t.Fatal(err)
	}
	eng, err := New(Options{SecretStore: store, StateDir: t.TempDir(), CustomGateways: []CustomGateway{{ID: "corp", BaseURL: own.URL + "/v1", DefaultModel: model}}})
	if err != nil {
		t.Fatal(err)
	}
	writeProviderConfigFixture(t, eng.providerConfigPath, &config.ProviderConfig{AnthropicBaseURL: own.URL})
	compact := func(t *testing.T, provider string) (string, error) {
		return eng.CompactNative(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GetConn: func(host string) {
			if "http://"+host != own.URL {
				t.Fatalf("the conversation was sent to %s", host)
			}
		}}), NativeCompactionRequest{Provider: provider, Model: model, Messages: []Message{{Role: "user", Content: "private"}}})
	}

	t.Run("custom provider", func(t *testing.T) {
		if eng.SupportsNativeCompaction(ctx, "corp", model) {
			t.Error("compaction by Anthropic is offered for a private provider")
		}
		if _, err := compact(t, "corp"); err == nil {
			t.Error("the conversation of a private provider was compacted by Anthropic")
		}
	})
	t.Run("own Anthropic address", func(t *testing.T) {
		if summary, err := compact(t, "anthropic"); err != nil || summary != "the summary" || len(paths) != 1 || paths[0] != "/v1/messages" {
			t.Errorf("CompactNative = %q, %v after requests to %q", summary, err, paths)
		}
	})
}
