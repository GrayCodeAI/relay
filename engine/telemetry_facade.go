package engine

import (
	"sort"
	"time"

	provobs "github.com/GrayCodeAI/relay/provider/observability"
	"github.com/GrayCodeAI/relay/router"
)

// AdaptiveRoutingConfig configures Engine-owned live multi-provider adaptive
// routing across EWMA latency/TTFT, realized cost per 1M tokens, error rate,
// and prompt-cache affinity. Pure engine DTO (zero internal symbol leaks).
type AdaptiveRoutingConfig struct {
	Enabled             bool    `json:"enabled"`
	LatencyWeight       float64 `json:"latency_weight,omitempty"`
	CostWeight          float64 `json:"cost_weight,omitempty"`
	ErrorWeight         float64 `json:"error_weight,omitempty"`
	CacheAffinityWeight float64 `json:"cache_affinity_weight,omitempty"`
	EWMAAlpha           float64 `json:"ewma_alpha,omitempty"`
	MinSamples          int     `json:"min_samples,omitempty"`
}

// RouteTelemetryStats reports live adaptive routing telemetry for one provider
// or deployment route. Contains zero secret material.
type RouteTelemetryStats struct {
	RouteID          string    `json:"route_id"`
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

// CacheBucketSnapshot is the host-safe view of aggregated prompt-cache hit-rate
// and latency metrics for a scope (overall, per-provider, or per-model).
type CacheBucketSnapshot struct {
	Calls               int64   `json:"calls"`
	CacheHitCalls       int64   `json:"cache_hit_calls"`
	PromptTokens        int64   `json:"prompt_tokens"`
	CacheReadTokens     int64   `json:"cache_read_tokens"`
	CacheCreationTokens int64   `json:"cache_creation_tokens"`
	CompletionTokens    int64   `json:"completion_tokens"`
	TokenHitRate        float64 `json:"token_hit_rate"`
	CallHitRate         float64 `json:"call_hit_rate"`
	CacheWriteRate      float64 `json:"cache_write_rate"`
	EWMATokenHitRate    float64 `json:"ewma_token_hit_rate"`
	EWMALatencyMs       float64 `json:"ewma_latency_ms"`
	EWMATTFTms          float64 `json:"ewma_ttft_ms"`
	EstimatedSavingsUSD float64 `json:"estimated_savings_usd"`
}

// CacheTelemetrySnapshot reports live prompt-cache hit ratios, token counts,
// TTFT, and estimated savings across an Engine or session-scoped tracker.
type CacheTelemetrySnapshot struct {
	CacheBucketSnapshot
	WindowedTokenHitRate float64                        `json:"windowed_token_hit_rate"`
	WindowSamples        int                            `json:"window_samples"`
	ByProvider           map[string]CacheBucketSnapshot `json:"by_provider,omitempty"`
	ByModel              map[string]CacheBucketSnapshot `json:"by_model,omitempty"`
	LastUpdated          time.Time                      `json:"last_updated,omitempty"`
}

// CacheTelemetrySample captures one host-observed usage and latency turn for
// session-scoped CacheHitTelemetry tracking.
type CacheTelemetrySample struct {
	Provider            string
	Model               string
	PromptTokens        int
	CacheReadTokens     int
	CacheCreationTokens int
	CompletionTokens    int
	LatencyMs           float64
	TTFTms              float64
	CostSavedUSD        float64
	Timestamp           time.Time
}

// CacheHitTelemetry is a concurrency-safe host facade wrapper around Relay's
// live prompt-cache hit-rate tracker. Hosts can use it per session without
// importing Relay's internal observability package.
type CacheHitTelemetry struct {
	inner *provobs.CacheHitTelemetry
}

// NewCacheHitTelemetry creates a standalone session-scoped cache hit-rate tracker.
func NewCacheHitTelemetry(windowSize int, ewmaAlpha float64) *CacheHitTelemetry {
	return &CacheHitTelemetry{
		inner: provobs.NewCacheHitTelemetry(provobs.CacheTelemetryConfig{
			WindowSize: windowSize,
			EWMAAlpha:  ewmaAlpha,
		}),
	}
}

// Record ingests one completed model call's prompt-cache usage and latency sample.
func (t *CacheHitTelemetry) Record(sample CacheTelemetrySample) {
	if t == nil || t.inner == nil {
		return
	}
	t.inner.Record(provobs.CacheSample{
		Provider:            sample.Provider,
		Model:               sample.Model,
		PromptTokens:        sample.PromptTokens,
		CacheReadTokens:     sample.CacheReadTokens,
		CacheCreationTokens: sample.CacheCreationTokens,
		CompletionTokens:    sample.CompletionTokens,
		LatencyMs:           sample.LatencyMs,
		TTFTms:              sample.TTFTms,
		CostSavedUSD:        sample.CostSavedUSD,
		Timestamp:           sample.Timestamp,
	})
}

// Snapshot returns an immutable point-in-time view of live prompt-cache telemetry.
func (t *CacheHitTelemetry) Snapshot() CacheTelemetrySnapshot {
	if t == nil || t.inner == nil {
		return CacheTelemetrySnapshot{}
	}
	return cacheTelemetrySnapshotFrom(t.inner.Snapshot())
}

// Reset clears accumulated prompt-cache telemetry.
func (t *CacheHitTelemetry) Reset() {
	if t == nil || t.inner == nil {
		return
	}
	t.inner.Reset()
}

// CacheTelemetry returns live prompt-cache hit-rate, TTFT, and estimated savings
// telemetry collected across all Generate and Stream calls made through this Engine.
// The savings leave out calls whose price the model list doesn't know.
func (e *Engine) CacheTelemetry() CacheTelemetrySnapshot {
	if e == nil || e.cacheTelemetry == nil {
		return CacheTelemetrySnapshot{}
	}
	return cacheTelemetrySnapshotFrom(e.cacheTelemetry.Snapshot())
}

// ResetCacheTelemetry clears the Engine's accumulated prompt-cache telemetry.
func (e *Engine) ResetCacheTelemetry() {
	if e == nil || e.cacheTelemetry == nil {
		return
	}
	e.cacheTelemetry.Reset()
}

// RouteTelemetry returns per-route adaptive telemetry sorted deterministically
// by RouteID. Returns nil when adaptive routing is disabled or has no samples.
func (e *Engine) RouteTelemetry() []RouteTelemetryStats {
	if e == nil || e.adaptiveScorer == nil {
		return nil
	}
	raw := e.adaptiveScorer.Snapshot()
	if len(raw) == 0 {
		return nil
	}
	out := make([]RouteTelemetryStats, 0, len(raw))
	for _, st := range raw {
		out = append(out, RouteTelemetryStats{
			RouteID:          st.ID,
			Requests:         st.Requests,
			Successes:        st.Successes,
			Failures:         st.Failures,
			EWMALatencyMs:    st.EWMALatencyMs,
			EWMATTFTms:       st.EWMATTFTms,
			EWMAErrorRate:    st.EWMAErrorRate,
			EWMACacheHitRate: st.EWMACacheHitRate,
			RealizedCostPerM: st.RealizedCostPerM,
			LastScore:        st.LastScore,
			UpdatedAt:        st.UpdatedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RouteID < out[j].RouteID })
	return out
}

// ResetRouteTelemetry clears accumulated adaptive routing telemetry on this Engine.
func (e *Engine) ResetRouteTelemetry() {
	if e == nil || e.adaptiveScorer == nil {
		return
	}
	e.adaptiveScorer.Reset()
}

func newAdaptiveScorerForEngine(cfg AdaptiveRoutingConfig) *router.AdaptiveScorer {
	if !cfg.Enabled {
		return nil
	}
	return router.NewAdaptiveScorer(router.AdaptiveScorerConfig{
		LatencyWeight:       cfg.LatencyWeight,
		CostWeight:          cfg.CostWeight,
		ErrorWeight:         cfg.ErrorWeight,
		CacheAffinityWeight: cfg.CacheAffinityWeight,
		EWMAAlpha:           cfg.EWMAAlpha,
		MinSamples:          cfg.MinSamples,
	})
}

func cacheBucketFrom(b provobs.CacheBucketMetrics) CacheBucketSnapshot {
	return CacheBucketSnapshot{
		Calls:               b.Calls,
		CacheHitCalls:       b.CacheHitCalls,
		PromptTokens:        b.PromptTokens,
		CacheReadTokens:     b.CacheReadTokens,
		CacheCreationTokens: b.CacheCreationTokens,
		CompletionTokens:    b.CompletionTokens,
		TokenHitRate:        b.TokenHitRate,
		CallHitRate:         b.CallHitRate,
		CacheWriteRate:      b.CacheWriteRate,
		EWMATokenHitRate:    b.EWMATokenHitRate,
		EWMALatencyMs:       b.EWMALatencyMs,
		EWMATTFTms:          b.EWMATTFTms,
		EstimatedSavingsUSD: b.EstimatedSavingsUSD,
	}
}

func cacheTelemetrySnapshotFrom(s provobs.CacheHitSnapshot) CacheTelemetrySnapshot {
	snap := CacheTelemetrySnapshot{
		CacheBucketSnapshot:  cacheBucketFrom(s.CacheBucketMetrics),
		WindowedTokenHitRate: s.WindowedTokenHitRate,
		WindowSamples:        s.WindowSamples,
		LastUpdated:          s.LastUpdated,
	}
	if len(s.ByProvider) > 0 {
		snap.ByProvider = make(map[string]CacheBucketSnapshot, len(s.ByProvider))
		for k, v := range s.ByProvider {
			snap.ByProvider[k] = cacheBucketFrom(v)
		}
	}
	if len(s.ByModel) > 0 {
		snap.ByModel = make(map[string]CacheBucketSnapshot, len(s.ByModel))
		for k, v := range s.ByModel {
			snap.ByModel[k] = cacheBucketFrom(v)
		}
	}
	return snap
}
