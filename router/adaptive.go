package router

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/GrayCodeAI/relay/provider/core"
)

const (
	defaultAdaptiveLatencyWeight       = 0.40
	defaultAdaptiveCostWeight          = 0.25
	defaultAdaptiveErrorWeight         = 0.25
	defaultAdaptiveCacheAffinityWeight = 0.10
	defaultAdaptiveEWMAAlpha           = 0.25
	defaultAdaptiveMinSamples          = 1
)

// AdaptiveScorerConfig tunes multi-objective route scoring across live latency,
// token cost, error rate, and prompt-cache affinity. Zero fields use production defaults.
type AdaptiveScorerConfig struct {
	LatencyWeight       float64
	CostWeight          float64
	ErrorWeight         float64
	CacheAffinityWeight float64
	EWMAAlpha           float64
	MinSamples          int
}

func normalizeAdaptiveScorerConfig(cfg AdaptiveScorerConfig) AdaptiveScorerConfig {
	if cfg.LatencyWeight == 0 && cfg.CostWeight == 0 && cfg.ErrorWeight == 0 && cfg.CacheAffinityWeight == 0 {
		cfg.LatencyWeight = defaultAdaptiveLatencyWeight
		cfg.CostWeight = defaultAdaptiveCostWeight
		cfg.ErrorWeight = defaultAdaptiveErrorWeight
		cfg.CacheAffinityWeight = defaultAdaptiveCacheAffinityWeight
	}
	cfg.LatencyWeight = math.Max(cfg.LatencyWeight, 0)
	cfg.CostWeight = math.Max(cfg.CostWeight, 0)
	cfg.ErrorWeight = math.Max(cfg.ErrorWeight, 0)
	cfg.CacheAffinityWeight = math.Max(cfg.CacheAffinityWeight, 0)
	total := cfg.LatencyWeight + cfg.CostWeight + cfg.ErrorWeight + cfg.CacheAffinityWeight
	if total > 0 {
		cfg.LatencyWeight /= total
		cfg.CostWeight /= total
		cfg.ErrorWeight /= total
		cfg.CacheAffinityWeight /= total
	}
	if cfg.EWMAAlpha <= 0 || cfg.EWMAAlpha > 1 || math.IsNaN(cfg.EWMAAlpha) {
		cfg.EWMAAlpha = defaultAdaptiveEWMAAlpha
	}
	if cfg.MinSamples <= 0 {
		cfg.MinSamples = defaultAdaptiveMinSamples
	}
	return cfg
}

// AdaptiveCandidate describes one candidate route/deployment fed into AdaptiveScorer.
type AdaptiveCandidate struct {
	ID                string
	BaseWeight        int
	InputCostPer1M    float64
	OutputCostPer1M   float64
	CacheReadCostPer1 float64
	// Free marks a candidate that costs nothing. Without it, zero rates mean
	// the price is unknown.
	Free bool
}

// AdaptiveCandidateStats is a concurrency-safe snapshot of live adaptive telemetry
// for a single provider or deployment route.
type AdaptiveCandidateStats struct {
	ID               string    `json:"id"`
	Requests         int64     `json:"requests"`
	Successes        int64     `json:"successes"`
	Failures         int64     `json:"failures"`
	EWMALatencyMs    float64   `json:"ewma_latency_ms"`
	EWMATTFTms       float64   `json:"ewma_ttft_ms"`
	EWMAErrorRate    float64   `json:"ewma_error_rate"`
	EWMACacheHitRate float64   `json:"ewma_cache_hit_rate"`
	RealizedCostPerM float64   `json:"realized_cost_per_1m"`
	LastScore        float64   `json:"last_score"`
	UpdatedAt        time.Time `json:"updated_at,omitempty"`
}

type adaptiveEntry struct {
	requests         int64
	successes        int64
	failures         int64
	ewmaLatencyMs    float64
	hasLatency       bool
	ewmaTTFTms       float64
	hasTTFT          bool
	ewmaErrorRate    float64
	ewmaCacheHitRate float64
	hasCacheHit      bool
	realizedCostPerM float64
	hasRealizedCost  bool
	lastScore        float64
	updatedAt        time.Time
}

// AdaptiveScorer ranks multi-provider / multi-deployment candidates using live
// EWMA latency/TTFT, realized cost per 1M tokens, error rate, and prompt-cache
// affinity. Lower composite penalty score wins. Safe for concurrent use.
type AdaptiveScorer struct {
	mu      sync.RWMutex
	cfg     AdaptiveScorerConfig
	entries map[string]*adaptiveEntry
}

// NewAdaptiveScorer constructs an AdaptiveScorer with optional custom weights.
func NewAdaptiveScorer(cfgs ...AdaptiveScorerConfig) *AdaptiveScorer {
	var cfg AdaptiveScorerConfig
	if len(cfgs) > 0 {
		cfg = cfgs[0]
	}
	return &AdaptiveScorer{
		cfg:     normalizeAdaptiveScorerConfig(cfg),
		entries: make(map[string]*adaptiveEntry),
	}
}

// RecordSuccess updates live EWMA latency, TTFT, error rate (decayed toward 0),
// prompt-cache hit ratio, and realized effective cost per 1M tokens for route id.
func (s *AdaptiveScorer) RecordSuccess(id string, latencyMs, ttftMs float64, usage *core.RelayUsage, inputCostPer1M, outputCostPer1M, cacheReadCostPer1M float64) {
	if s == nil {
		return
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	now := time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entryLocked(id)
	a := s.cfg.EWMAAlpha
	e.requests++
	e.successes++
	e.ewmaErrorRate = (1 - a) * e.ewmaErrorRate
	if latencyMs > 0 {
		if !e.hasLatency {
			e.ewmaLatencyMs = latencyMs
			e.hasLatency = true
		} else {
			e.ewmaLatencyMs = a*latencyMs + (1-a)*e.ewmaLatencyMs
		}
	}
	if ttftMs > 0 {
		if !e.hasTTFT {
			e.ewmaTTFTms = ttftMs
			e.hasTTFT = true
		} else {
			e.ewmaTTFTms = a*ttftMs + (1-a)*e.ewmaTTFTms
		}
	}
	if usage != nil {
		denom := usage.PromptTokens
		if cacheSum := usage.CacheReadTokens + usage.CacheCreationTokens; cacheSum > denom {
			denom = cacheSum
		}
		if denom > 0 {
			hit := float64(max(usage.CacheReadTokens, 0)) / float64(denom)
			if hit < 0 {
				hit = 0
			} else if hit > 1 {
				hit = 1
			}
			if !e.hasCacheHit {
				e.ewmaCacheHitRate = hit
				e.hasCacheHit = true
			} else {
				e.ewmaCacheHitRate = a*hit + (1-a)*e.ewmaCacheHitRate
			}
		}
		if effectiveCost, ok := effectiveCostPer1M(usage, inputCostPer1M, outputCostPer1M, cacheReadCostPer1M); ok {
			if !e.hasRealizedCost {
				e.realizedCostPerM = effectiveCost
				e.hasRealizedCost = true
			} else {
				e.realizedCostPerM = a*effectiveCost + (1-a)*e.realizedCostPerM
			}
		}
	}
	e.updatedAt = now
}

// RecordFailure records a route failure, increasing its EWMA error rate.
func (s *AdaptiveScorer) RecordFailure(id string) {
	if s == nil {
		return
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	now := time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entryLocked(id)
	a := s.cfg.EWMAAlpha
	e.requests++
	e.failures++
	if e.requests == 1 {
		e.ewmaErrorRate = 1.0
	} else {
		e.ewmaErrorRate = a*1.0 + (1-a)*e.ewmaErrorRate
	}
	e.updatedAt = now
}

// Rank returns candidates ordered from best (lowest composite penalty score) to worst.
// Cold-start candidates without enough samples, and ones whose price is unknown,
// receive neutral median baselines so they are fairly evaluated without
// artificially winning or starving.
func (s *AdaptiveScorer) Rank(candidates []AdaptiveCandidate) []AdaptiveCandidate {
	if len(candidates) <= 1 {
		return append([]AdaptiveCandidate(nil), candidates...)
	}
	if s == nil {
		return append([]AdaptiveCandidate(nil), candidates...)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	type scoredCandidate struct {
		cand       AdaptiveCandidate
		score      float64
		latencyMs  float64
		costPer1M  float64
		hasCost    bool
		errorRate  float64
		cacheHit   float64
		hasLatency bool
	}

	scored := make([]scoredCandidate, len(candidates))
	var knownLatencies, knownCosts []float64
	var maxLatency, maxCost float64

	for i, c := range candidates {
		sc := scoredCandidate{cand: c}
		baseCost := baselineCostPer1M(c)
		sc.costPer1M, sc.hasCost = baseCost, c.Free || baseCost > 0
		if e := s.entries[c.ID]; e != nil && e.requests >= int64(s.cfg.MinSamples) {
			if e.hasTTFT {
				sc.latencyMs = e.ewmaTTFTms
				sc.hasLatency = true
			} else if e.hasLatency {
				sc.latencyMs = e.ewmaLatencyMs
				sc.hasLatency = true
			}
			if sc.hasLatency {
				knownLatencies = append(knownLatencies, sc.latencyMs)
			}
			// A deployment can serve multiple models. Prior spend on another
			// model cannot turn a free offering into a paid one.
			if !c.Free && e.hasRealizedCost && e.realizedCostPerM > 0 {
				sc.costPer1M, sc.hasCost = e.realizedCostPerM, true
			}
			sc.errorRate = e.ewmaErrorRate
			if e.hasCacheHit {
				sc.cacheHit = e.ewmaCacheHitRate
			}
		}
		if sc.hasCost {
			knownCosts = append(knownCosts, sc.costPer1M)
		}
		scored[i] = sc
	}

	baselineLatency, baselineCost := medianFloat64(knownLatencies), medianFloat64(knownCosts)
	for i := range scored {
		if !scored[i].hasCost {
			scored[i].costPer1M = baselineCost
		}
		maxCost = max(maxCost, scored[i].costPer1M)
		if !scored[i].hasLatency {
			scored[i].latencyMs = baselineLatency
		}
		if scored[i].latencyMs > maxLatency {
			maxLatency = scored[i].latencyMs
		}
	}

	for i := range scored {
		var normLatency, normCost float64
		if maxLatency > 0 {
			normLatency = scored[i].latencyMs / maxLatency
		}
		if maxCost > 0 {
			normCost = scored[i].costPer1M / maxCost
		}
		cachePenalty := 1.0 - scored[i].cacheHit
		composite := s.cfg.LatencyWeight*normLatency +
			s.cfg.CostWeight*normCost +
			s.cfg.ErrorWeight*scored[i].errorRate +
			s.cfg.CacheAffinityWeight*cachePenalty
		scored[i].score = composite
		if e := s.entries[scored[i].cand.ID]; e != nil {
			e.lastScore = composite
		}
	}

	sort.SliceStable(scored, func(i, j int) bool {
		if math.Abs(scored[i].score-scored[j].score) > 1e-9 {
			return scored[i].score < scored[j].score
		}
		if scored[i].cand.BaseWeight != scored[j].cand.BaseWeight {
			return scored[i].cand.BaseWeight > scored[j].cand.BaseWeight
		}
		return scored[i].cand.ID < scored[j].cand.ID
	})

	out := make([]AdaptiveCandidate, len(scored))
	for i, sc := range scored {
		out[i] = sc.cand
	}
	return out
}

// Select chooses the highest-ranked candidate, skipping exclude when alternatives exist.
func (s *AdaptiveScorer) Select(candidates []AdaptiveCandidate, exclude string) (AdaptiveCandidate, bool) {
	if len(candidates) == 0 {
		return AdaptiveCandidate{}, false
	}
	filtered := candidates
	if exclude != "" && len(candidates) > 1 {
		alt := make([]AdaptiveCandidate, 0, len(candidates))
		for _, c := range candidates {
			if c.ID != exclude {
				alt = append(alt, c)
			}
		}
		if len(alt) > 0 {
			filtered = alt
		}
	}
	ranked := s.Rank(filtered)
	if len(ranked) == 0 {
		return AdaptiveCandidate{}, false
	}
	return ranked[0], true
}

// Snapshot returns a copy of all per-route adaptive telemetry metrics.
func (s *AdaptiveScorer) Snapshot() map[string]AdaptiveCandidateStats {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]AdaptiveCandidateStats, len(s.entries))
	for id, e := range s.entries {
		out[id] = AdaptiveCandidateStats{
			ID:               id,
			Requests:         e.requests,
			Successes:        e.successes,
			Failures:         e.failures,
			EWMALatencyMs:    e.ewmaLatencyMs,
			EWMATTFTms:       e.ewmaTTFTms,
			EWMAErrorRate:    e.ewmaErrorRate,
			EWMACacheHitRate: e.ewmaCacheHitRate,
			RealizedCostPerM: e.realizedCostPerM,
			LastScore:        e.lastScore,
			UpdatedAt:        e.updatedAt,
		}
	}
	return out
}

// Reset clears all accumulated adaptive route observations.
func (s *AdaptiveScorer) Reset() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = make(map[string]*adaptiveEntry)
}

func (s *AdaptiveScorer) entryLocked(id string) *adaptiveEntry {
	e := s.entries[id]
	if e == nil {
		e = &adaptiveEntry{}
		s.entries[id] = e
	}
	return e
}

func baselineCostPer1M(c AdaptiveCandidate) float64 {
	if c.Free || (c.InputCostPer1M <= 0 && c.OutputCostPer1M <= 0) {
		return 0
	}
	// Typical coding workloads skew ~75% input / ~25% output.
	return 0.75*math.Max(c.InputCostPer1M, 0) + 0.25*math.Max(c.OutputCostPer1M, 0)
}

func effectiveCostPer1M(usage *core.RelayUsage, inputPer1M, outputPer1M, cacheReadPer1M float64) (float64, bool) {
	if usage == nil || (inputPer1M <= 0 && outputPer1M <= 0) {
		return 0, false
	}
	totalTokens := usage.PromptTokens + usage.CompletionTokens
	if totalTokens <= 0 {
		return 0, false
	}
	if cacheReadPer1M <= 0 && inputPer1M > 0 {
		cacheReadPer1M = inputPer1M * 0.1
	}
	regularInput := usage.PromptTokens - usage.CacheReadTokens
	if regularInput < 0 {
		regularInput = 0
	}
	costUSD := (float64(regularInput)*inputPer1M +
		float64(max(usage.CacheReadTokens, 0))*cacheReadPer1M +
		float64(max(usage.CompletionTokens, 0))*outputPer1M) / 1_000_000.0
	return costUSD * 1_000_000.0 / float64(totalTokens), true
}

func medianFloat64(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	mid := len(cp) / 2
	if len(cp)%2 == 1 {
		return cp[mid]
	}
	return (cp[mid-1] + cp[mid]) / 2.0
}

// AdaptiveProvider binds a core.Provider with pricing and retry metadata for AdaptiveRouter.
type AdaptiveProvider struct {
	Name              string
	Provider          core.Provider
	Weight            int
	InputCostPer1M    float64
	OutputCostPer1M   float64
	CacheReadCostPer1 float64
}

// AdaptiveRouterOptions configures an AdaptiveRouter.
type AdaptiveRouterOptions struct {
	Providers      []AdaptiveProvider
	Scorer         *AdaptiveScorer
	ScorerConfig   AdaptiveScorerConfig
	CircuitBreaker *CircuitBreakerConfig
}

// AdaptiveRouter routes across multiple core.Providers using live EWMA latency,
// realized cost, error-rate, and prompt-cache affinity with circuit-breaker gating
// and automatic failover across ranked candidates.
type AdaptiveRouter struct {
	providers map[string]AdaptiveProvider
	order     []string
	scorer    *AdaptiveScorer
	cbConfig  CircuitBreakerConfig
	mu        sync.RWMutex
	breakers  map[string]*CircuitBreaker
}

var _ core.Provider = (*AdaptiveRouter)(nil)

// NewAdaptiveRouter validates and builds an AdaptiveRouter over opts.Providers.
func NewAdaptiveRouter(opts AdaptiveRouterOptions) (*AdaptiveRouter, error) {
	if len(opts.Providers) == 0 {
		return nil, fmt.Errorf("adaptive router: at least one provider is required")
	}
	providers := make(map[string]AdaptiveProvider, len(opts.Providers))
	order := make([]string, 0, len(opts.Providers))
	for _, p := range opts.Providers {
		name := strings.TrimSpace(p.Name)
		if name == "" && p.Provider != nil {
			name = strings.TrimSpace(p.Provider.Name())
		}
		if name == "" {
			return nil, fmt.Errorf("adaptive router: provider name is required")
		}
		if p.Provider == nil {
			return nil, fmt.Errorf("adaptive router: provider %q is nil", name)
		}
		if _, dup := providers[name]; dup {
			return nil, fmt.Errorf("adaptive router: duplicate provider %q", name)
		}
		p.Name = name
		if p.Weight <= 0 {
			p.Weight = 100
		}
		providers[name] = p
		order = append(order, name)
	}
	scorer := opts.Scorer
	if scorer == nil {
		scorer = NewAdaptiveScorer(opts.ScorerConfig)
	}
	cbCfg := DefaultCircuitBreakerConfig()
	if opts.CircuitBreaker != nil {
		cbCfg = *opts.CircuitBreaker
	}
	return &AdaptiveRouter{
		providers: providers,
		order:     order,
		scorer:    scorer,
		cbConfig:  cbCfg,
		breakers:  make(map[string]*CircuitBreaker, len(providers)),
	}, nil
}

// Name returns the router provider name.
func (r *AdaptiveRouter) Name() string { return "adaptive-router" }

// Scorer returns the live AdaptiveScorer backing route selection.
func (r *AdaptiveRouter) Scorer() *AdaptiveScorer { return r.scorer }

// Snapshot returns per-provider live adaptive routing statistics.
func (r *AdaptiveRouter) Snapshot() map[string]AdaptiveCandidateStats {
	return r.scorer.Snapshot()
}

// Ping checks health across ranked providers and succeeds if any responds cleanly.
func (r *AdaptiveRouter) Ping(ctx context.Context) error {
	var lastErr error
	for _, cand := range r.rankedCandidates() {
		if err := r.providers[cand.ID].Provider.Ping(ctx); err != nil {
			lastErr = err
			continue
		}
		return nil
	}
	if lastErr != nil {
		return fmt.Errorf("adaptive router: all providers failed ping: %w", lastErr)
	}
	return fmt.Errorf("adaptive router: no providers configured")
}

// Chat routes a blocking request to the top-scoring available provider, failing
// over across lower-ranked candidates on transient or billing/credit errors.
func (r *AdaptiveRouter) Chat(ctx context.Context, messages []core.RelayMessage, opts core.ChatOptions) (*core.RelayResponse, error) {
	ranked := r.rankedCandidates()
	var lastErr error
	for _, cand := range ranked {
		cb := r.breaker(cand.ID)
		if !cb.Allow() {
			continue
		}
		ap := r.providers[cand.ID]
		start := time.Now()
		resp, err := ap.Provider.Chat(ctx, messages, opts)
		if err == nil {
			cb.Success()
			var usage *core.RelayUsage
			if resp != nil {
				usage = resp.Usage
			}
			r.scorer.RecordSuccess(cand.ID, elapsedDurationMs(start), 0, usage, ap.InputCostPer1M, ap.OutputCostPer1M, ap.CacheReadCostPer1)
			return resp, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, err
		}
		if shouldRecordBreakerFailure(err) {
			cb.Failure()
			r.scorer.RecordFailure(cand.ID)
		}
		if !IsTransient(err) && !ShouldTryNextDeployment(err) {
			return nil, err
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no available providers")
	}
	return nil, fmt.Errorf("adaptive router: all providers failed: %w", lastErr)
}

// StreamChat routes a streaming request to the top-scoring available provider,
// recording live TTFT, stream latency, and merged prompt-cache usage as events stream.
func (r *AdaptiveRouter) StreamChat(ctx context.Context, messages []core.RelayMessage, opts core.ChatOptions) (*core.StreamResult, error) {
	ranked := r.rankedCandidates()
	var lastErr error
	for _, cand := range ranked {
		cb := r.breaker(cand.ID)
		if !cb.Allow() {
			continue
		}
		ap := r.providers[cand.ID]
		start := time.Now()
		result, err := ap.Provider.StreamChat(ctx, messages, opts)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return nil, err
			}
			if shouldRecordBreakerFailure(err) {
				cb.Failure()
				r.scorer.RecordFailure(cand.ID)
			}
			if !IsTransient(err) && !ShouldTryNextDeployment(err) {
				return nil, err
			}
			continue
		}

		var ttftMs float64
		var merged *core.RelayUsage
		recorded := false
		return core.TransformStreamResult(ctx, result, func(_ context.Context, evt core.RelayStreamEvent) (core.RelayStreamEvent, error) {
			if ttftMs == 0 {
				switch {
				case evt.TTFTms > 0:
					ttftMs = float64(evt.TTFTms)
				case evt.TTFT > 0:
					ttftMs = float64(evt.TTFT)
				case isOutputEvent(evt):
					ttftMs = elapsedDurationMs(start)
				}
			}
			if evt.Usage != nil {
				merged = core.MergeUsage(merged, evt.Usage)
			}
			if evt.Type == "done" && !recorded {
				recorded = true
				cb.Success()
				r.scorer.RecordSuccess(cand.ID, elapsedDurationMs(start), ttftMs, merged, ap.InputCostPer1M, ap.OutputCostPer1M, ap.CacheReadCostPer1)
			} else if isStreamFailureEvent(evt) && !recorded && ctx.Err() == nil {
				recorded = true
				cb.Failure()
				r.scorer.RecordFailure(cand.ID)
			}
			return evt, nil
		}), nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no available providers")
	}
	return nil, fmt.Errorf("adaptive router: all providers failed to start stream: %w", lastErr)
}

func (r *AdaptiveRouter) rankedCandidates() []AdaptiveCandidate {
	cands := make([]AdaptiveCandidate, 0, len(r.order))
	for _, name := range r.order {
		ap := r.providers[name]
		cands = append(cands, AdaptiveCandidate{
			ID:                ap.Name,
			BaseWeight:        ap.Weight,
			InputCostPer1M:    ap.InputCostPer1M,
			OutputCostPer1M:   ap.OutputCostPer1M,
			CacheReadCostPer1: ap.CacheReadCostPer1,
		})
	}
	return r.scorer.Rank(cands)
}

func (r *AdaptiveRouter) breaker(id string) *CircuitBreaker {
	r.mu.RLock()
	cb := r.breakers[id]
	r.mu.RUnlock()
	if cb != nil {
		return cb
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing := r.breakers[id]; existing != nil {
		return existing
	}
	cb = NewCircuitBreaker(r.cbConfig.Threshold, r.cbConfig.Cooldown)
	r.breakers[id] = cb
	return cb
}

func elapsedDurationMs(start time.Time) float64 {
	ms := float64(time.Since(start).Microseconds()) / 1000.0
	if ms < 0.001 {
		return 0.001
	}
	return ms
}
