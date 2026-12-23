package core

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/GrayCodeAI/relay/types"
)

// FailureCode identifies a canonical provider-neutral failure category.
// Ported from DeepSeek-Harness @deepseek-ai/dsh-llm/error.
type FailureCode string

const (
	FailureCodeAborted                    FailureCode = "ABORTED"
	FailureCodeAccountQuota               FailureCode = "ACCOUNT_QUOTA"
	FailureCodeAccountSignInRequired      FailureCode = "ACCOUNT_SIGN_IN_REQUIRED"
	FailureCodeAccountTokenInvalid        FailureCode = "ACCOUNT_TOKEN_INVALID"
	FailureCodeAuth                       FailureCode = "AUTH"
	FailureCodeClientUpgradeRequired      FailureCode = "CLIENT_UPGRADE_REQUIRED"
	FailureCodeContentRefused             FailureCode = "CONTENT_REFUSED"
	FailureCodeContextWindowExceeded      FailureCode = "CONTEXT_WINDOW_EXCEEDED"
	FailureCodeDiscoveryFailed            FailureCode = "DISCOVERY_FAILED"
	FailureCodeEmptyResponse              FailureCode = "EMPTY_RESPONSE"
	FailureCodeFilesAPI                   FailureCode = "FILES_API"
	FailureCodeImageOffloadRequired       FailureCode = "IMAGE_OFFLOAD_REQUIRED"
	FailureCodeInvalidCredential          FailureCode = "INVALID_CREDENTIAL"
	FailureCodeInvalidReplayState         FailureCode = "INVALID_REPLAY_STATE"
	FailureCodeInvalidRequest             FailureCode = "INVALID_REQUEST"
	FailureCodeInvalidResponse            FailureCode = "INVALID_RESPONSE"
	FailureCodeInvalidToolArguments       FailureCode = "INVALID_TOOL_ARGUMENTS"
	FailureCodeMalformedResponse          FailureCode = "MALFORMED_RESPONSE"
	FailureCodeMissingCredential          FailureCode = "MISSING_CREDENTIAL"
	FailureCodeModelUnsupported           FailureCode = "MODEL_UNSUPPORTED"
	FailureCodeQuota                      FailureCode = "QUOTA"
	FailureCodeRateLimit                  FailureCode = "RATE_LIMIT"
	FailureCodeRequestExtension           FailureCode = "REQUEST_EXTENSION"
	FailureCodeServer                     FailureCode = "SERVER"
	FailureCodeStreamClosed               FailureCode = "STREAM_CLOSED"
	FailureCodeTimeout                    FailureCode = "TIMEOUT"
	FailureCodeTransport                  FailureCode = "TRANSPORT"
	FailureCodeUnknown                    FailureCode = "UNKNOWN"
	FailureCodeUnknownModel               FailureCode = "UNKNOWN_MODEL"
	FailureCodeUnsupportedContent         FailureCode = "UNSUPPORTED_CONTENT"
	FailureCodeUnsupportedOption          FailureCode = "UNSUPPORTED_OPTION"
	FailureCodeUnsupportedReasoningEffort FailureCode = "UNSUPPORTED_REASONING_EFFORT"
)

var retryChoiceCodes = map[FailureCode]bool{
	FailureCodeEmptyResponse:        true,
	FailureCodeInvalidToolArguments: true,
	FailureCodeMalformedResponse:    true,
	FailureCodeQuota:                true,
	FailureCodeRateLimit:            true,
	FailureCodeServer:               true,
	FailureCodeStreamClosed:         true,
	FailureCodeTimeout:              true,
	FailureCodeTransport:            true,
}

var defaultRetryableFailureCodes = []FailureCode{
	FailureCodeEmptyResponse,
	FailureCodeInvalidToolArguments,
	FailureCodeRateLimit,
	FailureCodeServer,
	FailureCodeTimeout,
	FailureCodeTransport,
}

// DefaultRetryableFailureCodes returns the DSH default transient failure codes
// safe for automated retries before user-visible output is emitted.
func DefaultRetryableFailureCodes() []FailureCode {
	out := make([]FailureCode, len(defaultRetryableFailureCodes))
	copy(out, defaultRetryableFailureCodes)
	return out
}

// IsRetryChoice reports whether code may be offered as a selectable retry
// condition in provider retry policies.
func IsRetryChoice(code FailureCode) bool {
	return retryChoiceCodes[code]
}

// FailureSnapshot captures serializable, provider-neutral failure facts
// normalized at a provider adapter boundary.
type FailureSnapshot struct {
	Message       string
	Code          FailureCode
	Status        int
	RetryAfter    time.Duration
	RequestID     string
	OffloadImages int
}

// CodedFailure is an error exposing a canonical DSH FailureSnapshot.
type CodedFailure interface {
	error
	FailureSnapshot() FailureSnapshot
}

// CodedError carries an explicit FailureSnapshot while wrapping an optional cause.
type CodedError struct {
	Snapshot FailureSnapshot
	Cause    error
}

func (e *CodedError) Error() string {
	if e.Snapshot.Message != "" {
		return e.Snapshot.Message
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return string(e.Snapshot.Code)
}

func (e *CodedError) Unwrap() error { return e.Cause }

// FailureSnapshot returns a validated copy of the attached snapshot.
func (e *CodedError) FailureSnapshot() FailureSnapshot { return e.Snapshot }

// ClassifyFailureCode derives a canonical FailureCode from an HTTP status and
// parsed provider error detail using DSH's context-overflow and quota classifiers.
func ClassifyFailureCode(statusCode int, d ProviderErrorDetail) FailureCode {
	combined := strings.TrimSpace(strings.Join([]string{d.Code, d.Type, d.Message, d.Raw}, " "))
	if types.IsContextWindowExceededError(combined) {
		return FailureCodeContextWindowExceeded
	}
	// Google uses the same words for its limits per minute, but then says when
	// to come back. An empty account does not fill up by waiting.
	if types.IsQuotaExceededError(combined) && (statusCode != http.StatusTooManyRequests || !retryDelayRe.MatchString(combined)) {
		return FailureCodeQuota
	}

	lower := strings.ToLower(combined)
	switch {
	case strings.Contains(lower, "invalid_api_key") || strings.Contains(lower, "invalid api key") || strings.Contains(lower, "incorrect api key"):
		return FailureCodeInvalidCredential
	case strings.Contains(lower, "model_not_found") || strings.Contains(lower, "model_not_exist") || strings.Contains(lower, "unknown model") || strings.Contains(lower, "no such model"):
		return FailureCodeUnknownModel
	case strings.Contains(lower, "content_filter") || strings.Contains(lower, "content_policy") || strings.Contains(lower, "responsible_ai") || strings.Contains(lower, "content refused"):
		return FailureCodeContentRefused
	case strings.Contains(lower, "upgrade") && strings.Contains(lower, "client"):
		return FailureCodeClientUpgradeRequired
	case strings.Contains(lower, "reasoning") && strings.Contains(lower, "effort"):
		return FailureCodeUnsupportedReasoningEffort
	}

	switch statusCode {
	case http.StatusUnauthorized:
		return FailureCodeAuth
	case http.StatusPaymentRequired:
		return FailureCodeQuota
	case http.StatusForbidden:
		if strings.Contains(lower, "quota") || strings.Contains(lower, "balance") {
			return FailureCodeQuota
		}
		return FailureCodeAuth
	case http.StatusTooManyRequests:
		return FailureCodeRateLimit
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return FailureCodeTimeout
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return FailureCodeInvalidRequest
	case http.StatusNotFound:
		return FailureCodeUnknownModel
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, 529:
		return FailureCodeServer
	}
	return FailureCodeUnknown
}

// FailureCode infers the canonical DSH failure code for a *RelayError.
func (e *RelayError) FailureCode() FailureCode {
	if e == nil {
		return FailureCodeUnknown
	}
	return ClassifyFailureCode(e.StatusCode, ProviderErrorDetail{Message: e.Message})
}

// NormalizeFailure extracts serializable FailureSnapshot facts from any error.
func NormalizeFailure(err error) FailureSnapshot {
	if err == nil {
		return FailureSnapshot{Code: FailureCodeUnknown}
	}
	if errors.Is(err, context.Canceled) {
		return FailureSnapshot{Message: types.RenderErrorChain(err), Code: FailureCodeAborted}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return FailureSnapshot{Message: types.RenderErrorChain(err), Code: FailureCodeTimeout}
	}

	var coded CodedFailure
	if errors.As(err, &coded) {
		snap := coded.FailureSnapshot()
		if snap.Message == "" {
			snap.Message = "LLM adapter failed"
		}
		if snap.Code == "" {
			snap.Code = FailureCodeUnknown
		}
		if snap.Status < 100 || snap.Status > 599 {
			snap.Status = 0
		}
		if snap.RetryAfter < 0 {
			snap.RetryAfter = 0
		}
		if snap.OffloadImages < 0 {
			snap.OffloadImages = 0
		}
		return snap
	}

	var relayErr *RelayError
	if errors.As(err, &relayErr) {
		return FailureSnapshot{
			Message:   types.RenderErrorChain(err),
			Code:      relayErr.FailureCode(),
			Status:    relayErr.StatusCode,
			RequestID: relayErr.RequestID,
		}
	}

	if types.IsTransient(err) {
		status, _ := types.ExtractHTTPStatus(err)
		code := FailureCodeTransport
		if status == http.StatusTooManyRequests {
			code = FailureCodeRateLimit
		} else if status >= 500 && status <= 599 {
			code = FailureCodeServer
		}
		return FailureSnapshot{
			Message: types.RenderErrorChain(err),
			Code:    code,
			Status:  status,
		}
	}

	msg := types.RenderErrorChain(err)
	if msg == "" {
		msg = "LLM adapter failed"
	}
	return FailureSnapshot{
		Message: msg,
		Code:    ClassifyFailureCode(0, ProviderErrorDetail{Message: msg}),
	}
}
