package engine

import (
	"context"
	"errors"
	"strings"

	"github.com/GrayCodeAI/relay/provider/core"
	"github.com/GrayCodeAI/relay/types"
)

func mapFailureCode(fc core.FailureCode) (ErrorCode, bool) {
	switch fc {
	case core.FailureCodeContextWindowExceeded:
		return ErrorContextExceeded, false
	case core.FailureCodeQuota, core.FailureCodeAccountQuota:
		return ErrorBudgetExceeded, false
	case core.FailureCodeAuth, core.FailureCodeInvalidCredential, core.FailureCodeAccountSignInRequired, core.FailureCodeAccountTokenInvalid:
		return ErrorAuthentication, false
	case core.FailureCodeMissingCredential:
		return ErrorCredentialMissing, false
	case core.FailureCodeRateLimit:
		return ErrorRateLimited, true
	case core.FailureCodeUnknownModel, core.FailureCodeModelUnsupported:
		return ErrorModelUnavailable, false
	case core.FailureCodeServer, core.FailureCodeTransport, core.FailureCodeStreamClosed,
		core.FailureCodeEmptyResponse, core.FailureCodeMalformedResponse, core.FailureCodeInvalidToolArguments:
		return ErrorProviderUnavailable, true
	default:
		return "", false
	}
}

func classify(operation string, route Route, err error) error {
	if err == nil {
		return nil
	}
	var existing *Error
	if errors.As(err, &existing) {
		return err
	}
	code := ErrorInternal
	retryable := false
	var coded core.CodedFailure
	var providerErr *core.RelayError
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		code = ErrorCancelled
	case errors.Is(err, core.ErrStreamTruncated):
		code = ErrorProviderUnavailable
		retryable = true
	case errors.As(err, &coded):
		snap := coded.FailureSnapshot()
		if mapped, r := mapFailureCode(snap.Code); mapped != "" {
			code = mapped
			retryable = r || core.IsRetryChoice(snap.Code)
		} else {
			code = ErrorInvalidRequest
		}
	case errors.As(err, &providerErr):
		retryable = providerErr.IsRetriable()
		switch {
		case providerErr.IsAuthError():
			code = ErrorAuthentication
		case providerErr.IsRateLimited():
			if fc := providerErr.FailureCode(); fc == core.FailureCodeQuota {
				code = ErrorBudgetExceeded
			} else {
				code = ErrorRateLimited
			}
		default:
			if mapped, r := mapFailureCode(providerErr.FailureCode()); mapped != "" {
				code = mapped
				retryable = retryable || r
			} else if retryable {
				code = ErrorProviderUnavailable
			} else {
				code = ErrorInvalidRequest
			}
		}
	default:
		rawMsg := err.Error()
		message := strings.ToLower(rawMsg)
		switch {
		case types.IsContextWindowExceededError(rawMsg) || (strings.Contains(message, "context") && (strings.Contains(message, "long") || strings.Contains(message, "token"))):
			code = ErrorContextExceeded
		case types.IsQuotaExceededError(rawMsg):
			code = ErrorBudgetExceeded
		case strings.Contains(message, "credential") || strings.Contains(message, "api key"):
			code = ErrorCredentialMissing
		case strings.Contains(message, "rate limit") || strings.Contains(message, "429"):
			code = ErrorRateLimited
			retryable = true
		case strings.Contains(message, "provider") || strings.Contains(message, "transport"):
			code = ErrorProviderUnavailable
		}
	}
	return &Error{
		Code: code, Operation: operation, Provider: route.Provider, Model: route.Model,
		Message: err.Error(), Retryable: retryable, Cause: err,
	}
}
