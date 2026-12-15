package adapters

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestValidateDeepSeekReplay(t *testing.T) {
	t.Parallel()
	env := NewDeepSeekReplayEnvelope("deepseek-reasoner", []DeepSeekReplayBlock{
		{Type: "reasoning", Signature: "sig-1"},
		{Type: "tool-call"},
	})
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}

	blocks, ok := ValidateDeepSeekReplay(raw, "deepseek-reasoner", []string{"reasoning", "tool-call"}, "deepseek-reasoner", func(r string) {
		t.Fatalf("unexpected degrade: %s", r)
	})
	if !ok || len(blocks) != 2 || blocks[0].Signature != "sig-1" {
		t.Fatalf("expected valid replay blocks, got ok=%v blocks=%+v", ok, blocks)
	}

	// Cross-model history drops replay cleanly without degrade error.
	if _, crossOK := ValidateDeepSeekReplay(raw, "deepseek-reasoner", []string{"reasoning", "tool-call"}, "deepseek-chat", func(r string) {
		t.Fatalf("cross-model degrade should not trigger: %s", r)
	}); crossOK {
		t.Fatal("expected false for cross-model replay")
	}

	// Invalid signature on non-reasoning block triggers degrade.
	badEnv := NewDeepSeekReplayEnvelope("deepseek-reasoner", []DeepSeekReplayBlock{
		{Type: "text", Signature: "illegal"},
	})
	badRaw, _ := json.Marshal(badEnv)
	var degraded string
	if _, badOK := ValidateDeepSeekReplay(badRaw, "deepseek-reasoner", []string{"text"}, "deepseek-reasoner", func(r string) {
		degraded = r
	}); badOK || !strings.Contains(degraded, "signature") {
		t.Fatalf("expected signature degrade, got ok=%v reason=%q", badOK, degraded)
	}
}
