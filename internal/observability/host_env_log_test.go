package relay

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestHostEnvAndShellProbe(t *testing.T) {
	t.Parallel()
	env := CollectHostEnvironment(t.Context())
	if env.OSName == "" || env.AppArch == "" || env.CPULogicalCnt <= 0 {
		t.Fatalf("unexpected host environment: %+v", env)
	}
	if ImplementationFromExecutable("/usr/bin/bash") != "gnu-bash" {
		t.Fatal("expected gnu-bash")
	}
	if got := ParseShellProbeOutput("GNU bash, version 5.2.21(1)-release"); got.ShellImpl != "gnu-bash" || got.ShellVersion != "5.2.21" {
		t.Fatalf("ParseShellProbeOutput mismatch: %+v", got)
	}
	if got := ParseShellProbeOutput("zsh 5.9 (x86_64)"); got.ShellVersion != "5.9" {
		t.Fatalf("ParseShellProbeOutput zsh mismatch: %+v", got)
	}

	cache := NewExecutionEnvironmentCache(30 * time.Second)
	calls := 0
	t0 := time.Now()
	_ = cache.Probe(t.Context(), "bash", "bash", t0, func(context.Context, string) (string, error) {
		calls++
		return "", errors.New("temp fail")
	})
	// Within cooldown -> should not re-invoke probeFn
	_ = cache.Probe(t.Context(), "bash", "bash", t0.Add(5*time.Second), func(context.Context, string) (string, error) {
		calls++
		return "", nil
	})
	if calls != 1 {
		t.Fatalf("expected cooldown to suppress second probe, got %d calls", calls)
	}
	// After cooldown -> succeeds and settles
	res := cache.Probe(t.Context(), "bash", "bash", t0.Add(35*time.Second), func(context.Context, string) (string, error) {
		calls++
		return "GNU bash, version 5.2.21(1)-release", nil
	})
	if calls != 2 || res.ShellVersion != "5.2.21" {
		t.Fatalf("expected post-cooldown success, calls=%d res=%+v", calls, res)
	}
}

func TestSessionLogBatch_AndOTelValidation(t *testing.T) {
	t.Parallel()
	batch, err := BuildSessionLogBatch("sess-1", 2, 10, "", []SessionLogBatchEvent{
		{Seq: 11, Type: "user/message"},
		{Seq: 12, Type: "assistant/message"},
	})
	if err != nil || batch.ThroughSeq != 12 || batch.BatchID == "" || batch.Purpose != BatchPurposeConversation {
		t.Fatalf("BuildSessionLogBatch unexpected: %+v err=%v", batch, err)
	}
	// Gap rejected
	if _, err := BuildSessionLogBatch("sess-1", 2, 10, "", []SessionLogBatchEvent{
		{Seq: 11, Type: "a"},
		{Seq: 13, Type: "b"},
	}); err == nil {
		t.Fatal("expected gap error for non-contiguous seqs")
	}

	if err := ValidateOTelEventRecord(OTelEventRecord{
		EventName: "relay.turn",
		Attributes: map[string]any{
			"tokens": 42,
			"meta":   map[string]any{"cached": true},
		},
	}); err != nil {
		t.Fatalf("valid OTel record failed: %v", err)
	}
	if err := ValidateOTelEventRecord(OTelEventRecord{
		EventName:  "relay.turn",
		Attributes: map[string]any{"bad": []string{"slice"}},
	}); err == nil {
		t.Fatal("expected non-scalar slice attribute rejection")
	}
}
