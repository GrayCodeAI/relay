package router

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/GrayCodeAI/relay/llm"
	"github.com/GrayCodeAI/relay/provider/core"
)

type adaptiveStubProvider struct {
	name      string
	delay     time.Duration
	chatResp  *core.RelayResponse
	chatErr   error
	streamEvt []core.RelayStreamEvent
	streamErr error
	calls     int
}

func (p *adaptiveStubProvider) Name() string               { return p.name }
func (p *adaptiveStubProvider) Ping(context.Context) error { return nil }
func (p *adaptiveStubProvider) Chat(ctx context.Context, _ []core.RelayMessage, _ core.ChatOptions) (*core.RelayResponse, error) {
	p.calls++
	if p.delay > 0 {
		select {
		case <-time.After(p.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if p.chatErr != nil {
		return nil, p.chatErr
	}
	if p.chatResp != nil {
		cp := *p.chatResp
		return &cp, nil
	}
	return &core.RelayResponse{Content: p.name}, nil
}

func (p *adaptiveStubProvider) StreamChat(_ context.Context, _ []core.RelayMessage, _ core.ChatOptions) (*core.StreamResult, error) {
	p.calls++
	if p.streamErr != nil {
		return nil, p.streamErr
	}
	ch := make(chan core.RelayStreamEvent, len(p.streamEvt))
	for _, evt := range p.streamEvt {
		ch <- evt
	}
	close(ch)
	return llm.NewStreamResult(ch, "req-"+p.name, func() {}), nil
}

func TestAdaptiveScorerRanksByLatencyCostErrorAndCache(t *testing.T) {
	scorer := NewAdaptiveScorer(AdaptiveScorerConfig{
		LatencyWeight:       0.40,
		CostWeight:          0.25,
		ErrorWeight:         0.25,
		CacheAffinityWeight: 0.10,
		EWMAAlpha:           0.5,
	})

	cands := []AdaptiveCandidate{
		{ID: "slow-expensive", BaseWeight: 100, InputCostPer1M: 15.0, OutputCostPer1M: 75.0},
		{ID: "fast-warm-cheap", BaseWeight: 100, InputCostPer1M: 3.0, OutputCostPer1M: 15.0, CacheReadCostPer1: 0.3},
		{ID: "flaky", BaseWeight: 100, InputCostPer1M: 3.0, OutputCostPer1M: 15.0},
	}

	scorer.RecordSuccess("slow-expensive", 900, 500, &core.RelayUsage{PromptTokens: 1000, CacheReadTokens: 0, CompletionTokens: 100}, 15.0, 75.0, 1.5)
	scorer.RecordSuccess("fast-warm-cheap", 120, 45, &core.RelayUsage{PromptTokens: 1000, CacheReadTokens: 850, CompletionTokens: 100}, 3.0, 15.0, 0.3)
	scorer.RecordFailure("flaky")
	scorer.RecordFailure("flaky")

	ranked := scorer.Rank(cands)
	if len(ranked) != 3 {
		t.Fatalf("expected 3 ranked candidates, got %d", len(ranked))
	}
	if ranked[0].ID != "fast-warm-cheap" {
		t.Fatalf("expected fast-warm-cheap ranked first, got %q", ranked[0].ID)
	}
	if ranked[2].ID != "flaky" && ranked[2].ID != "slow-expensive" {
		t.Fatalf("unexpected ranking order: %+v", ranked)
	}

	alt, ok := scorer.Select(cands, "fast-warm-cheap")
	if !ok || alt.ID == "fast-warm-cheap" {
		t.Fatalf("expected exclude to select alternative, got %+v (ok=%v)", alt, ok)
	}

	snap := scorer.Snapshot()
	if snap["fast-warm-cheap"].EWMACacheHitRate < 0.8 {
		t.Fatalf("expected warm cache hit rate >= 0.8, got %+v", snap["fast-warm-cheap"])
	}
	if snap["flaky"].Failures != 2 || snap["flaky"].EWMAErrorRate <= 0.5 {
		t.Fatalf("expected flaky error rate > 0.5, got %+v", snap["flaky"])
	}

	scorer.Reset()
	if len(scorer.Snapshot()) != 0 {
		t.Fatalf("expected empty snapshot after Reset")
	}
}

func TestAdaptiveRouterFailoverAndStreamingTelemetry(t *testing.T) {
	failing := &adaptiveStubProvider{
		name:    "primary-503",
		chatErr: &core.RelayError{StatusCode: 503, Message: "service unavailable"},
	}
	healthy := &adaptiveStubProvider{
		name: "secondary-ok",
		chatResp: &core.RelayResponse{
			Content: "ok",
			Usage:   &core.RelayUsage{PromptTokens: 1000, CacheReadTokens: 800, CompletionTokens: 100},
		},
		streamEvt: []core.RelayStreamEvent{
			{Type: "ttft", TTFTms: 35},
			{Type: "content", Content: "hi"},
			{Type: "done", Usage: &core.RelayUsage{PromptTokens: 2000, CacheReadTokens: 1600, CompletionTokens: 200}},
		},
	}

	r, err := NewAdaptiveRouter(AdaptiveRouterOptions{
		Providers: []AdaptiveProvider{
			{Name: "primary-503", Provider: failing, InputCostPer1M: 1.0, OutputCostPer1M: 2.0},
			{Name: "secondary-ok", Provider: healthy, InputCostPer1M: 3.0, OutputCostPer1M: 15.0},
		},
	})
	if err != nil {
		t.Fatalf("NewAdaptiveRouter failed: %v", err)
	}
	if r.Name() != "adaptive-router" || r.Scorer() == nil {
		t.Fatalf("unexpected router metadata")
	}
	if err := r.Ping(context.Background()); err != nil {
		t.Fatalf("Ping failed: %v", err)
	}

	resp, err := r.Chat(context.Background(), nil, core.ChatOptions{Model: "test"})
	if err != nil {
		t.Fatalf("expected failover success, got %v", err)
	}
	if resp.Content != "ok" {
		t.Fatalf("expected secondary-ok response, got %q", resp.Content)
	}

	// Subsequent call should pick secondary-ok directly due to primary-503's error rate.
	beforeFailCalls := failing.calls
	if _, err := r.Chat(context.Background(), nil, core.ChatOptions{Model: "test"}); err != nil {
		t.Fatalf("second chat failed: %v", err)
	}
	if failing.calls != beforeFailCalls {
		t.Fatalf("expected adaptive scorer to bypass primary-503 after failure, calls went %d -> %d", beforeFailCalls, failing.calls)
	}

	sr, err := r.StreamChat(context.Background(), nil, core.ChatOptions{Model: "test"})
	if err != nil {
		t.Fatalf("StreamChat failed: %v", err)
	}
	for range sr.Events {
	}
	snap := r.Snapshot()
	if snap["secondary-ok"].EWMATTFTms != 35 {
		t.Fatalf("expected secondary-ok TTFT=35, got %+v", snap["secondary-ok"])
	}
	if snap["secondary-ok"].Successes != 3 {
		t.Fatalf("expected 3 successes on secondary-ok, got %d", snap["secondary-ok"].Successes)
	}
}

func TestDeploymentRouterWithAdaptiveScorerPrefersFasterCheaperDeployment(t *testing.T) {
	compiled := testCompiledCatalog(t)

	slow := &adaptiveStubProvider{name: "anthropic-direct", chatResp: &core.RelayResponse{Content: "slow"}}
	fast := &adaptiveStubProvider{
		name: "anthropic-vertex",
		chatResp: &core.RelayResponse{
			Content: "fast",
			Usage:   &core.RelayUsage{PromptTokens: 1000, CacheReadTokens: 900, CompletionTokens: 100},
		},
	}

	scorer := NewAdaptiveScorer()
	scorer.RecordSuccess("anthropic-direct", 800, 400, nil, 12.0, 40.0, 1.2)
	scorer.RecordSuccess("anthropic-vertex", 90, 30, &core.RelayUsage{PromptTokens: 1000, CacheReadTokens: 900, CompletionTokens: 100}, 3.0, 15.0, 0.3)

	dr, err := NewDeploymentRouter(DeploymentRouterOptions{
		Catalog: compiled,
		Deployments: map[string]DeploymentAdapter{
			"anthropic-direct": {DeploymentID: "anthropic-direct", Provider: slow},
			"anthropic-vertex": {DeploymentID: "anthropic-vertex", Provider: fast},
		},
		Routing: RoutingPolicy{
			Providers: map[string][]RoutingStage{
				"anthropic": {
					{
						Deployments: []DeploymentChoice{
							{DeploymentID: "anthropic-direct", Weight: 50},
							{DeploymentID: "anthropic-vertex", Weight: 50},
						},
						Retries: 1,
					},
				},
			},
		},
		Adaptive: scorer,
	})
	if err != nil {
		t.Fatalf("NewDeploymentRouter: %v", err)
	}

	for i := 0; i < 5; i++ {
		resp, err := dr.Chat(context.Background(), nil, core.ChatOptions{Model: "anthropic/claude-sonnet-4-6"})
		if err != nil {
			t.Fatalf("chat %d failed: %v", i, err)
		}
		if resp.Route == nil || resp.Route.DeploymentID != "anthropic-vertex" {
			t.Fatalf("expected adaptive deployment selection to pick anthropic-vertex, got %+v", resp.Route)
		}
	}
	if slow.calls != 0 || fast.calls != 5 {
		t.Fatalf("expected slow=0 fast=5, got slow=%d fast=%d", slow.calls, fast.calls)
	}

	// Verify non-transient error does not retry in AdaptiveRouter.
	badReq := &adaptiveStubProvider{name: "bad", chatErr: errors.New("400 invalid argument")}
	ar, err := NewAdaptiveRouter(AdaptiveRouterOptions{
		Providers: []AdaptiveProvider{{Name: "bad", Provider: badReq}},
	})
	if err != nil {
		t.Fatalf("NewAdaptiveRouter bad: %v", err)
	}
	if _, err := ar.Chat(context.Background(), nil, core.ChatOptions{}); err == nil {
		t.Fatalf("expected error on non-transient failure")
	}
}

// An unknown price is neither the cheapest nor the dearest; a free one is the
// cheapest.
func TestAdaptiveScorerRanksUnknownPricesInTheMiddle(t *testing.T) {
	scorer := NewAdaptiveScorer(AdaptiveScorerConfig{CostWeight: 1})
	scorer.RecordSuccess("d-free", 100, 50, &core.RelayUsage{PromptTokens: 100}, 20, 30, 0)
	ranked := scorer.Rank([]AdaptiveCandidate{
		{ID: "a-unknown"},
		{ID: "b-dear", InputCostPer1M: 10, OutputCostPer1M: 10},
		{ID: "c-cheap", InputCostPer1M: 1, OutputCostPer1M: 1},
		{ID: "d-free", Free: true},
	})
	var order []string
	for _, candidate := range ranked {
		order = append(order, candidate.ID)
	}
	// The median of 0, 1 and 10 is 1, so the unknown one ties with the cheap one.
	if want := []string{"d-free", "a-unknown", "c-cheap", "b-dear"}; !slices.Equal(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
}
