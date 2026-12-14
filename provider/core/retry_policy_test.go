package core

import (
	"context"
	"testing"
	"time"
)

func TestResolveRetryPolicy_DefaultsAndValidation(t *testing.T) {
	t.Parallel()
	def, err := ResolveRetryPolicy(nil, "providers.deepseek.retryPolicy")
	if err != nil {
		t.Fatalf("ResolveRetryPolicy(nil) failed: %v", err)
	}
	if def.Mode != RetryPolicyNormal || def.MaxRetries != 5 || def.InitialDelay != 500*time.Millisecond || def.MaxDelay != 10*time.Second {
		t.Fatalf("unexpected default policy: %+v", def)
	}

	// initialDelay > maxDelay fails cross-field check
	_, err = ResolveRetryPolicy(&DSHRetryPolicyConfig{
		Mode: RetryPolicyNormal,
		Backoff: BackoffOptions{
			InitialDelay: 5 * time.Second,
			MaxDelay:     2 * time.Second,
		},
	}, "test")
	if err == nil {
		t.Fatal("expected error when initialDelay > maxDelay")
	}

	// empty RetryableCodes rejected
	_, err = ResolveRetryPolicy(&DSHRetryPolicyConfig{
		Mode:           RetryPolicyNormal,
		RetryableCodes: []FailureCode{},
	}, "test")
	if err == nil {
		t.Fatal("expected error when retryableCodes is empty")
	}

	// duplicate RetryableCodes rejected
	_, err = ResolveRetryPolicy(&DSHRetryPolicyConfig{
		Mode:           RetryPolicyNormal,
		RetryableCodes: []FailureCode{FailureCodeRateLimit, FailureCodeRateLimit},
	}, "test")
	if err == nil {
		t.Fatal("expected error on duplicate retryableCodes")
	}

	// always mode admits any non-aborted code
	always, err := ResolveRetryPolicy(&DSHRetryPolicyConfig{Mode: RetryPolicyAlways}, "test")
	if err != nil {
		t.Fatalf("ResolveRetryPolicy(always) failed: %v", err)
	}
	if !always.AllowsFailure(FailureSnapshot{Code: FailureCodeInvalidCredential}, 500) {
		t.Fatal("always mode must admit non-aborted failures regardless of count")
	}
	if always.AllowsFailure(FailureSnapshot{Code: FailureCodeAborted}, 0) {
		t.Fatal("always mode must never retry ABORTED")
	}
}

func TestRetryStateTracker_AndDelayBounds(t *testing.T) {
	t.Parallel()
	maxRetries := 2
	pol, err := ResolveRetryPolicy(&DSHRetryPolicyConfig{
		Mode:       RetryPolicyNormal,
		MaxRetries: &maxRetries,
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	tracker := NewRetryStateTracker()
	snap := FailureSnapshot{Code: FailureCodeRateLimit}

	n1, d1, ok1 := tracker.Decide("deepseek", pol, snap, func() float64 { return 1.0 })
	if !ok1 || n1 != 1 || d1 <= 0 || d1 > pol.MaxDelay {
		t.Fatalf("retry 1 unexpected: ok=%v n=%d d=%v", ok1, n1, d1)
	}
	// Provider Retry-After capped to MaxDelay
	n2, d2, ok2 := tracker.Decide("deepseek", pol, FailureSnapshot{Code: FailureCodeRateLimit, RetryAfter: 60 * time.Second}, nil)
	if !ok2 || n2 != 2 || d2 != pol.MaxDelay {
		t.Fatalf("retry 2 unexpected: ok=%v n=%d d=%v", ok2, n2, d2)
	}
	// Exhausted at MaxRetries=2
	if _, _, ok3 := tracker.Decide("deepseek", pol, snap, nil); ok3 {
		t.Fatal("expected retry 3 to be declined at maxRetries=2")
	}
	tracker.Reset()
	if _, _, okAfterReset := tracker.Decide("deepseek", pol, snap, nil); !okAfterReset {
		t.Fatal("expected retry admitted after Reset")
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if SleepRetryDelay(canceled, time.Second) {
		t.Fatal("expected canceled SleepRetryDelay to return false immediately")
	}
}
