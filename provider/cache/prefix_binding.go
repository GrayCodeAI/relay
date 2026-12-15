package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

const prefixBindingSeed = "dsh-llm-pi-ai/prefix-binding/v2"

// PrefixContentBlock abstracts an assistant content block inspected for signed
// thinking preservation across request-prefix changes.
type PrefixContentBlock struct {
	Type              string `json:"type"`
	Text              string `json:"text,omitempty"`
	ThinkingSignature string `json:"thinkingSignature,omitempty"`
	Redacted          bool   `json:"redacted,omitempty"`
	Extra             any    `json:"extra,omitempty"`
}

// PrefixMessage is a provider-neutral message element participating in the
// rolling prefix digest chain.
type PrefixMessage struct {
	Role    string               `json:"role"`
	API     string               `json:"api,omitempty"`
	Content []PrefixContentBlock `json:"content,omitempty"`
}

// PrefixBoundResult contains the sanitized message slice and computed request
// digest when prefix binding runs on an Anthropic Messages turn.
type PrefixBoundResult struct {
	Messages []PrefixMessage
	Digest   string
	Omitted  int
}

func chainPrefixDigest(prev string, value any) string {
	raw, _ := json.Marshal(value)
	h := sha256.New()
	_, _ = h.Write([]byte(prev))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(raw)
	return hex.EncodeToString(h.Sum(nil))
}

func isSignedThinkingBlock(b PrefixContentBlock) bool {
	return b.Type == "thinking" && (b.Redacted || b.ThinkingSignature != "")
}

func hasSignedThinking(blocks []PrefixContentBlock) bool {
	for _, b := range blocks {
		if isSignedThinkingBlock(b) {
			return true
		}
	}
	return false
}

func stripSignedThinking(m PrefixMessage) PrefixMessage {
	filtered := make([]PrefixContentBlock, 0, len(m.Content))
	for _, b := range m.Content {
		if !isSignedThinkingBlock(b) {
			filtered = append(filtered, b)
		}
	}
	m.Content = filtered
	return m
}

func openToolRoundAssistantIdx(messages []PrefixMessage) int {
	results := 0
	for i := len(messages) - 1; i >= 0; i-- {
		switch messages[i].Role {
		case "assistant":
			if results > 0 {
				return i
			}
			return -1
		case "toolResult", "tool":
			results++
		default:
			return -1
		}
	}
	return -1
}

// BindThinkingToPrefix removes signed or redacted thinking blocks from replayed
// assistant messages whose recorded prefix digest no longer matches the running
// SHA-256 chain (e.g., after compaction or tool-result pruning). When
// manualThinking is true, the active open tool-round assistant message keeps its
// thinking blocks as required by budget-based thinking protocols.
// Ported from DeepSeek-Harness dsh-llm-pi-ai/prefix-binding.
func BindThinkingToPrefix(
	api string,
	systemPrompt string,
	tools any,
	messages []PrefixMessage,
	recordedDigests map[int]string,
	manualThinking bool,
) PrefixBoundResult {
	if api != "anthropic-messages" {
		copied := append([]PrefixMessage(nil), messages...)
		return PrefixBoundResult{Messages: copied}
	}

	keptIdx := -1
	if manualThinking {
		keptIdx = openToolRoundAssistantIdx(messages)
	}

	digest := chainPrefixDigest(prefixBindingSeed, struct {
		SystemPrompt any `json:"systemPrompt"`
		Tools        any `json:"tools"`
	}{
		SystemPrompt: nullableString(systemPrompt),
		Tools:        tools,
	})

	out := append([]PrefixMessage(nil), messages...)
	omitted := 0
	for i, orig := range messages {
		msg := orig
		if msg.Role == "assistant" &&
			(msg.API == "" || msg.API == "anthropic-messages") &&
			i != keptIdx &&
			recordedDigests[i] != digest &&
			hasSignedThinking(msg.Content) {
			msg = stripSignedThinking(msg)
			out[i] = msg
			omitted++
		}
		digest = chainPrefixDigest(digest, msg)
	}
	return PrefixBoundResult{
		Messages: out,
		Digest:   digest,
		Omitted:  omitted,
	}
}

func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}
