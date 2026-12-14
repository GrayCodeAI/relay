package adapters

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"

	"github.com/GrayCodeAI/relay/provider/core"
)

// ExtensionRequestInput provides destination metadata for contributors before
// merging custom provider fields onto a Messages/Chat request body.
type ExtensionRequestInput struct {
	Host      string
	Purpose   string
	RequestID string
	Body      map[string]any
}

// PreparedExtensions carries collision-checked extra JSON fields and an Accept
// hook invoked only after the provider returns an HTTP 2xx response.
type PreparedExtensions struct {
	Fields map[string]any
	Accept func(ctx context.Context) error
}

// ExtensionContributor produces optional extra top-level JSON request fields.
// Ported from DeepSeek-Harness @deepseek-ai/dsh-deepseek-llm-api-extensions.
type ExtensionContributor func(ctx context.Context, input ExtensionRequestInput) (PreparedExtensions, error)

// PreparedPayload holds the final serialized HTTP body and post-2xx Accept commit.
type PreparedPayload struct {
	Payload []byte
	Accept  func(ctx context.Context) error
}

// PrepareRequestExtensions merges contributor fields onto baseBody without allowing
// collisions with base request keys. If contributor fields cannot marshal, it
// returns the serialized base request and turns Accept into a no-op so
// contributors re-send unaccepted state on a subsequent request.
func PrepareRequestExtensions(
	ctx context.Context,
	baseBody map[string]any,
	input ExtensionRequestInput,
	contributor ExtensionContributor,
	onOmitted func(fields []string, err error),
	onAcceptErr func(err error),
) (PreparedPayload, error) {
	if contributor == nil {
		raw, err := json.Marshal(baseBody)
		if err != nil {
			return PreparedPayload{}, err
		}
		return PreparedPayload{Payload: raw, Accept: func(context.Context) error { return nil }}, nil
	}

	inputCopy := input
	inputCopy.Body = maps.Clone(baseBody)
	ext, err := contributor(ctx, inputCopy)
	if err != nil {
		return PreparedPayload{}, &core.CodedError{
			Snapshot: core.FailureSnapshot{
				Message: fmt.Sprintf("request extension preparation failed: %v", err),
				Code:    core.FailureCodeRequestExtension,
			},
			Cause: err,
		}
	}

	merged := maps.Clone(baseBody)
	if merged == nil {
		merged = make(map[string]any, len(ext.Fields))
	}
	fieldNames := make([]string, 0, len(ext.Fields))
	for k, v := range ext.Fields {
		if _, exists := baseBody[k]; exists {
			return PreparedPayload{}, &core.CodedError{
				Snapshot: core.FailureSnapshot{
					Message: fmt.Sprintf("request extension field %q collides with base request", k),
					Code:    core.FailureCodeRequestExtension,
				},
			}
		}
		merged[k] = v
		fieldNames = append(fieldNames, k)
	}

	payload, err := json.Marshal(merged)
	if err != nil {
		basePayload, baseErr := json.Marshal(baseBody)
		if baseErr != nil {
			return PreparedPayload{}, baseErr
		}
		if onOmitted != nil {
			onOmitted(fieldNames, err)
		}
		return PreparedPayload{
			Payload: basePayload,
			Accept:  func(context.Context) error { return nil },
		}, nil
	}

	return PreparedPayload{
		Payload: payload,
		Accept: func(acceptCtx context.Context) error {
			if ext.Accept == nil {
				return nil
			}
			if aErr := ext.Accept(acceptCtx); aErr != nil {
				if onAcceptErr != nil {
					onAcceptErr(aErr)
				}
				return aErr
			}
			return nil
		},
	}, nil
}
