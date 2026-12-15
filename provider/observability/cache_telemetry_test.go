package observability

import (
	"context"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/GrayCodeAI/relay/llm"
	"github.com/GrayCodeAI/relay/provider/core"
)

type fakeTelemetryProvider struct {
	name      string
	chatResp  *core.RelayResponse
	chatErr   error
	streamEvt []core.RelayStreamEvent
	streamErr error
}

func (f *fakeTelemetryProvider) Name() string               { return f.name }
func (f *fakeTelemetryProvider) Ping(context.Context) error { return nil }
func (f *fakeTelemetryProvider) Chat(_ context.Context, _ []core.RelayMessage, _ core.ChatOptions) (*core.RelayResponse, error) {
	if f.chatErr != nil {
		return nil, f.chatErr
	}
	return f.chatResp, nil
}

func (f *fakeTelemetryProvider) StreamChat(_ context.Context, _ []core.RelayMessage, _ core.ChatOptions) (*core.StreamResult, error) {
	if f.streamErr != nil {
		return nil, f.streamErr
	}
	ch := make(chan core.RelayStreamEvent, len(f.streamEvt))
	for _, evt := range f.streamEvt {
		ch <- evt
	}
	close(ch)
	return llm.NewStreamResult(ch, "req-stream", func() {}), nil
}

func TestCacheHitTelemetryRecordAndSnapshot(t *testing.T) {
	var seen []CacheSample
	tracker := NewCacheHitTelemetry(CacheTelemetryConfig{
		EWMAAlpha:  0.5,
		WindowSize: 2,
		OnSample: func(s CacheSample) {
			seen = append(seen, s)
		},
	})

	tracker.Record(CacheSample{
		Provider:            "anthropic",
		Model:               "claude-sonnet-4",
		PromptTokens:        1000,
		CacheReadTokens:     0,
		CacheCreationTokens: 800,
		CompletionTokens:    200,
		LatencyMs:           400,
		TTFTms:              120,
	})
	tracker.Record(CacheSample{
		Provider:            "anthropic",
		Model:               "claude-sonnet-4",
		PromptTokens:        1000,
		CacheReadTokens:     800,
		CacheCreationTokens: 0,
		CompletionTokens:    150,
		LatencyMs:           200,
		TTFTms:              60,
	})
	tracker.Record(CacheSample{
		Provider:         "openai",
		Model:            "gpt-4o",
		PromptTokens:     500,
		CacheReadTokens:  500,
		CompletionTokens: 100,
		LatencyMs:        100,
		TTFTms:           40,
	})

	if len(seen) != 3 {
		t.Fatalf("expected 3 callback samples, got %d", len(seen))
	}
	snap := tracker.Snapshot()
	if snap.Calls != 3 || snap.CacheHitCalls != 2 {
		t.Fatalf("unexpected call counts: %+v", snap)
	}
	if snap.PromptTokens != 2500 || snap.CacheReadTokens != 1300 || snap.CacheCreationTokens != 800 {
		t.Fatalf("unexpected token totals: %+v", snap)
	}
	// Lifetime token hit rate = 1300 / 2500 = 0.52
	if math.Abs(snap.TokenHitRate-0.52) > 1e-6 {
		t.Fatalf("expected lifetime TokenHitRate=0.52, got %v", snap.TokenHitRate)
	}
	// Rolling window size 2 contains samples #2 (800/1000) and #3 (500/500) => 1300/1500
	if snap.WindowSamples != 2 {
		t.Fatalf("expected WindowSamples=2, got %d", snap.WindowSamples)
	}
	if math.Abs(snap.WindowedTokenHitRate-(1300.0/1500.0)) > 1e-6 {
		t.Fatalf("expected WindowedTokenHitRate=%v, got %v", 1300.0/1500.0, snap.WindowedTokenHitRate)
	}
	if snap.EstimatedSavingsUSD <= 0 {
		t.Fatalf("expected positive estimated savings, got %v", snap.EstimatedSavingsUSD)
	}
	anth, ok := snap.ByProvider["anthropic"]
	if !ok || anth.Calls != 2 || math.Abs(anth.TokenHitRate-0.4) > 1e-6 {
		t.Fatalf("unexpected anthropic bucket: %+v", anth)
	}
	if _, ok := snap.ByModel["gpt-4o"]; !ok {
		t.Fatalf("expected gpt-4o model bucket")
	}

	tracker.Reset()
	empty := tracker.Snapshot()
	if empty.Calls != 0 || empty.WindowSamples != 0 || len(empty.ByProvider) != 0 {
		t.Fatalf("expected empty snapshot after reset, got %+v", empty)
	}
}

func TestCacheTelemetryProviderChatAndStream(t *testing.T) {
	telemetry := NewCacheHitTelemetry()

	chatInner := &fakeTelemetryProvider{
		name: "anthropic",
		chatResp: &core.RelayResponse{
			Route: &llm.ResolvedRoute{Provider: "anthropic", Model: "claude-sonnet-4"},
			Usage: &core.RelayUsage{
				PromptTokens:        2000,
				CacheReadTokens:     1500,
				CacheCreationTokens: 200,
				CompletionTokens:    300,
			},
		},
	}
	p := NewCacheTelemetryProvider(chatInner, telemetry)
	if p.Name() != "anthropic" || p.Telemetry() != telemetry {
		t.Fatalf("unexpected provider identity/telemetry accessor")
	}
	if err := p.Ping(context.Background()); err != nil {
		t.Fatalf("ping failed: %v", err)
	}
	if _, err := p.Chat(context.Background(), nil, core.ChatOptions{Model: "claude-sonnet-4"}); err != nil {
		t.Fatalf("chat failed: %v", err)
	}

	streamInner := &fakeTelemetryProvider{
		name: "openai",
		streamEvt: []core.RelayStreamEvent{
			{Type: "route_changed", Route: &llm.ResolvedRoute{Provider: "openai", Model: "gpt-4o"}},
			{Type: "ttft", TTFTms: 42},
			{Type: "content", Content: "hello"},
			{Type: "usage", Usage: &core.RelayUsage{PromptTokens: 1000, CacheReadTokens: 900, CompletionTokens: 50}},
			{Type: "done", Usage: &core.RelayUsage{PromptTokens: 1000, CacheReadTokens: 900, CompletionTokens: 100}},
		},
	}
	sp := NewCacheTelemetryProvider(streamInner, telemetry)
	sr, err := sp.StreamChat(context.Background(), nil, core.ChatOptions{Model: "gpt-4o"})
	if err != nil {
		t.Fatalf("stream failed: %v", err)
	}
	for range sr.Events {
	}

	snap := telemetry.Snapshot()
	if snap.Calls != 2 || snap.CacheHitCalls != 2 {
		t.Fatalf("expected 2 hit calls, got %+v", snap)
	}
	if snap.PromptTokens != 3000 || snap.CacheReadTokens != 2400 {
		t.Fatalf("unexpected streamed+chat token totals: %+v", snap)
	}
	if math.Abs(snap.TokenHitRate-0.8) > 1e-6 {
		t.Fatalf("expected 0.8 token hit rate, got %v", snap.TokenHitRate)
	}
	openaiBucket := snap.ByProvider["openai"]
	if openaiBucket.EWMATTFTms != 42 {
		t.Fatalf("expected openai TTFT=42ms, got %v", openaiBucket.EWMATTFTms)
	}
}

func TestCacheHitTelemetryConcurrentSafety(t *testing.T) {
	telemetry := NewCacheHitTelemetry(CacheTelemetryConfig{WindowSize: 32})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				telemetry.Record(CacheSample{
					Provider:        "anthropic",
					Model:           "claude-sonnet-4",
					PromptTokens:    1000,
					CacheReadTokens: 700,
					LatencyMs:       50,
					Timestamp:       time.Now().UTC(),
				})
				_ = telemetry.Snapshot()
			}
		}()
	}
	wg.Wait()
	if got := telemetry.Snapshot().Calls; got != 200 {
		t.Fatalf("expected 200 concurrent calls, got %d", got)
	}
}
