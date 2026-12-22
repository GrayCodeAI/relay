package observability

import (
	"encoding/json"
	"math"
	"strings"
	"unicode/utf8"
)

const (
	// MeterCharsPerToken matches DSH @deepseek-ai/dsh-token-meter fixed density heuristic.
	MeterCharsPerToken = 4
	// MeterBlockOverhead is the per-content-block JSON framing overhead.
	MeterBlockOverhead = 4
	// MeterRoleOverhead is the per-message role framing overhead.
	MeterRoleOverhead = 4
)

// MeterBlock models one normalized content unit for deterministic heuristic token metering.
// Ported from DeepSeek-Harness @deepseek-ai/dsh-token-meter.
type MeterBlock struct {
	Type          string `json:"type"` // "text", "reasoning", "tool-call", "image", "file", etc.
	Text          string `json:"text,omitempty"`
	Name          string `json:"name,omitempty"`
	Arguments     string `json:"arguments,omitempty"`
	AttachmentID  string `json:"attachmentId,omitempty"`
	Offloaded     bool   `json:"offloaded,omitempty"`
	ProjectedText string `json:"-"`
	VisualTokens  int    `json:"-"`
}

// MeterMessage is one model-visible message evaluated by the token meter.
type MeterMessage struct {
	Seq     int64
	Role    string
	Content []MeterBlock
}

func ceilDivRuneLen(s string) int {
	n := utf8.RuneCountInString(s)
	if n == 0 {
		return 0
	}
	return (n + MeterCharsPerToken - 1) / MeterCharsPerToken
}

func ceilDivLen(n int) int {
	if n <= 0 {
		return 0
	}
	return (n + MeterCharsPerToken - 1) / MeterCharsPerToken
}

// EstimateStructuralBlock computes the structural JSON heuristic price of one block,
// stripping transient image offloaded markers so reference cost stays stable.
func EstimateStructuralBlock(b MeterBlock) int {
	if b.Type == "image" {
		b.Offloaded = false
	}
	raw, _ := json.Marshal(b)
	return MeterBlockOverhead + ceilDivLen(len(raw))
}

// EstimateContentTokens recursively prices typed content blocks under the fixed heuristic.
func EstimateContentTokens(blocks []MeterBlock) int {
	tokens := 0
	for _, b := range blocks {
		switch b.Type {
		case "text", "reasoning":
			tokens += ceilDivRuneLen(b.Text) + MeterBlockOverhead
		case "tool-call":
			tokens += ceilDivRuneLen(b.Name) + ceilDivRuneLen(b.Arguments) + MeterBlockOverhead
		default:
			tokens += EstimateStructuralBlock(b)
		}
	}
	return tokens
}

// EstimateSystemMessageTokens prices a system-role message matching adapter string
// concatenation (trimmed non-empty blocks separated by "\n\n" + role framing).
func EstimateSystemMessageTokens(msg MeterMessage) int {
	chars := 0
	for _, b := range msg.Content {
		var txt string
		if b.Type == "text" {
			txt = strings.TrimSpace(b.Text)
		} else {
			raw, _ := json.Marshal(b)
			txt = strings.TrimSpace(string(raw))
		}
		if txt == "" {
			continue
		}
		if chars > 0 {
			chars += 2
		}
		chars += utf8.RuneCountInString(txt)
	}
	if chars == 0 {
		return 0
	}
	return ceilDivLen(chars) + MeterRoleOverhead
}

// EstimateMessageTokens prices any model-visible message heuristically.
func EstimateMessageTokens(msg MeterMessage) int {
	if msg.Role == "system" {
		return EstimateSystemMessageTokens(msg)
	}
	return EstimateContentTokens(msg.Content) + MeterRoleOverhead
}

// EstimateToolsSchemaTokens prices tool declarations in the request header.
func EstimateToolsSchemaTokens(tools any) int {
	if tools == nil {
		return 0
	}
	raw, err := json.Marshal(tools)
	if err != nil || len(raw) == 0 || string(raw) == "null" || string(raw) == "[]" {
		return 0
	}
	return ceilDivLen(len(raw)) + MeterBlockOverhead
}

// ProjectedAttachmentPrice holds route-specific visual and handle-text token costs
// replacing structural JSON attachment placeholders.
type ProjectedAttachmentPrice struct {
	VisualTokens int
	HandleText   string
}

// ProjectRouteMessageTokens swaps structural attachment prices inside msg for
// route-projected visual + placeholder text token prices.
func ProjectRouteMessageTokens(msg MeterMessage, priceFn func(b MeterBlock) ProjectedAttachmentPrice) int {
	base := EstimateMessageTokens(msg)
	if priceFn == nil {
		return base
	}
	for _, b := range msg.Content {
		if b.Type != "image" && b.Type != "file" {
			continue
		}
		structural := EstimateStructuralBlock(b)
		p := priceFn(b)
		projected := p.VisualTokens + ceilDivRuneLen(p.HandleText) + MeterBlockOverhead
		base = int(math.Max(0, float64(base-structural+projected)))
	}
	return base
}

// ContextBreakdown reports heuristic composition split across system prompts,
// tool schemas, and conversation messages.
type ContextBreakdown struct {
	SystemTokens  int `json:"systemTokens"`
	ToolsTokens   int `json:"toolsTokens"`
	MessageTokens int `json:"messageTokens"`
}

// TokenUsageBuckets accumulates provider-reported token buckets across turns.
type TokenUsageBuckets struct {
	UncachedInputTokens int `json:"uncachedInputTokens"`
	OutputTokens        int `json:"outputTokens"`
	CacheReadTokens     int `json:"cacheReadTokens"`
	CacheWriteTokens    int `json:"cacheWriteTokens"`
}

// ContextPressureTracker combines authoritative provider prompt-side token
// usage with incremental heuristic surface deltas (e.g. post-compaction movement)
// so occupancy estimates adjust immediately before the next provider call.
// Ported from DeepSeek-Harness @deepseek-ai/dsh-token-meter/usage-projection.
type ContextPressureTracker struct {
	ContextWindow        int
	PressureTokens       int
	HasPressureSample    bool
	SurfaceTokens        int
	SampledSurfaceTokens int
	Totals               TokenUsageBuckets
}

// ApplySurfaceDelta adjusts the tracked surface heuristic total (e.g. +msg on append,
// or summary-shadowed range on compaction).
func (t *ContextPressureTracker) ApplySurfaceDelta(deltaTokens int) {
	t.SurfaceTokens += deltaTokens
	if t.SurfaceTokens < 0 {
		t.SurfaceTokens = 0
	}
}

// RecordProviderUsage anchors prompt-side pressure to authoritative provider usage
// reported for the current surface and accumulates lifetime token buckets. A
// report without input (streams may send the output counts on their own) only
// adds to the totals.
func (t *ContextPressureTracker) RecordProviderUsage(u TokenUsageBuckets) {
	t.Totals.UncachedInputTokens += u.UncachedInputTokens
	t.Totals.OutputTokens += u.OutputTokens
	t.Totals.CacheReadTokens += u.CacheReadTokens
	t.Totals.CacheWriteTokens += u.CacheWriteTokens

	if input := u.UncachedInputTokens + u.CacheReadTokens + u.CacheWriteTokens; input > 0 {
		t.PressureTokens = input
		t.SampledSurfaceTokens = t.SurfaceTokens
		t.HasPressureSample = true
	}
}

// ProjectedTokens estimates prompt occupancy for the next request by applying
// net surface movement since the last authoritative usage sample.
func (t *ContextPressureTracker) ProjectedTokens() (int, bool) {
	if !t.HasPressureSample {
		return 0, false
	}
	v := t.PressureTokens + t.SurfaceTokens - t.SampledSurfaceTokens
	if v < 0 {
		v = 0
	}
	return v, true
}
