package core

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// DefaultAppHomeURL is appended as the RFC 9110 product comment when building
// rich attribution User-Agent headers.
const DefaultAppHomeURL = "https://github.com/GrayCodeAI/relay"

// RFC 9110 §10.1.5 `product = token ["/" product-version]`.
var rfc9110ProductTokenRe = regexp.MustCompile(`^[!#$%&'*+.^_\x60|~0-9A-Za-z-]+(?:/[!#$%&'*+.^_\x60|~0-9A-Za-z-]+)?$`)

// AppIdentity describes the non-secret public product metadata sent in provider
// User-Agent headers. No secrets, session IDs, or user identifiers belong here.
// Ported from DeepSeek-Harness @deepseek-ai/dsh-llm/attribution.
type AppIdentity struct {
	Product string
	Version string
	URL     string
	Suffix  string
}

// ValidateProductToken validates that token conforms to RFC 9110 §10.1.5 product syntax.
func ValidateProductToken(token string) error {
	if !rfc9110ProductTokenRe.MatchString(token) {
		return fmt.Errorf("attribution token %q must match RFC 9110 product syntax", token)
	}
	return nil
}

// LaunchUserAgentSuffix reads RELAY_USER_AGENT_SUFFIX (falling back to
// DSH_USER_AGENT_SUFFIX) and validates its RFC 9110 syntax when set.
func LaunchUserAgentSuffix() (string, error) {
	suffix := os.Getenv("RELAY_USER_AGENT_SUFFIX")
	if suffix == "" {
		suffix = os.Getenv("DSH_USER_AGENT_SUFFIX")
	}
	if suffix == "" {
		return "", nil
	}
	if err := ValidateProductToken(suffix); err != nil {
		return "", err
	}
	return suffix, nil
}

// DefaultAppIdentity constructs the canonical public identity for Relay,
// reading any validated launch suffix dynamically from the environment.
func DefaultAppIdentity() (AppIdentity, error) {
	suffix, err := LaunchUserAgentSuffix()
	if err != nil {
		return AppIdentity{}, err
	}
	return AppIdentity{
		Product: "relay",
		Version: Version,
		URL:     DefaultAppHomeURL,
		Suffix:  suffix,
	}, nil
}

// RenderUserAgent formats identity as RFC 9110 `product/version (+url)[ suffix]`.
// When Version or URL is omitted, sensible fallbacks keep output valid.
func RenderUserAgent(id AppIdentity) (string, error) {
	product := id.Product
	if product == "" {
		product = "relay"
	}
	if err := ValidateProductToken(product); err != nil {
		return "", err
	}
	version := id.Version
	if version == "" {
		version = Version
	}
	base := product + "/" + version
	if id.URL != "" {
		base += " (+" + id.URL + ")"
	}
	if id.Suffix != "" {
		if err := ValidateProductToken(id.Suffix); err != nil {
			return "", err
		}
		base += " " + id.Suffix
	}
	return base, nil
}

// AttributionHeaders returns standard HTTP headers for outbound provider requests,
// falling back safely to DefaultAppIdentity or core.UserAgent().
func AttributionHeaders(id *AppIdentity) (map[string]string, error) {
	var resolved AppIdentity
	if id == nil {
		var err error
		resolved, err = DefaultAppIdentity()
		if err != nil {
			return nil, &CodedError{
				Snapshot: FailureSnapshot{
					Message: err.Error(),
					Code:    FailureCodeRequestHeaders,
				},
				Cause: err,
			}
		}
	} else {
		resolved = *id
	}
	ua, err := RenderUserAgent(resolved)
	if err != nil {
		return nil, &CodedError{
			Snapshot: FailureSnapshot{
				Message: err.Error(),
				Code:    FailureCodeRequestHeaders,
			},
			Cause: err,
		}
	}
	return map[string]string{"user-agent": ua}, nil
}

// FailureCodeRequestHeaders identifies invalid caller/launch request header configuration.
const FailureCodeRequestHeaders FailureCode = "REQUEST_HEADERS"

// ExtractRequestID extracts provider request correlation IDs across header conventions.
func ExtractRequestID(h http.Header) string {
	if h == nil {
		return ""
	}
	for _, key := range []string{"request-id", "x-request-id", "x-deepseek-request-id"} {
		if v := strings.TrimSpace(h.Get(key)); v != "" {
			return v
		}
	}
	return ""
}

// ParseRetryAfterHeader parses numeric (including fractional seconds) or HTTP-date
// Retry-After values into a strictly positive duration.
func ParseRetryAfterHeader(h http.Header) (time.Duration, bool) {
	if h == nil {
		return 0, false
	}
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if raw == "" {
		return 0, false
	}
	if secs, err := strconv.ParseFloat(raw, 64); err == nil {
		if math.IsNaN(secs) || math.IsInf(secs, 0) || secs <= 0 {
			return 0, false
		}
		if secs > float64(maxRetryTimerDelay/time.Second) {
			return maxRetryTimerDelay, true
		}
		return time.Duration(math.Round(secs * float64(time.Second))), true
	} else if !errors.Is(err, strconv.ErrSyntax) && errors.Is(err, strconv.ErrRange) {
		return maxRetryTimerDelay, true
	}
	if t, err := http.ParseTime(raw); err == nil {
		if d := time.Until(t); d > 0 {
			if d > maxRetryTimerDelay {
				return maxRetryTimerDelay, true
			}
			return d, true
		}
	}
	return 0, false
}
