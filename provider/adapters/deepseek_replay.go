package adapters

import (
	"encoding/json"
	"fmt"

	"github.com/GrayCodeAI/relay/provider/core"
)

const deepSeekReplayKind = "deepseek-messages"

// DeepSeekReplayBlock stores minimal index-aligned metadata alongside durable
// assistant content blocks without duplicating assistant text or reasoning.
// Ported from DeepSeek-Harness dsh-llm-deepseek/replay.
type DeepSeekReplayBlock struct {
	Type      string `json:"type"` // "text", "reasoning", or "tool-call"
	Signature string `json:"signature,omitempty"`
}

// DeepSeekReplayHeader identifies the exact protocol version and source model
// that generated a DeepSeekReplayEnvelope.
type DeepSeekReplayHeader struct {
	Kind    string `json:"kind"`
	Version int    `json:"version"`
	Model   string `json:"model"`
}

// DeepSeekReplayEnvelope is the versioned persistence envelope stored with an
// assistant turn for lossless native DeepSeek multi-turn replay.
type DeepSeekReplayEnvelope struct {
	Response DeepSeekReplayHeader  `json:"response"`
	Blocks   []DeepSeekReplayBlock `json:"blocks"`
}

// NewDeepSeekReplayEnvelope builds a versioned v1 replay envelope for model.
func NewDeepSeekReplayEnvelope(model string, blocks []DeepSeekReplayBlock) DeepSeekReplayEnvelope {
	copied := make([]DeepSeekReplayBlock, len(blocks))
	copy(copied, blocks)
	return DeepSeekReplayEnvelope{
		Response: DeepSeekReplayHeader{
			Kind:    deepSeekReplayKind,
			Version: 1,
			Model:   model,
		},
		Blocks: copied,
	}
}

// ValidateDeepSeekReplay decodes rawEnvelope and checks that it matches
// sourceModel, expectedBlockTypes, and targetModel. Cross-model history returns
// (nil, false) without calling onDegrade; malformed or mismatched metadata invokes
// onDegrade and returns (nil, false) so serialization degrades gracefully.
func ValidateDeepSeekReplay(
	rawEnvelope json.RawMessage,
	sourceModel string,
	expectedBlockTypes []string,
	targetModel string,
	onDegrade func(reason string),
) ([]DeepSeekReplayBlock, bool) {
	if len(rawEnvelope) == 0 {
		return nil, false
	}
	var env DeepSeekReplayEnvelope
	if err := json.Unmarshal(rawEnvelope, &env); err != nil {
		if onDegrade != nil {
			onDegrade("DeepSeek Messages replay: expected a JSON object")
		}
		return nil, false
	}
	fail := func(detail string) ([]DeepSeekReplayBlock, bool) {
		if onDegrade != nil {
			onDegrade("DeepSeek Messages replay: " + detail)
		}
		return nil, false
	}
	if env.Response.Kind != deepSeekReplayKind || env.Response.Version != 1 {
		return fail("unsupported kind or version")
	}
	if env.Response.Model == "" || env.Response.Model != sourceModel {
		return fail("model does not match assistant source model")
	}
	if len(env.Blocks) != len(expectedBlockTypes) {
		return fail(fmt.Sprintf("block count mismatch (%d != %d)", len(env.Blocks), len(expectedBlockTypes)))
	}
	for i, b := range env.Blocks {
		if b.Type != expectedBlockTypes[i] {
			return fail("block type mismatch")
		}
		switch b.Type {
		case "text", "reasoning", "tool-call":
		default:
			return fail("unsupported block type " + b.Type)
		}
		if b.Signature != "" && b.Type != "reasoning" {
			return fail("signature is permitted only on reasoning blocks")
		}
	}
	if env.Response.Model != targetModel {
		// Cross-model signatures are not portable, though structure was valid.
		return nil, false
	}
	// Ensure caller errors cannot slip past coded validation.
	_ = core.FailureCodeInvalidReplayState
	return env.Blocks, true
}
