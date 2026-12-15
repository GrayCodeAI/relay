package resilience

import (
	"slices"

	"github.com/GrayCodeAI/relay/provider/core"
)

// CallConfig holds cache-sensitive request header controls for one conversation turn.
// Comparing normalized CallConfig snapshots before dispatching prevents silent
// per-call parameter drift that would bust upstream KV/prompt caches.
// Ported from DeepSeek-Harness @deepseek-ai/dsh-llm/call-config.
type CallConfig struct {
	Provider        string
	Model           string
	ReasoningEffort string
	Temperature     *float64
	MaxTokens       *int
	Stop            []string // nil vs empty slice preserved for wire-fidelity equality
}

// Clone returns a detached deep copy of c safe to mutate or pass to ConfigureCall transforms.
func (c CallConfig) Clone() CallConfig {
	out := c
	if c.Temperature != nil {
		v := *c.Temperature
		out.Temperature = &v
	}
	if c.MaxTokens != nil {
		v := *c.MaxTokens
		out.MaxTokens = &v
	}
	if c.Stop != nil {
		out.Stop = slices.Clone(c.Stop)
	}
	return out
}

// Equals performs field-wise comparison over two CallConfig snapshots,
// matching DSH's distinction between omitted Stop (nil) and empty Stop ([]string{}).
func (c CallConfig) Equals(other CallConfig) bool {
	if c.Provider != other.Provider ||
		c.Model != other.Model ||
		c.ReasoningEffort != other.ReasoningEffort {
		return false
	}
	if !floatPtrEqual(c.Temperature, other.Temperature) || !intPtrEqual(c.MaxTokens, other.MaxTokens) {
		return false
	}
	if (c.Stop == nil) != (other.Stop == nil) {
		return false
	}
	return slices.Equal(c.Stop, other.Stop)
}

// ConfigureCallFunc transforms proposed call controls using read-only resolved
// route metadata before defaults and validation are applied.
type ConfigureCallFunc func(proposed CallConfig, model core.RelayConfig) (CallConfig, error)

// ApplyCallConfigPipeline runs transforms sequentially on a cloned CallConfig
// while keeping the original Provider/Model route identity immutable.
func ApplyCallConfigPipeline(base CallConfig, route core.RelayConfig, fns ...ConfigureCallFunc) (CallConfig, error) {
	cur := base.Clone()
	lockedProvider := cur.Provider
	lockedModel := cur.Model
	for _, fn := range fns {
		if fn == nil {
			continue
		}
		next, err := fn(cur.Clone(), route)
		if err != nil {
			return CallConfig{}, err
		}
		next.Provider = lockedProvider
		next.Model = lockedModel
		cur = next.Clone()
	}
	return cur, nil
}

func floatPtrEqual(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func intPtrEqual(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
