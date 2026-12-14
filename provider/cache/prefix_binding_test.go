package cache

import "testing"

func TestBindThinkingToPrefix_StripsStaleAndKeepsValid(t *testing.T) {
	t.Parallel()
	msg0 := PrefixMessage{Role: "user", Content: []PrefixContentBlock{{Type: "text", Text: "hi"}}}
	msg1 := PrefixMessage{
		Role: "assistant",
		API:  "anthropic-messages",
		Content: []PrefixContentBlock{
			{Type: "thinking", Text: "thought", ThinkingSignature: "sig-abc"},
			{Type: "text", Text: "hello"},
		},
	}

	// Compute the exact digest prior to msg1 for the original system prompt.
	before := BindThinkingToPrefix("anthropic-messages", "sys-v1", nil, []PrefixMessage{msg0}, nil, false)
	validRes := BindThinkingToPrefix("anthropic-messages", "sys-v1", nil, []PrefixMessage{msg0, msg1}, map[int]string{1: before.Digest}, false)
	if validRes.Omitted != 0 || len(validRes.Messages[1].Content) != 2 {
		t.Fatalf("expected valid signed thinking preserved: %+v", validRes)
	}

	// Mutating system prompt invalidates msg1's prefix digest -> signed block omitted.
	staleRes := BindThinkingToPrefix("anthropic-messages", "sys-v2-compacted", nil, []PrefixMessage{msg0, msg1}, map[int]string{1: before.Digest}, false)
	if staleRes.Omitted != 1 || len(staleRes.Messages[1].Content) != 1 || staleRes.Messages[1].Content[0].Type != "text" {
		t.Fatalf("expected stale signed thinking stripped: %+v", staleRes)
	}

	// manualThinking preserves active open tool-round assistant message even when stale.
	toolResMsg := PrefixMessage{Role: "toolResult", Content: []PrefixContentBlock{{Type: "text", Text: "ok"}}}
	keptRes := BindThinkingToPrefix("anthropic-messages", "sys-v2-compacted", nil, []PrefixMessage{msg0, msg1, toolResMsg}, map[int]string{1: before.Digest}, true)
	if keptRes.Omitted != 0 || len(keptRes.Messages[1].Content) != 2 {
		t.Fatalf("expected open tool round thinking preserved under manualThinking: %+v", keptRes)
	}
}
