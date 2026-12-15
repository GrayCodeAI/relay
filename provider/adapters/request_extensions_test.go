package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"testing"

	"github.com/GrayCodeAI/relay/provider/core"
)

func TestPrepareRequestExtensions_MergeCollisionAndFallback(t *testing.T) {
	t.Parallel()
	base := map[string]any{"model": "deepseek-chat", "stream": true}

	accepted := false
	res, err := PrepareRequestExtensions(
		t.Context(),
		base,
		ExtensionRequestInput{Host: "api.deepseek.com", Purpose: "conversation"},
		func(context.Context, ExtensionRequestInput) (PreparedExtensions, error) {
			return PreparedExtensions{
				Fields: map[string]any{"custom_flag": "on"},
				Accept: func(context.Context) error {
					accepted = true
					return nil
				},
			}, nil
		},
		nil,
		nil,
	)
	if err != nil {
		t.Fatalf("PrepareRequestExtensions failed: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(res.Payload, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["custom_flag"] != "on" || decoded["model"] != "deepseek-chat" {
		t.Fatalf("unexpected payload: %v", decoded)
	}
	if accepted {
		t.Fatal("Accept must not run before HTTP 2xx commit")
	}
	if err := res.Accept(t.Context()); err != nil || !accepted {
		t.Fatalf("Accept failed: err=%v accepted=%v", err, accepted)
	}

	// Collision with base field rejects with REQUEST_EXTENSION.
	_, err = PrepareRequestExtensions(
		t.Context(),
		base,
		ExtensionRequestInput{},
		func(context.Context, ExtensionRequestInput) (PreparedExtensions, error) {
			return PreparedExtensions{Fields: map[string]any{"model": "override"}}, nil
		},
		nil, nil,
	)
	var coded *core.CodedError
	if !errors.As(err, &coded) || coded.Snapshot.Code != core.FailureCodeRequestExtension {
		t.Fatalf("expected REQUEST_EXTENSION error, got %v", err)
	}

	// Unserializable extension field falls back cleanly to base request + no-op Accept.
	var omitted []string
	fallbackRes, err := PrepareRequestExtensions(
		t.Context(),
		base,
		ExtensionRequestInput{},
		func(context.Context, ExtensionRequestInput) (PreparedExtensions, error) {
			return PreparedExtensions{
				Fields: map[string]any{"bad": math.NaN()},
				Accept: func(context.Context) error {
					t.Fatal("Accept must be no-op when extensions were omitted")
					return nil
				},
			}, nil
		},
		func(fields []string, _ error) { omitted = fields },
		nil,
	)
	if err != nil || len(omitted) != 1 || omitted[0] != "bad" {
		t.Fatalf("unexpected fallback behavior: err=%v omitted=%v", err, omitted)
	}
	_ = fallbackRes.Accept(t.Context())
}
