package core

import (
	"errors"
	"testing"
)

func TestRequiredImageOffload_CountAndBase64Bytes(t *testing.T) {
	t.Parallel()
	// 3 raw images of 300 bytes each => 400 base64 bytes each => 1200 total.
	sizes := []int{300, 300, 300}
	budget := ImageRequestBudget{
		Representation: ImageRepBase64,
		MaxImages:      2,
		MaxBytes:       800,
	}
	if got := RequiredImageOffload(sizes, budget); got != 1 {
		t.Fatalf("RequiredImageOffload = %d, want 1", got)
	}

	err := CheckImageRequestBudget(sizes, budget, "too many images")
	var coded *CodedError
	if !errors.As(err, &coded) || coded.Snapshot.Code != FailureCodeImageOffloadRequired || coded.Snapshot.OffloadImages != 1 {
		t.Fatalf("expected IMAGE_OFFLOAD_REQUIRED(1), got %v", err)
	}

	if err := CheckImageRequestBudget([]int{300, 300}, budget, ""); err != nil {
		t.Fatalf("expected nil when within budget, got %v", err)
	}
}
