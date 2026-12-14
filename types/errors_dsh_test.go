package types

import (
	"errors"
	"strings"
	"testing"
)

func TestIsContextWindowExceededError(t *testing.T) {
	t.Parallel()
	positive := []string{
		"context_length_exceeded: This model's maximum context length is 128000 tokens",
		"Context window overflow during generation",
		"Your request is too large for this model's context window",
		"input is too long for the model",
		"prompt size exceeds the model context",
	}
	for _, msg := range positive {
		if !IsContextWindowExceededError(msg) {
			t.Errorf("expected IsContextWindowExceededError(%q) = true", msg)
		}
	}
	negative := []string{"", "rate limit exceeded", "invalid api key", "upstream 502 bad gateway"}
	for _, msg := range negative {
		if IsContextWindowExceededError(msg) {
			t.Errorf("expected IsContextWindowExceededError(%q) = false", msg)
		}
	}
}

func TestIsQuotaExceededError(t *testing.T) {
	t.Parallel()
	positive := []string{
		"insufficient_quota: check billing",
		"You exceeded your current quota, please check plan",
		"usage_limit_exhausted for workspace",
		"account balance depleted",
		"out of credits for organization",
	}
	for _, msg := range positive {
		if !IsQuotaExceededError(msg) {
			t.Errorf("expected IsQuotaExceededError(%q) = true", msg)
		}
	}
	negative := []string{"", "rate_limit_error: slow down", "too many requests per minute"}
	for _, msg := range negative {
		if IsQuotaExceededError(msg) {
			t.Errorf("expected IsQuotaExceededError(%q) = false", msg)
		}
	}
}

type cyclicErr struct {
	msg  string
	next error
}

func (e *cyclicErr) Error() string { return e.msg }
func (e *cyclicErr) Unwrap() error { return e.next }

func TestRenderErrorChain_JoinedAndCyclic(t *testing.T) {
	t.Parallel()
	root := errors.New("dial tcp: refused")
	joined := errors.Join(errors.New("primary"), errors.New("secondary"))
	wrapped := &cyclicErr{msg: "gateway call failed", next: root}
	got := RenderErrorChain(wrapped)
	if !strings.Contains(got, "gateway call failed: dial tcp: refused") {
		t.Fatalf("unexpected wrapped chain: %q", got)
	}
	jGot := RenderErrorChain(joined)
	if !strings.Contains(jGot, "[primary; secondary]") {
		t.Fatalf("unexpected joined chain: %q", jGot)
	}

	c1 := &cyclicErr{msg: "loop"}
	c1.next = c1
	if cGot := RenderErrorChain(c1); !strings.Contains(cGot, "<circular cause>") {
		t.Fatalf("expected circular guard, got %q", cGot)
	}
}
