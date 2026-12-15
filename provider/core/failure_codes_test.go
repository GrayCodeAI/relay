package core

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestClassifyFailureCode(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		status int
		detail ProviderErrorDetail
		want   FailureCode
	}{
		{"context overflow", http.StatusBadRequest, ProviderErrorDetail{Code: "context_length_exceeded", Message: "maximum context length"}, FailureCodeContextWindowExceeded},
		{"quota exceeded", http.StatusTooManyRequests, ProviderErrorDetail{Message: "You exceeded your current quota"}, FailureCodeQuota},
		{"rate limit", http.StatusTooManyRequests, ProviderErrorDetail{Message: "slow down"}, FailureCodeRateLimit},
		{"invalid key", http.StatusUnauthorized, ProviderErrorDetail{Code: "invalid_api_key"}, FailureCodeInvalidCredential},
		{"auth 401", http.StatusUnauthorized, ProviderErrorDetail{}, FailureCodeAuth},
		{"unknown model", http.StatusNotFound, ProviderErrorDetail{Code: "model_not_found"}, FailureCodeUnknownModel},
		{"content refused", http.StatusBadRequest, ProviderErrorDetail{Type: "content_filter"}, FailureCodeContentRefused},
		{"server 503", http.StatusServiceUnavailable, ProviderErrorDetail{}, FailureCodeServer},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyFailureCode(tc.status, tc.detail); got != tc.want {
				t.Fatalf("ClassifyFailureCode = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNormalizeFailure_CodedAndRelayErrors(t *testing.T) {
	t.Parallel()
	snap := NormalizeFailure(&CodedError{
		Snapshot: FailureSnapshot{
			Message:       "must offload images",
			Code:          FailureCodeImageOffloadRequired,
			Status:        413,
			RetryAfter:    -5 * time.Second,
			OffloadImages: 3,
		},
	})
	if snap.Code != FailureCodeImageOffloadRequired || snap.OffloadImages != 3 || snap.RetryAfter != 0 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	relaySnap := NormalizeFailure(&RelayError{
		Provider:   "deepseek",
		Op:         "stream",
		StatusCode: http.StatusTooManyRequests,
		RequestID:  "req-xyz",
		Message:    "rate limit reached",
	})
	if relaySnap.Code != FailureCodeRateLimit || relaySnap.RequestID != "req-xyz" {
		t.Fatalf("unexpected relay snapshot: %+v", relaySnap)
	}

	if aborted := NormalizeFailure(context.Canceled); aborted.Code != FailureCodeAborted {
		t.Fatalf("expected ABORTED for canceled ctx, got %+v", aborted)
	}
}

func TestRetryChoiceHelpers(t *testing.T) {
	t.Parallel()
	if !IsRetryChoice(FailureCodeEmptyResponse) || !IsRetryChoice(FailureCodeInvalidToolArguments) {
		t.Fatal("expected EMPTY_RESPONSE and INVALID_TOOL_ARGUMENTS to be retry choices")
	}
	if IsRetryChoice(FailureCodeInvalidCredential) {
		t.Fatal("INVALID_CREDENTIAL must not be a retry choice")
	}
	defaults := DefaultRetryableFailureCodes()
	if len(defaults) == 0 {
		t.Fatal("expected non-empty default retryable failure codes")
	}
}
