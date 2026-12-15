package relay

import (
	"crypto/rand"
	"errors"
	"fmt"
)

const (
	// BatchPurposeConversation identifies primary turn/session telemetry logs.
	BatchPurposeConversation = "conversation"
)

// SessionLogBatchEvent models one canonical session event inside a contiguous delivery batch.
type SessionLogBatchEvent struct {
	Seq  int64  `json:"seq"`
	Type string `json:"type"`
	Data any    `json:"data,omitempty"`
}

// SessionLogBatch represents a contiguous, idempotent batch for OTLP session logging
// (events must exactly span AfterSeq+1 .. ThroughSeq with no gaps).
// Ported from DeepSeek-Harness @deepseek-ai/dsh-telemetry/otel.
type SessionLogBatch struct {
	SessionID     string                 `json:"sessionId"`
	FormatVersion int                    `json:"formatVersion"`
	AfterSeq      int64                  `json:"afterSeq"`
	ThroughSeq    int64                  `json:"throughSeq"`
	BatchID       string                 `json:"batchId"`
	Purpose       string                 `json:"purpose"`
	ModelName     string                 `json:"modelName,omitempty"`
	Environment   map[string]any         `json:"environment,omitempty"`
	Events        []SessionLogBatchEvent `json:"events"`
}

// BuildSessionLogBatch constructs and validates a contiguous SessionLogBatch,
// generating a unique UUIDv4 idempotency BatchID when omitted.
func BuildSessionLogBatch(
	sessionID string,
	formatVersion int,
	afterSeq int64,
	purpose string,
	events []SessionLogBatchEvent,
) (SessionLogBatch, error) {
	if sessionID == "" {
		return SessionLogBatch{}, errors.New("session log batch: sessionId is required")
	}
	if len(events) == 0 {
		return SessionLogBatch{}, errors.New("session log batch: at least one event is required")
	}
	if purpose == "" {
		purpose = BatchPurposeConversation
	}
	expected := afterSeq + 1
	for _, ev := range events {
		if ev.Seq != expected {
			return SessionLogBatch{}, fmt.Errorf("session log batch: expected seq %d, got %d (non-contiguous batch)", expected, ev.Seq)
		}
		expected++
	}
	bid, err := randomBatchUUID()
	if err != nil {
		return SessionLogBatch{}, err
	}
	copied := make([]SessionLogBatchEvent, len(events))
	copy(copied, events)
	return SessionLogBatch{
		SessionID:     sessionID,
		FormatVersion: formatVersion,
		AfterSeq:      afterSeq,
		ThroughSeq:    expected - 1,
		BatchID:       bid,
		Purpose:       purpose,
		Events:        copied,
	}, nil
}

// OTelEventRecord holds caller-selected ordinary analytics fields where every
// attribute value must remain a scalar (never prompts, responses, or secrets).
type OTelEventRecord struct {
	EventName  string         `json:"eventName"`
	Body       string         `json:"body"`
	Timestamp  int64          `json:"timestamp"`
	Attributes map[string]any `json:"attributes,omitempty"`
}

// ValidateOTelEventRecord verifies that EventName is present and all Attributes
// values (recursing at most one nested scalar map) are primitive scalars.
func ValidateOTelEventRecord(rec OTelEventRecord) error {
	if rec.EventName == "" {
		return errors.New("otel event: eventName is required")
	}
	for k, v := range rec.Attributes {
		switch val := v.(type) {
		case string, int, int64, float64, bool:
		case map[string]any:
			for nk, nv := range val {
				switch nv.(type) {
				case string, int, int64, float64, bool:
				default:
					return fmt.Errorf("otel event: nested attribute %s.%s must be a scalar", k, nk)
				}
			}
		default:
			return fmt.Errorf("otel event: attribute %s must be a scalar or scalar map", k)
		}
	}
	return nil
}

func randomBatchUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
