package types

import (
	"fmt"
	"reflect"
	"regexp"
	"strings"
)

var (
	structuredContextOverflowRe = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])context[\s_-](?:length|window)[\s_-](?:exceed(?:ed|s)?|overflow(?:ed)?|limit[\s_-]exceeded)(?:$|[^a-z0-9])`)
	maxContextLengthRe          = regexp.MustCompile(`(?i)\b(?:maximum|max)(?:\s+(?:allowed|supported))?\s+context\s+(?:length|window)\b`)
	tooLargeForContextRe        = regexp.MustCompile(`(?i)\b(?:request|prompt|input|messages?)\s+(?:is\s+|are\s+)?too\s+(?:large|long)\s+for\s+(?:(?:this|the)\s+)?(?:model(?:'s)?\s+)?context(?:\s+window)?\b`)
	tooLargeForModelRe          = regexp.MustCompile(`(?i)\b(?:input|prompt|request)\s+(?:is\s+)?too\s+(?:long|large)\s+for\s+(?:this|the)\s+model\b`)
	exceedsModelContextRe       = regexp.MustCompile(`(?i)\b(?:input|prompt|request|messages?)\b.{0,40}\b(?:exceed(?:s|ed)?|overflows?|is\s+larger\s+than)\b.{0,40}\b(?:the\s+)?(?:model(?:'s)?\s+)?context(?:\s+(?:length|window))?\b`)

	insufficientQuotaRe = regexp.MustCompile(`(?i)\binsufficient[\s_-]+(?:quota|balance|credits?)\b`)
	quotaExceededRe     = regexp.MustCompile(`(?i)\b(?:quota|usage[\s_-]+limit)[\s_-]+(?:exceeded|exhausted|reached)\b`)
	exceededYourQuotaRe = regexp.MustCompile(`(?i)\bexceed(?:ed|s)?[\s_-]+(?:(?:your|the)[\s_-]+)?(?:current[\s_-]+)?quota\b`)
	balanceExhaustedRe  = regexp.MustCompile(`(?i)\b(?:balance|credits?)[\s_-]+(?:exhausted|depleted)\b`)
	outOfCreditsRe      = regexp.MustCompile(`(?i)\bout[\s_-]+of[\s_-]+(?:credits?|budget)\b`)
)

// IsContextWindowExceededError recognizes provider wording that reports a
// request rejected because it exceeded the model's context window.
// Ported from DeepSeek-Harness @deepseek-ai/dsh-llm/error.
func IsContextWindowExceededError(detail string) bool {
	if detail == "" {
		return false
	}
	return structuredContextOverflowRe.MatchString(detail) ||
		maxContextLengthRe.MatchString(detail) ||
		tooLargeForContextRe.MatchString(detail) ||
		tooLargeForModelRe.MatchString(detail) ||
		exceedsModelContextRe.MatchString(detail)
}

// IsQuotaExceededError recognizes provider wording that identifies an exhausted
// account quota, balance, credits, or budget rather than a transient rate limit.
// Ported from DeepSeek-Harness @deepseek-ai/dsh-llm/error.
func IsQuotaExceededError(detail string) bool {
	if detail == "" {
		return false
	}
	return insufficientQuotaRe.MatchString(detail) ||
		quotaExceededRe.MatchString(detail) ||
		exceededYourQuotaRe.MatchString(detail) ||
		balanceExhaustedRe.MatchString(detail) ||
		outOfCreditsRe.MatchString(detail)
}

// RenderErrorChain formats an error together with wrapped causes and joined
// multi-error members while guarding against repeated messages and reference cycles.
func RenderErrorChain(err error) string {
	if err == nil {
		return ""
	}
	visited := make(map[uintptr]struct{})
	return renderErrorNode(err, visited)
}

func errorPointer(err error) (uintptr, bool) {
	v := reflect.ValueOf(err)
	if !v.IsValid() {
		return 0, false
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Chan, reflect.Func, reflect.UnsafePointer:
		if v.IsNil() {
			return 0, false
		}
		return v.Pointer(), true
	default:
		return 0, false
	}
}

func renderErrorNode(err error, active map[uintptr]struct{}) string {
	if err == nil {
		return ""
	}
	if ptr, ok := errorPointer(err); ok {
		if _, seen := active[ptr]; seen {
			return "<circular cause>"
		}
		active[ptr] = struct{}{}
		defer delete(active, ptr)
	}

	msg := strings.TrimSpace(err.Error())
	if msg == "" {
		msg = fmt.Sprintf("%T", err)
	}

	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		errs := multi.Unwrap()
		if len(errs) > 0 {
			parts := make([]string, 0, len(errs))
			for _, child := range errs {
				if child == nil {
					continue
				}
				if rendered := renderErrorNode(child, active); rendered != "" {
					parts = append(parts, rendered)
				}
			}
			if len(parts) > 0 {
				return msg + " [" + strings.Join(parts, "; ") + "]"
			}
		}
		return msg
	}

	if single, ok := err.(interface{ Unwrap() error }); ok {
		if cause := single.Unwrap(); cause != nil {
			causeText := renderErrorNode(cause, active)
			if causeText != "" && causeText != msg && !strings.HasSuffix(msg, ": "+causeText) {
				return msg + ": " + causeText
			}
		}
	}
	return msg
}
