package observability

import "testing"

func TestTokenMeter_EstimatesAndRouteProjection(t *testing.T) {
	t.Parallel()
	sys := MeterMessage{
		Role: "system",
		Content: []MeterBlock{
			{Type: "text", Text: "  Be concise.  "},
			{Type: "text", Text: ""},
			{Type: "text", Text: "Use Go."},
		},
	}
	// "Be concise.\n\nUse Go." = 20 runes => ceil(20/4)=5 + 4 role overhead = 9.
	if got := EstimateMessageTokens(sys); got != 9 {
		t.Fatalf("EstimateSystemMessageTokens = %d, want 9", got)
	}

	userMsg := MeterMessage{
		Role: "user",
		Content: []MeterBlock{
			{Type: "text", Text: "look at this"},
			{Type: "image", AttachmentID: "sha256:abc"},
		},
	}
	projected := ProjectRouteMessageTokens(userMsg, func(b MeterBlock) ProjectedAttachmentPrice {
		if b.Type == "image" {
			return ProjectedAttachmentPrice{VisualTokens: 256, HandleText: "[image]"}
		}
		return ProjectedAttachmentPrice{}
	})
	if projected < 256 {
		t.Fatalf("expected route projection to incorporate visual tokens, got %d", projected)
	}

	if got := EstimateToolsSchemaTokens([]map[string]any{{"name": "read_file"}}); got <= 4 {
		t.Fatalf("expected non-trivial tool schema tokens, got %d", got)
	}
}

func TestContextPressureTracker_DeltaAndSampleAnchor(t *testing.T) {
	t.Parallel()
	var tr ContextPressureTracker
	tr.ContextWindow = 128_000
	tr.ApplySurfaceDelta(1000)
	tr.RecordProviderUsage(TokenUsageBuckets{
		UncachedInputTokens: 900,
		CacheReadTokens:     200,
		OutputTokens:        50,
	})
	// Anchored at 1100
	if p, ok := tr.ProjectedTokens(); !ok || p != 1100 {
		t.Fatalf("expected 1100 projected tokens, got %d (ok=%v)", p, ok)
	}
	// Compaction shrinks surface by 400 tokens -> projected drops immediately to 700
	tr.ApplySurfaceDelta(-400)
	if p, ok := tr.ProjectedTokens(); !ok || p != 700 {
		t.Fatalf("expected 700 projected tokens after compaction delta, got %d", p)
	}
}
