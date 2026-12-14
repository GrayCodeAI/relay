package core

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAttributionHeaders_AndValidation(t *testing.T) {
	t.Setenv("RELAY_USER_AGENT_SUFFIX", "reflect-cli/1.1.0")
	headers, err := AttributionHeaders(nil)
	if err != nil {
		t.Fatalf("AttributionHeaders failed: %v", err)
	}
	ua := headers["user-agent"]
	if !strings.HasPrefix(ua, "relay/") || !strings.Contains(ua, DefaultAppHomeURL) || !strings.HasSuffix(ua, " reflect-cli/1.1.0") {
		t.Fatalf("unexpected User-Agent: %q", ua)
	}

	t.Setenv("RELAY_USER_AGENT_SUFFIX", "bad suffix with spaces")
	if _, err := AttributionHeaders(nil); err == nil {
		t.Fatal("expected error for invalid RFC 9110 suffix token")
	}
}

func TestExtractRequestID_AndParseRetryAfter(t *testing.T) {
	t.Parallel()
	h := http.Header{}
	h.Set("x-deepseek-request-id", "ds-req-42")
	h.Set("Retry-After", "1.5")
	if got := ExtractRequestID(h); got != "ds-req-42" {
		t.Fatalf("ExtractRequestID = %q, want ds-req-42", got)
	}
	d, ok := ParseRetryAfterHeader(h)
	if !ok || d != 1500*time.Millisecond {
		t.Fatalf("ParseRetryAfterHeader = (%v, %v), want 1.5s", d, ok)
	}
}
