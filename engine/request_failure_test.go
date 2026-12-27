package engine

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/GrayCodeAI/relay/credentials"
	"github.com/GrayCodeAI/relay/provider/core"
)

// failBeforeOutput fails before the first response or the first stream event.
// With continueOnce it first returns a partial answer that requires a second request.
type failBeforeOutput struct {
	continuationProvider
	err          error
	continueOnce bool
}

func (p *failBeforeOutput) Chat(context.Context, []core.RelayMessage, core.ChatOptions) (*core.RelayResponse, error) {
	return nil, p.err
}

func (p *failBeforeOutput) StreamChat(ctx context.Context, messages []core.RelayMessage, opts core.ChatOptions) (*core.StreamResult, error) {
	if p.continueOnce && p.calls == 0 {
		return p.continuationProvider.StreamChat(ctx, messages, opts)
	}
	return nil, p.err
}

func TestEngineRequestFailure(t *testing.T) {
	eng, err := New(Options{
		StateDir: t.TempDir(), SecretStore: &credentials.MapStore{},
		CustomGateways: []CustomGateway{{ID: "test_gateway", BaseURL: "https://example.invalid", DefaultModel: "test-model"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := GenerateRequest{
		Preference: Preference{PreferredProvider: "test_gateway"},
		Messages:   []Message{{Role: "user", Content: "hello"}},
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()
	upstreamDeadline := &url.Error{Op: "Post", URL: "https://example.invalid", Err: context.DeadlineExceeded}
	for _, tt := range []struct {
		name  string
		ctx   context.Context
		cause error
		code  ErrorCode
		retry bool
	}{
		{"provider deadline", t.Context(), upstreamDeadline, ErrorProviderUnavailable, true},
		{"transport deadline", t.Context(), fmt.Errorf("dial: %w", os.ErrDeadlineExceeded), ErrorProviderUnavailable, true},
		{"provider cancelled", t.Context(), fmt.Errorf("provider: %w", context.Canceled), ErrorProviderUnavailable, true},
		{"provider cancelled with nil request context", nil, fmt.Errorf("provider: %w", context.Canceled), ErrorProviderUnavailable, true},
		{"provider coded timeout", t.Context(), &core.CodedError{Snapshot: core.FailureSnapshot{Code: core.FailureCodeTimeout}}, ErrorProviderUnavailable, true},
		{"caller cancelled", cancelled, context.Canceled, ErrorCancelled, false},
		{"caller deadline", expired, context.DeadlineExceeded, ErrorCancelled, false},
	} {
		for _, op := range []string{"generate", "stream", "continue"} {
			if op == "continue" && tt.ctx != nil && tt.ctx.Err() != nil {
				continue
			}
			t.Run(tt.name+"/"+op, func(t *testing.T) {
				provider := &failBeforeOutput{err: tt.cause, continueOnce: op == "continue"}
				eng.resolveTransport = func(context.Context, Route) (core.Provider, error) { return provider, nil }
				var err error
				if op == "generate" {
					_, err = eng.Generate(tt.ctx, req)
				} else {
					var stream EventStreamer
					stream, err = eng.Stream(tt.ctx, req)
					if stream != nil {
						defer stream.Close()
						if op != "continue" {
							t.Fatal("unexpected stream after startup error")
						}
						for stream.Next() {
							if got := stream.Event().Type; got == EventDone || got == EventCancelled {
								t.Fatalf("unexpected terminal %q", got)
							}
						}
						err = stream.Err()
					}
				}
				var typed *Error
				if !errors.As(err, &typed) || typed.Code != tt.code || typed.Retryable != tt.retry || typed.Provider != "test_gateway" || typed.Model != "test-model" {
					t.Fatalf("got %#v, want %s retryable=%v", err, tt.code, tt.retry)
				}
				if op != "continue" && !errors.Is(err, tt.cause) {
					t.Fatalf("lost cause: %v", err)
				}
				if snap := NormalizeFailure(fmt.Errorf("wrapped: %w", err)); snap.ErrorCode != tt.code || snap.Retryable != tt.retry {
					t.Fatalf("snapshot = %+v, want %s retryable=%v", snap, tt.code, tt.retry)
				}
			})
		}
	}
}
