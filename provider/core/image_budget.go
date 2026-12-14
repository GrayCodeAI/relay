package core

import "fmt"

// ImageWireRepresentation controls whether image byte accounting measures raw
// binary size or base64-encoded wire payload size.
type ImageWireRepresentation string

const (
	ImageRepRaw    ImageWireRepresentation = "raw"
	ImageRepBase64 ImageWireRepresentation = "base64"
)

// ImageRequestBudget defines route count/byte caps and offload removal quanta.
// Ported from DeepSeek-Harness @deepseek-ai/dsh-llm/request-images.
type ImageRequestBudget struct {
	Representation ImageWireRepresentation
	MaxImages      int // <= 0 means unbounded
	MaxBytes       int // <= 0 means unbounded
	CountQuantum   int // defaults to 1
	ByteQuantum    int // defaults to 1
}

// Base64EncodedLength returns the padded base64 character length for rawBytes.
func Base64EncodedLength(rawBytes int) int {
	if rawBytes <= 0 {
		return 0
	}
	return ((rawBytes + 2) / 3) * 4
}

// RequiredImageOffload returns how many leading (oldest) retained image
// occurrences must be offloaded for the remaining occurrences to fit within
// budget, or 0 when already within budget.
func RequiredImageOffload(rawSizes []int, budget ImageRequestBudget) int {
	if len(rawSizes) == 0 {
		return 0
	}
	lengths := make([]int, len(rawSizes))
	total := 0
	for i, b := range rawSizes {
		if b < 0 {
			b = 0
		}
		if budget.Representation == ImageRepBase64 {
			lengths[i] = Base64EncodedLength(b)
		} else {
			lengths[i] = b
		}
		total += lengths[i]
	}

	excessCount := 0
	if budget.MaxImages > 0 && len(lengths) > budget.MaxImages {
		excessCount = len(lengths) - budget.MaxImages
	}
	excessBytes := 0
	if budget.MaxBytes > 0 && total > budget.MaxBytes {
		excessBytes = total - budget.MaxBytes
	}
	if excessCount == 0 && excessBytes == 0 {
		return 0
	}

	countQuantum := budget.CountQuantum
	if countQuantum <= 0 {
		countQuantum = 1
	}
	byteQuantum := budget.ByteQuantum
	if byteQuantum <= 0 {
		byteQuantum = 1
	}

	removeCount := 0
	if excessCount > 0 {
		removeCount = ((excessCount + countQuantum - 1) / countQuantum) * countQuantum
	}
	removeBytes := 0
	if excessBytes > 0 {
		removeBytes = ((excessBytes + byteQuantum - 1) / byteQuantum) * byteQuantum
	}

	count := 0
	removedBytes := 0
	for _, imgBytes := range lengths {
		byteTargetMet := removeBytes == 0 ||
			(byteQuantum == 1 && removedBytes >= removeBytes) ||
			(byteQuantum > 1 && removedBytes > removeBytes)
		if count >= removeCount && byteTargetMet {
			break
		}
		removedBytes += imgBytes
		count++
	}
	return count
}

// CheckImageRequestBudget returns a CodedError with FailureCodeImageOffloadRequired
// and OffloadImages populated if rawSizes exceed budget, or nil when within budget.
func CheckImageRequestBudget(rawSizes []int, budget ImageRequestBudget, overflowMessage string) error {
	offload := RequiredImageOffload(rawSizes, budget)
	if offload == 0 {
		return nil
	}
	if overflowMessage == "" {
		overflowMessage = "request image budget exceeded"
	}
	return &CodedError{
		Snapshot: FailureSnapshot{
			Message:       fmt.Sprintf("%s; %d more oldest occurrence(s) must be offloaded.", overflowMessage, offload),
			Code:          FailureCodeImageOffloadRequired,
			OffloadImages: offload,
		},
	}
}
