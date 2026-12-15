package engine

import (
	"context"
	"math"
	"path/filepath"
	"testing"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/credentials"
	"github.com/GrayCodeAI/relay/llm"
	"github.com/GrayCodeAI/relay/provider/core"
)

type telemetryTestProvider struct {
	name      string
	chatResp  *core.RelayResponse
	streamEvt []core.RelayStreamEvent
}

func (p *telemetryTestProvider) Name() string               { return p.name }
func (p *telemetryTestProvider) Ping(context.Context) error { return nil }
func (p *telemetryTestProvider) Chat(_ context.Context, _ []core.RelayMessage, _ core.ChatOptions) (*core.RelayResponse, error) {
	return p.chatResp, nil
}

func (p *telemetryTestProvider) StreamChat(_ context.Context, _ []core.RelayMessage, _ core.ChatOptions) (*core.StreamResult, error) {
	ch := make(chan core.RelayStreamEvent, len(p.streamEvt))
	for _, evt := range p.streamEvt {
		ch <- evt
	}
	close(ch)
	return llm.NewStreamResult(ch, "req-eng", func() {}), nil
}

func TestEngineCacheTelemetryPersistsAcrossGenerateAndStream(t *testing.T) {
	dir := t.TempDir()
	eng, err := New(Options{
		SecretStore: &credentials.MapStore{},
		StateDir:    dir,
		CatalogPath: filepath.Join(dir, "model_catalog.json"),
		AdaptiveRouting: AdaptiveRoutingConfig{
			Enabled:       true,
			LatencyWeight: 0.5,
			CostWeight:    0.5,
		},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	seed := catalog.SeedCatalog()
	if err := catalog.WriteCatalogCache(eng.catalogPath, &seed); err != nil {
		t.Fatalf("save catalog: %v", err)
	}

	stub := &telemetryTestProvider{
		name: "anthropic",
		chatResp: &core.RelayResponse{
			Content: "done",
			Route:   &llm.ResolvedRoute{Provider: "anthropic", Model: "claude-sonnet-4"},
			Usage: &core.RelayUsage{
				PromptTokens:        1000,
				CacheReadTokens:     750,
				CacheCreationTokens: 100,
				CompletionTokens:    120,
			},
		},
		streamEvt: []core.RelayStreamEvent{
			{Type: "ttft", TTFTms: 55},
			{Type: "content", Content: "streamed"},
			{Type: "done", Usage: &core.RelayUsage{PromptTokens: 2000, CacheReadTokens: 1500, CompletionTokens: 80}},
		},
	}
	eng.resolveTransport = func(_ context.Context, _ Route) (core.Provider, error) {
		return stub, nil
	}

	req := GenerateRequest{
		Preference: Preference{PreferredProvider: "anthropic", PreferredModelID: "anthropic/claude-sonnet-4-6"},
		Messages:   []Message{{Role: "user", Content: "hello"}},
	}
	if _, err := eng.Generate(context.Background(), req); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	stream, err := eng.Stream(context.Background(), req)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	for stream.Next() {
	}
	if err := stream.Err(); err != nil {
		t.Fatalf("stream err: %v", err)
	}
	_ = stream.Close()

	snap := eng.CacheTelemetry()
	if snap.Calls != 2 || snap.CacheHitCalls != 2 {
		t.Fatalf("expected 2 cached calls on Engine, got %+v", snap)
	}
	if snap.PromptTokens != 3000 || snap.CacheReadTokens != 2250 {
		t.Fatalf("unexpected token totals: %+v", snap)
	}
	if math.Abs(snap.TokenHitRate-0.75) > 1e-6 {
		t.Fatalf("expected 0.75 token hit rate, got %v", snap.TokenHitRate)
	}
	if snap.EWMATTFTms != 55 {
		t.Fatalf("expected TTFT=55ms, got %v", snap.EWMATTFTms)
	}

	eng.ResetCacheTelemetry()
	if eng.CacheTelemetry().Calls != 0 {
		t.Fatalf("expected 0 calls after ResetCacheTelemetry")
	}

	// Exercise RouteTelemetry & ResetRouteTelemetry cleanly.
	eng.adaptiveScorer.RecordSuccess("anthropic", 100, 40, nil, 3.0, 15.0, 0.3)
	routes := eng.RouteTelemetry()
	if len(routes) != 1 || routes[0].RouteID != "anthropic" || routes[0].Successes != 1 {
		t.Fatalf("unexpected RouteTelemetry: %+v", routes)
	}
	eng.ResetRouteTelemetry()
	if len(eng.RouteTelemetry()) != 0 {
		t.Fatalf("expected empty RouteTelemetry after reset")
	}
}

func TestStandaloneCacheHitTelemetryFacade(t *testing.T) {
	tracker := NewCacheHitTelemetry(16, 0.5)
	tracker.Record(CacheTelemetrySample{
		Provider:            "anthropic",
		Model:               "claude-sonnet-4",
		PromptTokens:        4000,
		CacheReadTokens:     3200,
		CacheCreationTokens: 400,
		CompletionTokens:    300,
		LatencyMs:           250,
		TTFTms:              70,
	})
	snap := tracker.Snapshot()
	if snap.Calls != 1 || math.Abs(snap.TokenHitRate-0.8) > 1e-6 || snap.EWMATTFTms != 70 {
		t.Fatalf("unexpected standalone snapshot: %+v", snap)
	}
	tracker.Reset()
	if tracker.Snapshot().Calls != 0 {
		t.Fatalf("expected reset standalone tracker to be empty")
	}
}
