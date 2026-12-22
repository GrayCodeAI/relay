package engine

import (
	"errors"
	"net/http"
	"testing"

	"github.com/GrayCodeAI/relay/provider/core"
)

func TestDeepSeekFacade_ClassifyNormalizeAndHelpers(t *testing.T) {
	t.Parallel()
	ctxErr := &core.RelayError{
		Provider:   "deepseek",
		Op:         "chat",
		StatusCode: http.StatusBadRequest,
		RequestID:  "req-ctx",
		Message:    "This model's maximum context length is 128000 tokens",
	}
	engErr := classify("generate", Route{Provider: "deepseek", Model: "deepseek-chat"}, ctxErr)
	if !IsCode(engErr, ErrorContextExceeded) {
		t.Fatalf("expected ErrorContextExceeded, got %v", engErr)
	}

	quotaErr := &core.RelayError{
		Provider:   "deepseek",
		Op:         "chat",
		StatusCode: http.StatusTooManyRequests,
		Message:    "You exceeded your current quota, check plan",
	}
	engQuota := classify("generate", Route{}, quotaErr)
	if !IsCode(engQuota, ErrorBudgetExceeded) {
		t.Fatalf("expected ErrorBudgetExceeded, got %v", engQuota)
	}

	snap := NormalizeFailure(ctxErr)
	if snap.Code != "CONTEXT_WINDOW_EXCEEDED" || snap.ErrorCode != ErrorContextExceeded || snap.RequestID != "req-ctx" {
		t.Fatalf("unexpected NormalizeFailure snapshot: %+v", snap)
	}

	if chain := ErrorChain(errors.Join(errors.New("a"), errors.New("b"))); chain == "" {
		t.Fatal("expected non-empty ErrorChain")
	}
	if _, rej, ok := NormalizeAPIKey("bad space"); ok || rej != "illegalCharacters" {
		t.Fatalf("expected illegalCharacters, got ok=%v rej=%q", ok, rej)
	}
	if got := RequiredImageOffload([]int{300, 300, 300}, true, 2, 800); got != 1 {
		t.Fatalf("RequiredImageOffload = %d, want 1", got)
	}
}

func TestDeepSeekFacade_TokenMeterAndTelemetry(t *testing.T) {
	t.Parallel()
	if n := EstimateMessageTokens(TokenEstimateMessage{
		Role:    "user",
		Content: []TokenEstimateBlock{{Type: "text", Text: "hello world"}},
	}); n <= 4 {
		t.Fatalf("expected positive token count, got %d", n)
	}
	if EstimateToolsTokens([]map[string]any{{"name": "edit"}}) <= 4 {
		t.Fatal("expected positive tools token count")
	}

	tr := NewContextPressureTracker(128_000)
	tr.ApplySurfaceDelta(500)
	tr.RecordProviderUsage(Usage{PromptTokens: 500, CacheReadTokens: 100, CompletionTokens: 25})
	tr.ApplySurfaceDelta(-200)
	if p, ok := tr.ProjectedTokens(); !ok || p != 300 {
		t.Fatalf("expected projected 300 tokens, got %d (ok=%v)", p, ok)
	}
	if tr.Totals().OutputTokens != 25 {
		t.Fatalf("unexpected usage totals: %+v", tr.Totals())
	}

	env := CollectHostEnvironment(t.Context())
	if env.OSName == "" || env.AppArch == "" {
		t.Fatalf("unexpected HostEnvironment: %+v", env)
	}
	id, err := AnonymousUserID(t.TempDir())
	if err != nil || len(id) != 36 {
		t.Fatalf("unexpected AnonymousUserID: %q err=%v", id, err)
	}
}

// PromptTokens already contains the cached input (see llm.RelayUsage). Counting
// it twice makes a half-full context look full, and hosts compact too early.
func TestContextPressureCountsCachedInputOnce(t *testing.T) {
	tr := NewContextPressureTracker(128_000)
	tr.RecordProviderUsage(Usage{PromptTokens: 70_000, CacheReadTokens: 60_000, CacheCreationTokens: 5_000, CompletionTokens: 500})
	if p, _ := tr.ProjectedTokens(); p != 70_000 {
		t.Errorf("projected = %d tokens, want the 70000 the provider reported", p)
	}
	if got := tr.Totals(); got.UncachedInputTokens != 5_000 || got.CacheReadTokens != 60_000 || got.CacheWriteTokens != 5_000 {
		t.Errorf("totals = %+v", got)
	}
	// Anthropic streams report the output in a second event without input.
	tr.RecordProviderUsage(Usage{CompletionTokens: 20})
	if p, _ := tr.ProjectedTokens(); p != 70_000 {
		t.Errorf("projected = %d tokens after a report without input, want 70000", p)
	}
}
