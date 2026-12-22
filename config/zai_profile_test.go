package config

import (
	"testing"

	"github.com/GrayCodeAI/relay/catalog/zai"
)

func TestTheAnthropicFallbackStaysInTheSameRegion(t *testing.T) {
	for base, want := range map[string]string{
		zai.GeneralChinaOpenAIBase:         zai.ChinaAnthropicBase,
		zai.CodingChinaOpenAIBase + "/":    zai.ChinaAnthropicBase,
		zai.GeneralInternationalOpenAIBase: zai.InternationalAnthropicBase,
		zai.CodingInternationalOpenAIBase:  zai.InternationalAnthropicBase,
		DefaultLongCatOpenAIBaseURL:        DefaultLongCatAnthropicBaseURL,
		"http://127.0.0.1:1/v1":            "",
	} {
		if got := AnthropicFallbackBase(base); got != want {
			t.Errorf("AnthropicFallbackBase(%q) = %q, want %q", base, got, want)
		}
	}
}
