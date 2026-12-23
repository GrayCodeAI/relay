package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/credentials"
	"github.com/GrayCodeAI/relay/llm"
)

// A provider that refuses a stream is reported like one that refuses a plain
// request. Clients retry what looks like an outage, and a wrong model name or
// an unpaid bill doesn't go away by asking again.
func TestARefusedStreamKeepsItsReason(t *testing.T) {
	for status, want := range map[int]ErrorCode{
		http.StatusBadRequest:            ErrorInvalidRequest,
		http.StatusUnauthorized:          ErrorAuthentication,
		http.StatusPaymentRequired:       ErrorBudgetExceeded,
		http.StatusForbidden:             ErrorAuthentication,
		http.StatusNotFound:              ErrorModelUnavailable,
		http.StatusRequestEntityTooLarge: ErrorInvalidRequest,
		http.StatusTooManyRequests:       ErrorRateLimited,
		http.StatusInternalServerError:   ErrorProviderUnavailable,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Request-Id", "req_4297500")
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":{"message":"No model for you","type":"refused"}}`))
		}))
		t.Cleanup(server.Close)
		dir, models := t.TempDir(), catalog.SeedCatalog()
		if err := catalog.WriteCatalogCache(filepath.Join(dir, "model_catalog.json"), &models); err != nil {
			t.Fatal(err)
		}
		store := &credentials.MapStore{}
		for name, value := range map[string]string{"OPENAI_API_KEY": "synthetic-key-1234567890", "OPENAI_BASE_URL": server.URL + "/v1"} {
			if err := store.Set(t.Context(), credentials.AccountForEnv(name), value); err != nil {
				t.Fatal(err)
			}
		}
		eng, err := New(Options{SecretStore: store, StateDir: dir, CustomGateways: []CustomGateway{{ID: "own_box", BaseURL: server.URL + "/v1", DefaultModel: "m"}}})
		if err != nil {
			t.Fatal(err)
		}
		for provider, model := range map[string]string{"openai": "gpt-4o", "own_box": "m"} {
			req := GenerateRequest{
				Preference: Preference{PreferredProvider: provider, PreferredModelID: model},
				Messages:   []llm.RelayMessage{{Role: "user", Content: "hi"}},
			}
			_, plain := eng.Generate(t.Context(), req)
			stream, streamed := eng.Stream(t.Context(), req)
			if streamed == nil {
				for stream.Next() {
				}
				streamed = stream.Err()
			}
			for how, err := range map[string]error{"plain": plain, "streamed": streamed} {
				var typed *Error
				if !errors.As(err, &typed) {
					t.Errorf("%d from %s, %s: got %v", status, provider, how, err)
					continue
				}
				facts := NormalizeFailure(err)
				retry := want == ErrorRateLimited || want == ErrorProviderUnavailable
				if typed.Code != want || typed.Retryable != retry || facts.Status != status || facts.RequestID != "req_4297500" {
					t.Errorf("%d from %s, %s: code %s, retryable %v, status %d, request %q", status, provider, how, typed.Code, typed.Retryable, facts.Status, facts.RequestID)
				}
			}
		}
	}
}

// A provider that is too slow isn't a caller who gave up.
func TestAProvidersTimeoutIsNoCancellation(t *testing.T) {
	cause := fmt.Errorf("relay: openai stream failed: %w", context.DeadlineExceeded)
	_, err := normalizeEvent(llm.RelayStreamEvent{Type: "error", Error: cause.Error(), Cause: cause}, Route{Provider: "openai"})
	var typed *Error
	if !errors.As(err, &typed) || typed.Code != ErrorProviderUnavailable || !typed.Retryable || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %+v", err)
	}
}
