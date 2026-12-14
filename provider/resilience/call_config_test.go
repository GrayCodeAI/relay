package resilience

import (
	"errors"
	"testing"

	"github.com/GrayCodeAI/relay/provider/core"
)

func TestCallConfig_EqualsAndPipeline(t *testing.T) {
	t.Parallel()
	temp := 0.2
	maxTok := 4096
	a := CallConfig{
		Provider:        "deepseek",
		Model:           "deepseek-chat",
		ReasoningEffort: "medium",
		Temperature:     &temp,
		MaxTokens:       &maxTok,
		Stop:            []string{"END"},
	}
	b := a.Clone()
	if !a.Equals(b) {
		t.Fatal("cloned CallConfig must equal original")
	}
	// nil vs empty Stop must differ (matches DSH callConfigEquals semantics)
	noStop := CallConfig{Provider: "deepseek", Model: "deepseek-chat"}
	emptyStop := CallConfig{Provider: "deepseek", Model: "deepseek-chat", Stop: []string{}}
	if noStop.Equals(emptyStop) {
		t.Fatal("nil Stop and empty Stop slice must not compare equal")
	}

	out, err := ApplyCallConfigPipeline(
		a, core.RelayConfig{Model: "deepseek-chat"},
		func(proposed CallConfig, _ core.RelayConfig) (CallConfig, error) {
			proposed.Provider = "hijacked"
			proposed.ReasoningEffort = "high"
			return proposed, nil
		},
	)
	if err != nil {
		t.Fatalf("ApplyCallConfigPipeline failed: %v", err)
	}
	if out.Provider != "deepseek" || out.ReasoningEffort != "high" {
		t.Fatalf("unexpected pipeline output: %+v", out)
	}

	_, err = ApplyCallConfigPipeline(a, core.RelayConfig{}, func(c CallConfig, _ core.RelayConfig) (CallConfig, error) {
		return c, errors.New("rejected")
	})
	if err == nil {
		t.Fatal("expected pipeline error to propagate")
	}
}
