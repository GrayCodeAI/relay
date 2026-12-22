package adapters

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GrayCodeAI/relay/provider/core"
)

func TestARequestKeyDoesNotFollowARedirectToAnotherHost(t *testing.T) {
	const key = "synthetic-key-1234567890"
	reached := false
	stranger := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		for name, values := range r.Header {
			if strings.Contains(strings.Join(values, " "), key) {
				t.Errorf("another host received the key in %s", name)
			}
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer stranger.Close()
	// 127.0.0.1 and localhost are the same machine, but different hosts.
	target := strings.Replace(stranger.URL, "127.0.0.1", "localhost", 1)
	own := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
	}))
	defer own.Close()

	hello := []core.RelayMessage{{Role: "user", Content: "hi"}}
	if _, err := NewAnthropicClient(key, own.URL).Chat(context.Background(), hello, core.ChatOptions{Model: "some-model"}); err == nil || !reached {
		t.Fatalf("the redirect was not followed: %v", err)
	}
}
