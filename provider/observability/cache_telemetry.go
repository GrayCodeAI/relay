package observability

import (
	"context"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/GrayCodeAI/relay/llm"
	"github.com/GrayCodeAI/relay/provider/core"
)

const (
	defaultCacheEWMAAlpha  = 0.25
	defaultCacheWindowSize = 200
)

// CacheTelemetryConfig controls rolling-window and EWMA tracking for live
// prompt-cache hit-rate telemetry. Zero values use safe production defaults.
type CacheTelemetryConfig struct {
	// EWMAAlpha controls exponential smoothing weight in (0, 1]. Default: 0.25.
	EWMAAlpha float64
	// WindowSize caps the rolling sample ring buffer. Default: 200.
	WindowSize int
	// OnSample is an optional callback invoked outside the internal lock after
	// each recorded sample.
	OnSample func(CacheSample)
	// InputPrice returns the USD price of one input token, 0 when it is unknown
	// or free. Default: PricePerToken, a guess from the model's name.
	InputPrice func(provider, model string) float64
}

// CacheSample describes one completed request or stream turn's prompt-cache
// and latency observation. Contains zero secret material.
type CacheSample struct {
	Provider            string    `json:"provider,omitempty"`
	Model               string    `json:"model,omitempty"`
	PromptTokens        int       `json:"prompt_tokens"`
	CacheReadTokens     int       `json:"cache_read_tokens"`
	CacheCreationTokens int       `json:"cache_creation_tokens"`
	CompletionTokens    int       `json:"completion_tokens"`
	LatencyMs           float64   `json:"latency_ms,omitempty"`
	TTFTms              float64   `json:"ttft_ms,omitempty"`
	CostSavedUSD        float64   `json:"cost_saved_usd,omitempty"`
	Timestamp           time.Time `json:"timestamp"`
}

// CacheBucketMetrics aggregates prompt-cache hit ratios, token totals,
// latencies, and estimated savings for a scope (overall, per-provider, or per-model).
type CacheBucketMetrics struct {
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

// CacheHitSnapshot is an immutable point-in-time view of live prompt-cache
// effectiveness across all recorded calls, the rolling window, providers, and models.
type CacheHitSnapshot struct {
	CacheBucketMetrics
	WindowedTokenHitRate float64                       `json:"windowed_token_hit_rate"`
	WindowSamples        int                           `json:"window_samples"`
	ByProvider           map[string]CacheBucketMetrics `json:"by_provider,omitempty"`
	ByModel              map[string]CacheBucketMetrics `json:"by_model,omitempty"`
	LastUpdated          time.Time                     `json:"last_updated,omitempty"`
}

type cacheBucketState struct {
	calls               int64
	cacheHitCalls       int64
	promptTokens        int64
	cacheReadTokens     int64
	cacheCreationTokens int64
	completionTokens    int64
	ewmaTokenHitRate    float64
	hasTokenHitSample   bool
	ewmaLatencyMs       float64
	hasLatencySample    bool
	ewmaTTFTms          float64
	hasTTFTSample       bool
	estimatedSavingsUSD float64
}

func (b *cacheBucketState) record(sample CacheSample, alpha float64) {
	b.calls++
	if sample.CacheReadTokens > 0 {
		b.cacheHitCalls++
	}
	denom := normalizedPromptDenominator(sample.PromptTokens, sample.CacheReadTokens, sample.CacheCreationTokens)
	b.promptTokens += int64(denom)
	b.cacheReadTokens += int64(maxInt(sample.CacheReadTokens, 0))
	b.cacheCreationTokens += int64(maxInt(sample.CacheCreationTokens, 0))
	b.completionTokens += int64(maxInt(sample.CompletionTokens, 0))
	b.estimatedSavingsUSD += math.Max(sample.CostSavedUSD, 0)

	if denom > 0 {
		sampleHit := clampUnit(float64(maxInt(sample.CacheReadTokens, 0)) / float64(denom))
		if !b.hasTokenHitSample {
			b.ewmaTokenHitRate = sampleHit
			b.hasTokenHitSample = true
		} else {
			b.ewmaTokenHitRate = alpha*sampleHit + (1-alpha)*b.ewmaTokenHitRate
		}
	}
	if sample.LatencyMs > 0 {
		if !b.hasLatencySample {
			b.ewmaLatencyMs = sample.LatencyMs
			b.hasLatencySample = true
		} else {
			b.ewmaLatencyMs = alpha*sample.LatencyMs + (1-alpha)*b.ewmaLatencyMs
		}
	}
	if sample.TTFTms > 0 {
		if !b.hasTTFTSample {
			b.ewmaTTFTms = sample.TTFTms
			b.hasTTFTSample = true
		} else {
			b.ewmaTTFTms = alpha*sample.TTFTms + (1-alpha)*b.ewmaTTFTms
		}
	}
}

func (b *cacheBucketState) metrics() CacheBucketMetrics {
	m := CacheBucketMetrics{
		Calls:               b.calls,
		CacheHitCalls:       b.cacheHitCalls,
		PromptTokens:        b.promptTokens,
		CacheReadTokens:     b.cacheReadTokens,
		CacheCreationTokens: b.cacheCreationTokens,
		CompletionTokens:    b.completionTokens,
		EWMATokenHitRate:    clampUnit(b.ewmaTokenHitRate),
		EWMALatencyMs:       b.ewmaLatencyMs,
		EWMATTFTms:          b.ewmaTTFTms,
		EstimatedSavingsUSD: b.estimatedSavingsUSD,
	}
	if b.calls > 0 {
		m.CallHitRate = clampUnit(float64(b.cacheHitCalls) / float64(b.calls))
	}
	if b.promptTokens > 0 {
		m.TokenHitRate = clampUnit(float64(b.cacheReadTokens) / float64(b.promptTokens))
		m.CacheWriteRate = clampUnit(float64(b.cacheCreationTokens) / float64(b.promptTokens))
	}
	return m
}

// CacheHitTelemetry tracks live prompt-cache hit rates (token-weighted, call-level,
// EWMA, and rolling-window), TTFT, and estimated savings across calls and streams.
// Safe for concurrent use.
type CacheHitTelemetry struct {
	mu          sync.RWMutex
	alpha       float64
	windowSize  int
	onSample    func(CacheSample)
	inputPrice  func(provider, model string) float64
	overall     cacheBucketState
	byProvider  map[string]*cacheBucketState
	byModel     map[string]*cacheBucketState
	window      []CacheSample
	windowIndex int
	windowCount int
	lastUpdated time.Time
}

// NewCacheHitTelemetry creates a concurrency-safe live prompt-cache tracker.
func NewCacheHitTelemetry(cfgs ...CacheTelemetryConfig) *CacheHitTelemetry {
	var cfg CacheTelemetryConfig
	if len(cfgs) > 0 {
		cfg = cfgs[0]
	}
	alpha := cfg.EWMAAlpha
	if alpha <= 0 || alpha > 1 || math.IsNaN(alpha) {
		alpha = defaultCacheEWMAAlpha
	}
	windowSize := cfg.WindowSize
	if windowSize <= 0 {
		windowSize = defaultCacheWindowSize
	}
	inputPrice := cfg.InputPrice
	if inputPrice == nil {
		inputPrice = func(_, model string) float64 { return PricePerToken(model, true) }
	}
	return &CacheHitTelemetry{
		alpha:      alpha,
		windowSize: windowSize,
		onSample:   cfg.OnSample,
		inputPrice: inputPrice,
		byProvider: make(map[string]*cacheBucketState),
		byModel:    make(map[string]*cacheBucketState),
		window:     make([]CacheSample, windowSize),
	}
}

// Record ingests one completed call or stream sample into the tracker.
func (t *CacheHitTelemetry) Record(sample CacheSample) {
	if t == nil {
		return
	}
	sample.Provider = strings.TrimSpace(sample.Provider)
	sample.Model = strings.TrimSpace(sample.Model)
	sample.PromptTokens = maxInt(sample.PromptTokens, 0)
	sample.CacheReadTokens = maxInt(sample.CacheReadTokens, 0)
	sample.CacheCreationTokens = maxInt(sample.CacheCreationTokens, 0)
	sample.CompletionTokens = maxInt(sample.CompletionTokens, 0)
	if sample.Timestamp.IsZero() {
		sample.Timestamp = time.Now().UTC()
	}
	if sample.CostSavedUSD <= 0 && sample.CacheReadTokens > 0 {
		// Cached input tokens typically save ~90% of base input token cost.
		sample.CostSavedUSD = float64(sample.CacheReadTokens) * 0.9 * t.inputPrice(sample.Provider, sample.Model)
	}

	t.mu.Lock()
	t.overall.record(sample, t.alpha)
	if sample.Provider != "" {
		b := t.byProvider[sample.Provider]
		if b == nil {
			b = &cacheBucketState{}
			t.byProvider[sample.Provider] = b
		}
		b.record(sample, t.alpha)
	}
	if sample.Model != "" {
		b := t.byModel[sample.Model]
		if b == nil {
			b = &cacheBucketState{}
			t.byModel[sample.Model] = b
		}
		b.record(sample, t.alpha)
	}
	t.window[t.windowIndex] = sample
	t.windowIndex = (t.windowIndex + 1) % t.windowSize
	if t.windowCount < t.windowSize {
		t.windowCount++
	}
	t.lastUpdated = sample.Timestamp
	cb := t.onSample
	t.mu.Unlock()

	if cb != nil {
		cb(sample)
	}
}

// Snapshot returns a consistent, concurrency-safe point-in-time telemetry view.
func (t *CacheHitTelemetry) Snapshot() CacheHitSnapshot {
	if t == nil {
		return CacheHitSnapshot{}
	}
	t.mu.RLock()
	defer t.mu.RUnlock()

	snap := CacheHitSnapshot{
		CacheBucketMetrics: t.overall.metrics(),
		WindowSamples:      t.windowCount,
		LastUpdated:        t.lastUpdated,
	}
	var winPrompt, winCacheRead int64
	for i := 0; i < t.windowCount; i++ {
		s := t.window[i]
		winPrompt += int64(normalizedPromptDenominator(s.PromptTokens, s.CacheReadTokens, s.CacheCreationTokens))
		winCacheRead += int64(maxInt(s.CacheReadTokens, 0))
	}
	if winPrompt > 0 {
		snap.WindowedTokenHitRate = clampUnit(float64(winCacheRead) / float64(winPrompt))
	}
	if len(t.byProvider) > 0 {
		snap.ByProvider = make(map[string]CacheBucketMetrics, len(t.byProvider))
		for k, v := range t.byProvider {
			snap.ByProvider[k] = v.metrics()
		}
	}
	if len(t.byModel) > 0 {
		snap.ByModel = make(map[string]CacheBucketMetrics, len(t.byModel))
		for k, v := range t.byModel {
			snap.ByModel[k] = v.metrics()
		}
	}
	return snap
}

// Reset clears all accumulated telemetry counters and rolling samples.
func (t *CacheHitTelemetry) Reset() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.overall = cacheBucketState{}
	t.byProvider = make(map[string]*cacheBucketState)
	t.byModel = make(map[string]*cacheBucketState)
	clear(t.window)
	t.windowIndex = 0
	t.windowCount = 0
	t.lastUpdated = time.Time{}
}

// CacheTelemetryProvider wraps a core.Provider and synchronously records live
// prompt-cache hit-rate and TTFT/latency metrics for both blocking and streaming
// calls into a shared CacheHitTelemetry instance.
type CacheTelemetryProvider struct {
	inner     Provider
	telemetry *CacheHitTelemetry
}

var _ Provider = (*CacheTelemetryProvider)(nil)

// NewCacheTelemetryProvider decorates inner with prompt-cache telemetry tracking.
// If telemetry is nil, a default CacheHitTelemetry instance is created.
func NewCacheTelemetryProvider(inner Provider, telemetry *CacheHitTelemetry) *CacheTelemetryProvider {
	if telemetry == nil {
		telemetry = NewCacheHitTelemetry()
	}
	return &CacheTelemetryProvider{inner: inner, telemetry: telemetry}
}

// Telemetry returns the underlying live telemetry tracker.
func (p *CacheTelemetryProvider) Telemetry() *CacheHitTelemetry {
	return p.telemetry
}

// Name returns the wrapped provider's name.
func (p *CacheTelemetryProvider) Name() string {
	return p.inner.Name()
}

// Ping delegates to the wrapped provider.
func (p *CacheTelemetryProvider) Ping(ctx context.Context) error {
	return p.inner.Ping(ctx)
}

// Chat executes a blocking call and records its prompt-cache usage and latency.
func (p *CacheTelemetryProvider) Chat(ctx context.Context, messages []RelayMessage, opts ChatOptions) (*RelayResponse, error) {
	start := time.Now()
	resp, err := p.inner.Chat(ctx, messages, opts)
	if err != nil {
		return nil, err
	}
	if resp != nil && resp.Usage != nil {
		providerName, modelName := resolveSampleIdentity(p.inner.Name(), opts, resp.Route)
		p.telemetry.Record(CacheSample{
			Provider:            providerName,
			Model:               modelName,
			PromptTokens:        resp.Usage.PromptTokens,
			CacheReadTokens:     resp.Usage.CacheReadTokens,
			CacheCreationTokens: resp.Usage.CacheCreationTokens,
			CompletionTokens:    resp.Usage.CompletionTokens,
			LatencyMs:           elapsedMs(start),
			Timestamp:           time.Now().UTC(),
		})
	}
	return resp, nil
}

// StreamChat intercepts streaming events synchronously via core.TransformStreamResult,
// capturing TTFT, route updates, and merged token usage before forwarding terminal events.
func (p *CacheTelemetryProvider) StreamChat(ctx context.Context, messages []RelayMessage, opts ChatOptions) (*StreamResult, error) {
	start := time.Now()
	result, err := p.inner.StreamChat(ctx, messages, opts)
	if err != nil {
		return nil, err
	}

	providerName := strings.TrimSpace(opts.Provider)
	if providerName == "" {
		providerName = strings.TrimSpace(p.inner.Name())
	}
	modelName := strings.TrimSpace(opts.Model)
	var ttftMs float64
	var mergedUsage *core.RelayUsage
	recordedForSegment := false

	flushUsage := func() {
		if mergedUsage == nil || recordedForSegment {
			return
		}
		p.telemetry.Record(CacheSample{
			Provider:            providerName,
			Model:               modelName,
			PromptTokens:        mergedUsage.PromptTokens,
			CacheReadTokens:     mergedUsage.CacheReadTokens,
			CacheCreationTokens: mergedUsage.CacheCreationTokens,
			CompletionTokens:    mergedUsage.CompletionTokens,
			LatencyMs:           elapsedMs(start),
			TTFTms:              ttftMs,
			Timestamp:           time.Now().UTC(),
		})
		recordedForSegment = true
	}

	return core.TransformStreamResult(ctx, result, func(_ context.Context, evt RelayStreamEvent) (RelayStreamEvent, error) {
		if evt.Route != nil {
			if strings.TrimSpace(evt.Route.Provider) != "" {
				providerName = strings.TrimSpace(evt.Route.Provider)
			}
			if strings.TrimSpace(evt.Route.Model) != "" {
				modelName = strings.TrimSpace(evt.Route.Model)
			}
		}
		if ttftMs == 0 {
			switch {
			case evt.TTFTms > 0:
				ttftMs = float64(evt.TTFTms)
			case evt.TTFT > 0:
				ttftMs = float64(evt.TTFT)
			case evt.Type == "content" || evt.Type == "thinking" || evt.Type == "tool_call" || evt.Content != "" || evt.Thinking != "" || evt.ToolCall != nil:
				ttftMs = elapsedMs(start)
			}
		}
		if evt.Type == "continuation" {
			flushUsage()
			mergedUsage = nil
			recordedForSegment = false
			return evt, nil
		}
		if evt.Usage != nil {
			mergedUsage = core.MergeUsage(mergedUsage, evt.Usage)
		}
		if evt.Type == "done" {
			flushUsage()
		}
		return evt, nil
	}), nil
}

func resolveSampleIdentity(innerName string, opts ChatOptions, route *llm.ResolvedRoute) (string, string) {
	provider := strings.TrimSpace(opts.Provider)
	model := strings.TrimSpace(opts.Model)
	if route != nil {
		if strings.TrimSpace(route.Provider) != "" {
			provider = strings.TrimSpace(route.Provider)
		}
		if strings.TrimSpace(route.Model) != "" {
			model = strings.TrimSpace(route.Model)
		}
	}
	if provider == "" {
		provider = strings.TrimSpace(innerName)
	}
	return provider, model
}

func normalizedPromptDenominator(promptTokens, cacheReadTokens, cacheCreationTokens int) int {
	p := maxInt(promptTokens, 0)
	cacheSum := maxInt(cacheReadTokens, 0) + maxInt(cacheCreationTokens, 0)
	if cacheSum > p {
		return cacheSum
	}
	return p
}

func clampUnit(v float64) float64 {
	if math.IsNaN(v) || v <= 0 {
		return 0
	}
	if v >= 1 {
		return 1
	}
	return v
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func elapsedMs(start time.Time) float64 {
	ms := float64(time.Since(start).Microseconds()) / 1000.0
	if ms < 0.001 {
		return 0.001
	}
	return ms
}
