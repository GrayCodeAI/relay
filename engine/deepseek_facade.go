package engine

import (
	"context"
	"errors"
	"time"

	"github.com/GrayCodeAI/relay/credentials"
	internalid "github.com/GrayCodeAI/relay/internal/identity"
	internalobs "github.com/GrayCodeAI/relay/internal/observability"
	"github.com/GrayCodeAI/relay/provider/core"
	provobs "github.com/GrayCodeAI/relay/provider/observability"
	"github.com/GrayCodeAI/relay/types"
)

// ErrorChain formats err together with wrapped causes and joined multi-errors
// while guarding against duplicate messages and reference cycles.
func ErrorChain(err error) string {
	return types.RenderErrorChain(err)
}

// FailureSnapshot is the host-safe representation of normalized provider failure facts.
type FailureSnapshot struct {
	Message       string
	Code          string
	ErrorCode     ErrorCode
	Status        int
	RetryAfter    time.Duration
	RequestID     string
	OffloadImages int
	Retryable     bool
}

// NormalizeFailure extracts host-facing failure facts across typed Relay/provider errors.
func NormalizeFailure(err error) FailureSnapshot {
	snap := core.NormalizeFailure(err)
	mapped, retryable := mapFailureCode(snap.Code)
	// Only the engine had the request context when the call failed. Keep
	// its decision even when a wrapped cause matches a timeout sentinel.
	var engErr *Error
	if errors.As(err, &engErr) && engErr.Code == ErrorCancelled {
		mapped = ErrorCancelled
	} else if mapped == "" {
		if errors.As(classify("normalize", Route{}, err), &engErr) {
			mapped = engErr.Code
			retryable = engErr.Retryable
		} else {
			mapped = ErrorInternal
		}
	}
	return FailureSnapshot{
		Message:       snap.Message,
		Code:          string(snap.Code),
		ErrorCode:     mapped,
		Status:        snap.Status,
		RetryAfter:    snap.RetryAfter,
		RequestID:     snap.RequestID,
		OffloadImages: snap.OffloadImages,
		Retryable:     mapped != ErrorCancelled && (retryable || core.IsRetryChoice(snap.Code)),
	}
}

// NormalizeAPIKey validates and trims a supplied API key against HTTP-header
// ASCII safety rules without leaking secret material in diagnostics.
func NormalizeAPIKey(raw string) (value string, rejectionReason string, ok bool) {
	v, rej, valid := credentials.NormalizeAPIKey(raw)
	return v, string(rej), valid
}

// RequiredImageOffload computes how many leading image occurrences must be
// offloaded to satisfy maxImages and maxBytes caps (with optional base64 inflation).
func RequiredImageOffload(rawSizes []int, base64Encoded bool, maxImages, maxBytes int) int {
	rep := core.ImageRepRaw
	if base64Encoded {
		rep = core.ImageRepBase64
	}
	return core.RequiredImageOffload(rawSizes, core.ImageRequestBudget{
		Representation: rep,
		MaxImages:      maxImages,
		MaxBytes:       maxBytes,
	})
}

// TokenEstimateBlock models one normalized content unit passed to the shared token estimator.
type TokenEstimateBlock struct {
	Type         string
	Text         string
	Name         string
	Arguments    string
	AttachmentID string
	Offloaded    bool
}

// TokenEstimateMessage models one conversation message passed to the shared token estimator.
type TokenEstimateMessage struct {
	Seq     int64
	Role    string
	Content []TokenEstimateBlock
}

// EstimateMessageTokens computes deterministic heuristic tokens for one message.
func EstimateMessageTokens(msg TokenEstimateMessage) int {
	blocks := make([]provobs.MeterBlock, len(msg.Content))
	for i, b := range msg.Content {
		blocks[i] = provobs.MeterBlock{
			Type:         b.Type,
			Text:         b.Text,
			Name:         b.Name,
			Arguments:    b.Arguments,
			AttachmentID: b.AttachmentID,
			Offloaded:    b.Offloaded,
		}
	}
	return provobs.EstimateMessageTokens(provobs.MeterMessage{
		Seq:     msg.Seq,
		Role:    msg.Role,
		Content: blocks,
	})
}

// EstimateToolsTokens computes deterministic heuristic tokens for tool schemas.
func EstimateToolsTokens(tools any) int {
	return provobs.EstimateToolsSchemaTokens(tools)
}

// TokenUsageBuckets stores accumulated token buckets at the host contract boundary.
type TokenUsageBuckets struct {
	UncachedInputTokens int
	OutputTokens        int
	CacheReadTokens     int
	CacheWriteTokens    int
}

// ContextPressureTracker combines authoritative provider prompt-side token samples
// with incremental heuristic surface deltas for pre-turn occupancy estimates.
type ContextPressureTracker struct {
	inner provobs.ContextPressureTracker
}

// NewContextPressureTracker constructs an occupancy tracker for contextWindow tokens.
func NewContextPressureTracker(contextWindow int) *ContextPressureTracker {
	return &ContextPressureTracker{
		inner: provobs.ContextPressureTracker{ContextWindow: contextWindow},
	}
}

// ApplySurfaceDelta adjusts tracked surface heuristic tokens (+append, -compaction).
func (t *ContextPressureTracker) ApplySurfaceDelta(deltaTokens int) {
	t.inner.ApplySurfaceDelta(deltaTokens)
}

// RecordProviderUsage anchors occupancy to the latest provider usage report.
func (t *ContextPressureTracker) RecordProviderUsage(u Usage) {
	t.inner.RecordProviderUsage(provobs.TokenUsageBuckets{
		UncachedInputTokens: u.PromptTokens,
		OutputTokens:        u.CompletionTokens,
		CacheReadTokens:     u.CacheReadTokens,
		CacheWriteTokens:    u.CacheCreationTokens,
	})
}

// ProjectedTokens estimates next-request prompt occupancy from last sample + surface deltas.
func (t *ContextPressureTracker) ProjectedTokens() (int, bool) {
	return t.inner.ProjectedTokens()
}

// Totals returns accumulated usage totals observed so far.
func (t *ContextPressureTracker) Totals() TokenUsageBuckets {
	return TokenUsageBuckets{
		UncachedInputTokens: t.inner.Totals.UncachedInputTokens,
		OutputTokens:        t.inner.Totals.OutputTokens,
		CacheReadTokens:     t.inner.Totals.CacheReadTokens,
		CacheWriteTokens:    t.inner.Totals.CacheWriteTokens,
	}
}

// HostEnvironment holds approved non-secret scalar telemetry facts about the host.
type HostEnvironment struct {
	OSName        string            `json:"os_name"`
	OSVersion     string            `json:"os_version,omitempty"`
	AppArch       string            `json:"app_arch"`
	CPULogicalCnt int               `json:"cpu_logical_count,omitempty"`
	MissingFields map[string]string `json:"missing_fields,omitempty"`
}

// CollectHostEnvironment captures bounded non-secret host telemetry attributes.
func CollectHostEnvironment(ctx context.Context) HostEnvironment {
	attrs := internalobs.CollectHostEnvironment(nonNilContext(ctx))
	missing := make(map[string]string, len(attrs.MissingFields))
	for k, v := range attrs.MissingFields {
		missing[k] = string(v)
	}
	return HostEnvironment{
		OSName:        attrs.OSName,
		OSVersion:     attrs.OSVersion,
		AppArch:       attrs.AppArch,
		CPULogicalCnt: attrs.CPULogicalCnt,
		MissingFields: missing,
	}
}

// AnonymousUserID returns the stable UUIDv4 scoped to homeDir (.anonymous-user-id).
func AnonymousUserID(homeDir string) (string, error) {
	return internalid.GetOrCreateAnonymousUserID(homeDir)
}
