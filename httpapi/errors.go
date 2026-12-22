package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/GrayCodeAI/relay/engine"
)

// apiError is the OpenAI error object. The same object is the body of a
// failed request and the payload of a stream's error event.
type apiError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"-"`
	Param   string `json:"-"`
}

func (e apiError) envelope() map[string]any {
	nullable := func(value string) any {
		if value == "" {
			return nil
		}
		return value
	}
	return map[string]any{"error": map[string]any{
		"message": e.Message, "type": e.Type, "code": nullable(e.Code), "param": nullable(e.Param),
	}}
}

func invalidRequest(message string) apiError {
	return apiError{Type: "invalid_request_error", Message: message}
}

// unsupported reports a parameter the gateway cannot honor.
func unsupported(param string) apiError {
	return apiError{
		Type: "invalid_request_error", Code: "unsupported_parameter", Param: param,
		Message: param + " is not supported by the Relay gateway",
	}
}

func writeError(w http.ResponseWriter, status int, e apiError) {
	writeJSON(w, status, e.envelope())
}

func writeEngineError(w http.ResponseWriter, err error) {
	status, e := fromEngineError(err)
	writeError(w, status, e)
}

// fromEngineError maps an engine failure to an HTTP status and error object.
// A failure of Relay's own provider credentials is a gateway fault, not 401:
// that status would tell clients their gateway key is wrong.
func fromEngineError(err error) (int, apiError) {
	out := apiError{Type: "api_error", Message: err.Error()}
	if errors.Is(err, context.DeadlineExceeded) {
		out.Code = "timeout"
		return http.StatusGatewayTimeout, out
	}
	var typed *engine.Error
	if !errors.As(err, &typed) {
		return http.StatusBadGateway, out
	}
	out.Code = string(typed.Code)
	switch typed.Code {
	case engine.ErrorInvalidRequest, engine.ErrorCapabilityMismatch:
		out.Type = "invalid_request_error"
		return http.StatusBadRequest, out
	case engine.ErrorContextExceeded:
		out.Type, out.Code = "invalid_request_error", "context_length_exceeded"
		return http.StatusBadRequest, out
	case engine.ErrorModelUnavailable:
		out.Type, out.Code = "invalid_request_error", "model_not_found"
		return http.StatusNotFound, out
	case engine.ErrorRateLimited:
		out.Type, out.Code = "rate_limit_error", "rate_limit_exceeded"
		return http.StatusTooManyRequests, out
	case engine.ErrorBudgetExceeded:
		out.Type, out.Code = "insufficient_quota", "insufficient_quota"
		return http.StatusTooManyRequests, out
	case engine.ErrorCatalogUnavailable, engine.ErrorCredentialMissing:
		return http.StatusServiceUnavailable, out
	case engine.ErrorInternal:
		return http.StatusInternalServerError, out
	default:
		return http.StatusBadGateway, out
	}
}
