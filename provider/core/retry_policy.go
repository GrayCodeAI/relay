package core

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
)

// RetryPolicyMode selects bounded ("normal") or unbounded ("always") retry semantics.
type RetryPolicyMode string

const (
	RetryPolicyNormal RetryPolicyMode = "normal"
	RetryPolicyAlways RetryPolicyMode = "always"

	defaultDSHMaxRetries     = 5
	defaultDSHInitialDelay   = 500 * time.Millisecond
	defaultDSHMaxDelay       = 10 * time.Second
	defaultDSHJitterRatio    = 0.1
	maxRetryTimerDelay       = 24 * 24 * time.Hour // bounded 32-bit-safe timer ceiling matching DSH MAX_TIMER_DELAY_MS (~24.85d)
	maxExponentialShiftPower = 62
)

// BackoffOptions configures bounded exponential backoff with symmetric jitter.
type BackoffOptions struct {
	InitialDelay time.Duration
	MaxDelay     time.Duration
	JitterRatio  *float64
}

// DSHRetryPolicyConfig describes provider-owned model-request retry configuration.
// Ported from DeepSeek-Harness @deepseek-ai/dsh-llm/retry-policy.
type DSHRetryPolicyConfig struct {
	Mode           RetryPolicyMode
	MaxRetries     *int
	RetryableCodes []FailureCode
	Backoff        BackoffOptions
}

// ResolvedRetryPolicy is the validated, immutable form captured per provider route.
type ResolvedRetryPolicy struct {
	Mode           RetryPolicyMode
	MaxRetries     int
	RetryableCodes []FailureCode
	InitialDelay   time.Duration
	MaxDelay       time.Duration
	JitterRatio    float64
}

// ResolveRetryPolicy validates, defaults, and detaches a DSHRetryPolicyConfig.
func ResolveRetryPolicy(cfg *DSHRetryPolicyConfig, path string) (ResolvedRetryPolicy, error) {
	if path == "" {
		path = "retryPolicy"
	}
	if cfg == nil {
		b, _ := resolveBackoff(BackoffOptions{}, path+".backoff")
		return ResolvedRetryPolicy{
			Mode:           RetryPolicyNormal,
			MaxRetries:     defaultDSHMaxRetries,
			RetryableCodes: DefaultRetryableFailureCodes(),
			InitialDelay:   b.initial,
			MaxDelay:       b.maxDelay,
			JitterRatio:    b.jitterRatio,
		}, nil
	}

	b, err := resolveBackoff(cfg.Backoff, path+".backoff")
	if err != nil {
		return ResolvedRetryPolicy{}, err
	}

	switch cfg.Mode {
	case "", RetryPolicyNormal:
		maxRetries := defaultDSHMaxRetries
		if cfg.MaxRetries != nil {
			maxRetries = *cfg.MaxRetries
		}
		if maxRetries < 0 {
			return ResolvedRetryPolicy{}, fmt.Errorf("%s.maxRetries must be non-negative (got %d)", path, maxRetries)
		}
		codes := DefaultRetryableFailureCodes()
		if cfg.RetryableCodes != nil {
			if len(cfg.RetryableCodes) == 0 {
				return ResolvedRetryPolicy{}, fmt.Errorf("%s.retryableCodes must not be empty", path)
			}
			seen := make(map[FailureCode]struct{}, len(cfg.RetryableCodes))
			codes = make([]FailureCode, 0, len(cfg.RetryableCodes))
			for _, c := range cfg.RetryableCodes {
				if strings.TrimSpace(string(c)) == "" {
					return ResolvedRetryPolicy{}, fmt.Errorf("%s.retryableCodes must contain only non-empty codes", path)
				}
				if _, dup := seen[c]; dup {
					return ResolvedRetryPolicy{}, fmt.Errorf("%s.retryableCodes must not contain duplicate %q", path, c)
				}
				seen[c] = struct{}{}
				codes = append(codes, c)
			}
		}
		return ResolvedRetryPolicy{
			Mode:           RetryPolicyNormal,
			MaxRetries:     maxRetries,
			RetryableCodes: codes,
			InitialDelay:   b.initial,
			MaxDelay:       b.maxDelay,
			JitterRatio:    b.jitterRatio,
		}, nil

	case RetryPolicyAlways:
		return ResolvedRetryPolicy{
			Mode:         RetryPolicyAlways,
			InitialDelay: b.initial,
			MaxDelay:     b.maxDelay,
			JitterRatio:  b.jitterRatio,
		}, nil

	default:
		return ResolvedRetryPolicy{}, fmt.Errorf("%s.mode must be %q or %q (got %q)", path, RetryPolicyNormal, RetryPolicyAlways, cfg.Mode)
	}
}

type resolvedBackoff struct {
	initial     time.Duration
	maxDelay    time.Duration
	jitterRatio float64
}

func resolveBackoff(opts BackoffOptions, path string) (resolvedBackoff, error) {
	initial := opts.InitialDelay
	if initial == 0 {
		initial = defaultDSHInitialDelay
	}
	maxDelay := opts.MaxDelay
	if maxDelay == 0 {
		maxDelay = defaultDSHMaxDelay
	}
	jitterRatio := defaultDSHJitterRatio
	if opts.JitterRatio != nil {
		jitterRatio = *opts.JitterRatio
	}
	if initial <= 0 || initial > maxRetryTimerDelay {
		return resolvedBackoff{}, fmt.Errorf("%s.initialDelay must be > 0 and <= %s", path, maxRetryTimerDelay)
	}
	if maxDelay <= 0 || maxDelay > maxRetryTimerDelay {
		return resolvedBackoff{}, fmt.Errorf("%s.maxDelay must be > 0 and <= %s", path, maxRetryTimerDelay)
	}
	if initial > maxDelay {
		return resolvedBackoff{}, fmt.Errorf("%s.initialDelay (%s) must be <= maxDelay (%s)", path, initial, maxDelay)
	}
	if math.IsNaN(jitterRatio) || math.IsInf(jitterRatio, 0) || jitterRatio < 0 || jitterRatio > 1 {
		return resolvedBackoff{}, fmt.Errorf("%s.jitterRatio must be in [0, 1]", path)
	}
	return resolvedBackoff{
		initial:     initial,
		maxDelay:    maxDelay,
		jitterRatio: jitterRatio,
	}, nil
}

// PolicyKey returns the deterministic canonical identifier for a policy used to
// scope retry counters across provider/policy changes.
func (p ResolvedRetryPolicy) PolicyKey() string {
	if p.Mode == RetryPolicyAlways {
		raw, _ := json.Marshal([]any{p.Mode, p.InitialDelay.Milliseconds(), p.MaxDelay.Milliseconds(), p.JitterRatio})
		return string(raw)
	}
	sorted := make([]string, len(p.RetryableCodes))
	for i, c := range p.RetryableCodes {
		sorted[i] = string(c)
	}
	sort.Strings(sorted)
	raw, _ := json.Marshal([]any{p.Mode, p.MaxRetries, sorted, p.InitialDelay.Milliseconds(), p.MaxDelay.Milliseconds(), p.JitterRatio})
	return string(raw)
}

// AllowsFailure reports whether a failure with snap.Code is retry-eligible under p
// given prior attempt count retriesSoFar (0 before the first retry).
func (p ResolvedRetryPolicy) AllowsFailure(snap FailureSnapshot, retriesSoFar int) bool {
	if snap.Code == FailureCodeAborted {
		return false
	}
	if p.Mode == RetryPolicyAlways {
		return true
	}
	if retriesSoFar >= p.MaxRetries {
		return false
	}
	for _, allowed := range p.RetryableCodes {
		if allowed == snap.Code {
			return true
		}
	}
	return false
}

// NextDelay computes the retry wait for 1-based retry ordinal retry, honoring
// snap.RetryAfter up to p.MaxDelay when provided, and applying symmetric
// jitter around exponential backoff otherwise.
func (p ResolvedRetryPolicy) NextDelay(retry int, snap FailureSnapshot, sample01 func() float64) time.Duration {
	if retry < 1 {
		retry = 1
	}
	if snap.RetryAfter > 0 {
		if snap.RetryAfter > p.MaxDelay {
			return p.MaxDelay
		}
		return snap.RetryAfter
	}
	exp := retry - 1
	if exp > maxExponentialShiftPower {
		exp = maxExponentialShiftPower
	}
	baseMs := float64(p.InitialDelay.Milliseconds()) * math.Pow(2, float64(exp))
	cappedMs := math.Min(baseMs, float64(p.MaxDelay.Milliseconds()))
	u := 0.5
	if sample01 != nil {
		u = sample01()
		if math.IsNaN(u) || u < 0 {
			u = 0
		} else if u > 1 {
			u = 1
		}
	}
	jitterMult := 1 - p.JitterRatio + 2*p.JitterRatio*u
	delayMs := math.Min(cappedMs*jitterMult, float64(p.MaxDelay.Milliseconds()))
	if delayMs < 0 {
		return 0
	}
	return time.Duration(math.Round(delayMs)) * time.Millisecond
}

// SleepRetryDelay blocks for delay or until ctx is canceled.
func SleepRetryDelay(ctx context.Context, delay time.Duration) bool {
	if delay <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// RetryStateTracker tracks consecutive retry attempts keyed by (provider, policyKey)
// matching DSH @deepseek-ai/dsh-llm-retry state semantics.
type RetryStateTracker struct {
	mu     sync.Mutex
	counts map[string]int
}

// NewRetryStateTracker creates an initialized tracker.
func NewRetryStateTracker() *RetryStateTracker {
	return &RetryStateTracker{counts: make(map[string]int)}
}

// Reset clears accumulated retry state (call on step/turn boundaries).
func (t *RetryStateTracker) Reset() {
	if t == nil {
		return
	}
	t.mu.Lock()
	clear(t.counts)
	t.mu.Unlock()
}

// Decide evaluates whether to schedule another retry for (provider, policy, snap),
// incrementing the counter and returning the computed delay when admitted.
func (t *RetryStateTracker) Decide(provider string, policy ResolvedRetryPolicy, snap FailureSnapshot, sample01 func() float64) (retryNum int, delay time.Duration, retry bool) {
	if t == nil {
		if !policy.AllowsFailure(snap, 0) {
			return 0, 0, false
		}
		return 1, policy.NextDelay(1, snap, sample01), true
	}
	key := provider + "|" + policy.PolicyKey()
	t.mu.Lock()
	defer t.mu.Unlock()
	prev := t.counts[key]
	if !policy.AllowsFailure(snap, prev) {
		return 0, 0, false
	}
	next := prev + 1
	t.counts[key] = next
	return next, policy.NextDelay(next, snap, sample01), true
}
