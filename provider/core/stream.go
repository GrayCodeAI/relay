package core

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/GrayCodeAI/relay/llm"
)

// SSEEvent represents a single Server-Sent Event.
type SSEEvent struct {
	Event string
	Data  string
}

// SSE stream constants.
const (
	sseChannelBuffer  = 128
	sseScannerInitBuf = 64 * 1024
	sseScannerMaxBuf  = 2 * 1024 * 1024
	// StreamChannelBuffer is the default buffer size for provider event channels.
	StreamChannelBuffer = 256
	// SSEMaxEventBytes caps the accumulated fields of a single SSE event.
	// Each line is already capped at 2 MiB; without this cap a peer could
	// stream an unbounded run of data lines into one event and exhaust memory.
	SSEMaxEventBytes = 16 * 1024 * 1024
)

// errSSEEventTooLarge reports an SSE event over SSEMaxEventBytes.
var errSSEEventTooLarge = fmt.Errorf("SSE event exceeds %d bytes", SSEMaxEventBytes)

type closeOnceReadCloser struct {
	io.ReadCloser
	once sync.Once
	err  error
}

func (r *closeOnceReadCloser) Close() error {
	r.once.Do(func() { r.err = r.ReadCloser.Close() })
	return r.err
}

func BindStreamBody(ctx context.Context, body io.ReadCloser, cancel context.CancelFunc) (io.ReadCloser, context.CancelFunc) {
	wrapped := &closeOnceReadCloser{ReadCloser: body}
	stop := context.AfterFunc(ctx, func() { _ = wrapped.Close() })
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			cancel()
			stop()
			_ = wrapped.Close()
		})
	}
	return wrapped, cleanup
}

var ErrStreamTruncated = errors.New("stream ended before terminal event")

// coordinatedStreams records, for the Events channel of every live stream
// produced by TransformStreamResult, the context and request ID coordinating
// it. CoordinateStreamResult uses it to avoid stacking an identical lifecycle
// wrapper (and its goroutine and buffer) on every layer a stream crosses.
var coordinatedStreams sync.Map // map[<-chan RelayStreamEvent]streamCoordination

type streamCoordination struct {
	done      <-chan struct{}
	requestID string
}

type StreamEventHandler func(context.Context, RelayStreamEvent) (RelayStreamEvent, error)

// TransformStreamResult forwards source through handler (nil forwards events
// unchanged) and enforces the stream lifecycle: exactly one terminal event
// (done, error or cancelled), a terminal cancelled event carrying
// StreamErrorInfo when ctx ends, a truncated error when the source closes
// without a terminal, and StreamErrorInfo on every terminal error.
//
// Cancelling ctx releases the source immediately, but the terminal event is
// delivered like any other: the forwarding goroutine exits once the consumer
// reads it or calls Close. Consumers must therefore read Events until it is
// closed or call Close; Close is idempotent.
func TransformStreamResult(ctx context.Context, source *StreamResult, handler StreamEventHandler) *StreamResult {
	if source == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	streamCtx, cancel := context.WithCancel(ctx)
	out := make(chan RelayStreamEvent, cap(source.Events))
	closed := make(chan struct{})
	var releaseOnce, closeOnce sync.Once
	// releaseSource stops the upstream request and its connection.
	releaseSource := func() {
		releaseOnce.Do(func() {
			cancel()
			source.Close()
		})
	}
	closeSource := func() {
		closeOnce.Do(func() {
			close(closed)
			releaseSource()
		})
	}

	// emitCancellation delivers the terminal cancelled event when the
	// caller's context ended. Close (closed) suppresses it: the consumer has
	// stopped listening. The upstream is released before the terminal is
	// handed over, so a consumer that cancels but neither drains nor closes
	// the stream strands this goroutine only, not the provider connection.
	emitCancellation := func() {
		if channelClosed(closed) || ctx.Err() == nil {
			return
		}
		releaseSource()
		_ = sendTerminalEvent(out, cancellationEvent(source.RequestID, ctx.Err()), closed)
	}

	var events <-chan RelayStreamEvent = out
	coordinatedStreams.Store(events, streamCoordination{done: ctx.Done(), requestID: source.RequestID})

	go func() {
		defer close(out)
		defer coordinatedStreams.Delete(events)
		defer closeSource()

		for {
			select {
			case <-streamCtx.Done():
				emitCancellation()
				return
			case event, ok := <-source.Events:
				if streamCtx.Err() != nil {
					emitCancellation()
					return
				}
				sourceEnded := !ok
				if sourceEnded {
					if ctx.Err() != nil {
						emitCancellation()
						return
					}
					event = RelayStreamEvent{
						Type:      "error",
						Error:     ErrStreamTruncated.Error(),
						RequestID: source.RequestID,
						ErrorInfo: &llm.StreamErrorInfo{Kind: llm.ErrKindTruncated, Retryable: true},
					}
				}
				if handler != nil {
					var err error
					event, err = handler(streamCtx, event)
					if err != nil {
						if streamCtx.Err() != nil {
							emitCancellation()
							return
						}
						event = streamErrorEvent(source.RequestID, err)
					}
				}
				if event.RequestID == "" {
					event.RequestID = source.RequestID
				}
				event = ensureStreamErrorInfo(event)
				if !sendLifecycleEvent(streamCtx, out, event) {
					// Cancelled while the consumer was behind: the pending
					// event is dropped, but the terminal still follows.
					emitCancellation()
					return
				}
				if sourceEnded || isTerminalStreamEvent(event) {
					return
				}
			}
		}
	}()

	return llm.NewStreamResult(out, source.RequestID, closeSource)
}

// CoordinateStreamResult applies the TransformStreamResult lifecycle to source
// without transforming events. A source that TransformStreamResult already
// coordinates under a context with the same Done channel (the same context,
// or one derived only by adding values) and the same request ID is returned
// unchanged: another wrapper would behave identically.
func CoordinateStreamResult(ctx context.Context, source *StreamResult) *StreamResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if source != nil {
		if value, ok := coordinatedStreams.Load(source.Events); ok {
			if c, _ := value.(streamCoordination); c.done == ctx.Done() && c.requestID == source.RequestID {
				return source
			}
		}
	}
	return TransformStreamResult(ctx, source, nil)
}

func cancellationEvent(requestID string, err error) RelayStreamEvent {
	kind := llm.ErrKindCanceled
	if errors.Is(err, context.DeadlineExceeded) {
		kind = llm.ErrKindTimeout
	}
	message := "context canceled"
	if err != nil {
		message = err.Error()
	}
	return RelayStreamEvent{
		Type:      "cancelled",
		Error:     message,
		RequestID: requestID,
		ErrorInfo: &llm.StreamErrorInfo{Kind: kind},
	}
}

func streamErrorEvent(requestID string, err error) RelayStreamEvent {
	kind := llm.ErrKindInternal
	retryable := false
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		kind = llm.ErrKindTimeout
		retryable = true
	case errors.Is(err, context.Canceled):
		kind = llm.ErrKindCanceled
	default:
		retryable = true
	}
	message := "stream transform failed"
	if err != nil {
		message = err.Error()
	}
	return RelayStreamEvent{
		Type:      "error",
		Error:     message,
		RequestID: requestID,
		ErrorInfo: &llm.StreamErrorInfo{Kind: kind, Retryable: retryable},
	}
}

// ensureStreamErrorInfo guarantees that every terminal error-ish event leaving
// this package carries a populated ErrorInfo, so consumers can dispatch on
// Kind/Retryable instead of re-parsing the human-readable Error string.
//
// Events that already carry ErrorInfo are returned untouched — the producer or
// a handler knows more than can be inferred from the message alone. Non-error
// events are returned untouched.
func ensureStreamErrorInfo(event RelayStreamEvent) RelayStreamEvent {
	if event.ErrorInfo != nil {
		return event
	}
	switch event.Type {
	case "error":
		kind, retryable := inferStreamErrorKind(event.Error)
		event.ErrorInfo = &llm.StreamErrorInfo{Kind: kind, Retryable: retryable}
	case "cancelled", "canceled":
		// A cancellation is never an internal fault and never retryable; only
		// a deadline distinguishes it from a plain cancel.
		kind := llm.ErrKindCanceled
		if inferred, _ := inferStreamErrorKind(event.Error); inferred == llm.ErrKindTimeout {
			kind = llm.ErrKindTimeout
		}
		event.ErrorInfo = &llm.StreamErrorInfo{Kind: kind}
	}
	return event
}

// inferStreamErrorKind maps a provider error message onto a portable
// StreamErrorInfo kind and retryability.
//
// Like classifyProviderError, it keys on common cross-provider substrings
// rather than a per-provider table, so it does not become a maintenance sink
// across relay's many providers. Matching is deliberately textual only: bare
// HTTP status digits are not matched, because they false-positive against
// ordinary content such as model ids and token counts. Only Go's own
// "context canceled" text maps to the canceled kind: a bare "cancelled" is as
// likely to be provider prose ("subscription cancelled") as a cancellation.
// Whether a canceled or timeout kind is the caller's cancellation is decided
// by the consumer from its own context, never from this inference.
// Unrecognized messages fall back to internal/retryable, matching
// streamErrorEvent.
func inferStreamErrorKind(message string) (kind string, retryable bool) {
	msg := strings.ToLower(message)
	switch {
	case msg == "":
		return llm.ErrKindInternal, true
	case containsAny(msg, "rate limit", "too many requests", "rate_limit",
		"quota exceeded", "exceeded your current quota", "insufficient_quota",
		"insufficient credits", "billing"):
		return llm.ErrKindRateLimited, true
	case containsAny(msg, "api key", "api_key", "unauthorized", "unauthenticated",
		"authentication", "invalid_api_key", "forbidden", "permission denied"):
		return llm.ErrKindAuth, false
	case containsAny(msg, "context length", "context window", "maximum context",
		"too many tokens", "context_length_exceeded", "context_exceeded"):
		return llm.ErrKindContextExceeded, false
	case containsAny(msg, "content filter", "content_filter", "content_policy",
		"responsible_ai", "content_filtered"):
		return llm.ErrKindContentFiltered, false
	case containsAny(msg, "deadline exceeded", "timeout", "timed out", "etimedout"):
		return llm.ErrKindTimeout, true
	case containsAny(msg, "context canceled", "context cancelled"):
		return llm.ErrKindCanceled, false
	case containsAny(msg, "service unavailable", "bad gateway", "temporarily unavailable",
		"upstream error", "overloaded_error", "overloaded"):
		return llm.ErrKindUnavailable, true
	case containsAny(msg, "invalid request", "invalid_request", "invalid_request_error",
		"unsupported parameter", "unprocessable"):
		return llm.ErrKindInvalidRequest, false
	default:
		return llm.ErrKindInternal, true
	}
}

func containsAny(haystack string, needles ...string) bool {
	for _, needle := range needles {
		if strings.Contains(haystack, needle) {
			return true
		}
	}
	return false
}

func isTerminalStreamEvent(event RelayStreamEvent) bool {
	return event.Type == "done" || event.Type == "cancelled" || event.Type == "canceled" || event.Type == "error" && event.Warning == ""
}

func sendLifecycleEvent(ctx context.Context, out chan<- RelayStreamEvent, event RelayStreamEvent) bool {
	select {
	case out <- event:
		return true
	case <-ctx.Done():
		return false
	}
}

func sendTerminalEvent(out chan<- RelayStreamEvent, event RelayStreamEvent, closed <-chan struct{}) bool {
	select {
	case out <- event:
		return true
	case <-closed:
		return false
	}
}

func channelClosed(closed <-chan struct{}) bool {
	select {
	case <-closed:
		return true
	default:
		return false
	}
}

func CloneUsage(usage *RelayUsage) *RelayUsage {
	if usage == nil {
		return nil
	}
	cloned := *usage
	return &cloned
}

func MergeUsage(previous, current *RelayUsage) *RelayUsage {
	if previous == nil {
		merged := CloneUsage(current)
		if merged != nil && merged.TotalTokens == 0 {
			merged.TotalTokens = merged.PromptTokens + merged.CompletionTokens
		}
		return merged
	}
	if current == nil {
		return CloneUsage(previous)
	}
	merged := &RelayUsage{
		PromptTokens:        max(previous.PromptTokens, current.PromptTokens),
		CompletionTokens:    max(previous.CompletionTokens, current.CompletionTokens),
		CacheCreationTokens: max(previous.CacheCreationTokens, current.CacheCreationTokens),
		CacheReadTokens:     max(previous.CacheReadTokens, current.CacheReadTokens),
		ThinkingTokens:      max(previous.ThinkingTokens, current.ThinkingTokens),
	}
	merged.TotalTokens = max(usageTotal(previous), usageTotal(current), merged.PromptTokens+merged.CompletionTokens)
	return merged
}

func UsageDelta(previous, current *RelayUsage) *RelayUsage {
	if current == nil {
		return nil
	}
	if previous == nil {
		delta := CloneUsage(current)
		if delta.TotalTokens == 0 {
			delta.TotalTokens = delta.PromptTokens + delta.CompletionTokens
		}
		if usageIsZero(delta) {
			return nil
		}
		return delta
	}

	delta := &RelayUsage{
		PromptTokens:        positiveUsageDelta(current.PromptTokens, previous.PromptTokens),
		CompletionTokens:    positiveUsageDelta(current.CompletionTokens, previous.CompletionTokens),
		CacheCreationTokens: positiveUsageDelta(current.CacheCreationTokens, previous.CacheCreationTokens),
		CacheReadTokens:     positiveUsageDelta(current.CacheReadTokens, previous.CacheReadTokens),
		ThinkingTokens:      positiveUsageDelta(current.ThinkingTokens, previous.ThinkingTokens),
	}
	currentTotal := usageTotal(current)
	previousTotal := usageTotal(previous)
	switch {
	case current.TotalTokens == 0:
		delta.TotalTokens = delta.PromptTokens + delta.CompletionTokens
	case currentTotal > previousTotal:
		delta.TotalTokens = currentTotal - previousTotal
	case delta.PromptTokens > 0 || delta.CompletionTokens > 0:
		delta.TotalTokens = delta.PromptTokens + delta.CompletionTokens
	}
	if usageIsZero(delta) {
		return nil
	}
	return delta
}

func positiveUsageDelta(current, previous int) int {
	if current <= previous {
		return 0
	}
	return current - previous
}

func usageTotal(usage *RelayUsage) int {
	if usage.TotalTokens > 0 {
		return usage.TotalTokens
	}
	return usage.PromptTokens + usage.CompletionTokens
}

func usageIsZero(usage *RelayUsage) bool {
	return usage.PromptTokens == 0 &&
		usage.CompletionTokens == 0 &&
		usage.CacheCreationTokens == 0 &&
		usage.CacheReadTokens == 0 &&
		usage.ThinkingTokens == 0 &&
		usage.TotalTokens == 0
}

// ParseSSEStream reads an SSE stream and sends events to a channel.
// The goroutine closes the channel and body when done or context is cancelled.
// Scanner errors, and an event larger than SSEMaxEventBytes, are emitted as
// SSEEvent with Event="error" so callers can detect truncation.
func ParseSSEStream(ctx context.Context, body io.ReadCloser, logger *slog.Logger) <-chan SSEEvent {
	ch := make(chan SSEEvent, sseChannelBuffer)
	go func() {
		defer close(ch)
		defer func() { _ = body.Close() }()

		scanner := bufio.NewScanner(body)
		scanner.Buffer(make([]byte, 0, sseScannerInitBuf), sseScannerMaxBuf)

		var event, data strings.Builder
		dispatch := func() bool {
			if data.Len() == 0 {
				event.Reset()
				data.Reset()
				return true
			}
			select {
			case ch <- SSEEvent{Event: strings.TrimSpace(event.String()), Data: strings.TrimSpace(data.String())}:
				event.Reset()
				data.Reset()
				return true
			case <-ctx.Done():
				return false
			}
		}

		fits := func(field string) bool {
			return event.Len()+data.Len()+len(field)+1 <= SSEMaxEventBytes
		}

		var readErr error
		for scanner.Scan() {
			if ctx.Err() != nil {
				return
			}

			line := scanner.Text()
			if line == "" {
				if !dispatch() {
					return
				}
				continue
			}
			if field, ok := strings.CutPrefix(line, "event:"); ok {
				if !fits(field) {
					readErr = errSSEEventTooLarge
					break
				}
				event.WriteString(field)
			} else if field, ok := strings.CutPrefix(line, "data:"); ok {
				if !fits(field) {
					readErr = errSSEEventTooLarge
					break
				}
				if data.Len() > 0 {
					data.WriteByte('\n')
				}
				data.WriteString(field)
			}
		}
		if readErr == nil {
			readErr = scanner.Err()
		}
		if err := readErr; err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil || errors.Is(err, context.Canceled) {
				return
			}
			logger.Warn("SSE stream read error", "error", err)
			select {
			case ch <- SSEEvent{Event: "error", Data: fmt.Sprintf("stream read error: %v", err)}:
			case <-ctx.Done():
			}
			return
		}
		dispatch()
	}()
	return ch
}

// --- Anthropic streaming ---

type anthropicStreamEvent struct {
	Type  string `json:"type"`
	Index int    `json:"index,omitempty"`
	Delta *struct {
		Type        string `json:"type"`
		Text        string `json:"text,omitempty"`
		Thinking    string `json:"thinking,omitempty"`
		PartialJSON string `json:"partial_json,omitempty"`
	} `json:"delta,omitempty"`
	ContentBlock *struct {
		Type string `json:"type"`
		ID   string `json:"id,omitempty"`
		Name string `json:"name,omitempty"`
		Text string `json:"text,omitempty"`
	} `json:"content_block,omitempty"`
}

// ProcessAnthropicStream converts Anthropic SSE events to RelayStreamEvents.
// Handles text, tool_use (with input_json_delta), and thinking blocks.
func ProcessAnthropicStream(ctx context.Context, sseEvents <-chan SSEEvent, logger *slog.Logger) <-chan RelayStreamEvent {
	return ProcessAnthropicStreamWithOpts(ctx, sseEvents, logger, time.Now())
}

func ProcessAnthropicStreamWithOpts(ctx context.Context, sseEvents <-chan SSEEvent, logger *slog.Logger, start time.Time) <-chan RelayStreamEvent {
	ch := make(chan RelayStreamEvent, StreamChannelBuffer)
	go func() {
		defer close(ch)

		// Track current tool call being accumulated
		type toolAccum struct {
			id, name string
			jsonBuf  strings.Builder
		}
		var currentTool *toolAccum
		blockTypes := make(map[int]string)
		var stopReason string

		// TTFT: wall-clock milliseconds to the first content or tool-call delta.
		var ttftMs int
		var ttftEmitted bool

		for {
			select {
			case <-ctx.Done():
				return
			case evt, ok := <-sseEvents:
				if !ok {
					// Stream closed — Emit partial tool call as error if incomplete
					if currentTool != nil {
						Emit(ctx, ch, RelayStreamEvent{
							Type:  "error",
							Error: fmt.Sprintf("stream closed with incomplete tool call: %s", currentTool.name),
						})
						currentTool = nil
					}
					return
				}
				// Propagate SSE-level errors
				if evt.Event == "error" {
					Emit(ctx, ch, RelayStreamEvent{Type: "error", Error: evt.Data})
					return
				}
				data := strings.TrimSpace(evt.Data)
				if data == "" || data == "[DONE]" {
					continue
				}
				var ae anthropicStreamEvent
				if err := json.Unmarshal([]byte(data), &ae); err != nil {
					logger.Debug("failed to parse anthropic event", "error", err)
					continue
				}

				switch ae.Type {
				case "content_block_start":
					if ae.ContentBlock != nil {
						blockTypes[ae.Index] = ae.ContentBlock.Type
						switch ae.ContentBlock.Type {
						case "tool_use":
							currentTool = &toolAccum{id: ae.ContentBlock.ID, name: ae.ContentBlock.Name}
						case "thinking":
							// thinking block started, deltas will follow
						}
					}

				case "content_block_delta":
					if ae.Delta == nil {
						continue
					}
					switch ae.Delta.Type {
					case "text_delta":
						if ae.Delta.Text != "" {
							if strings.Contains(blockTypes[ae.Index], "thinking") {
								Emit(ctx, ch, RelayStreamEvent{Type: "thinking", Thinking: ae.Delta.Text})
							} else {
								// TTFT: record and Emit on the first content token.
								if !ttftEmitted {
									ttftEmitted = true
									ttftMs = int(time.Since(start) / time.Millisecond)
									Emit(ctx, ch, RelayStreamEvent{Type: "ttft", TTFT: ttftMs})
								}
								Emit(ctx, ch, RelayStreamEvent{Type: "content", Content: ae.Delta.Text})
							}
						}
					case "input_json_delta":
						if currentTool != nil && ae.Delta.PartialJSON != "" {
							// TTFT: first tool-call argument fragment.
							if !ttftEmitted {
								ttftEmitted = true
								ttftMs = int(time.Since(start) / time.Millisecond)
								Emit(ctx, ch, RelayStreamEvent{Type: "ttft", TTFT: ttftMs})
							}
							currentTool.jsonBuf.WriteString(ae.Delta.PartialJSON)
						}
					case "thinking_delta":
						// The Messages API carries the text in "thinking"; some
						// compatible gateways send it in "text".
						thinking := ae.Delta.Thinking
						if thinking == "" {
							thinking = ae.Delta.Text
						}
						if thinking != "" {
							Emit(ctx, ch, RelayStreamEvent{Type: "thinking", Thinking: thinking})
						}
					}

				case "content_block_stop":
					delete(blockTypes, ae.Index)
					if currentTool != nil {
						rawJSON := currentTool.jsonBuf.String()
						if strings.TrimSpace(rawJSON) == "" {
							// A tool called without arguments streams no
							// argument fragments; its input is an empty object.
							rawJSON = "{}"
						}
						var args map[string]interface{}
						if err := json.Unmarshal([]byte(rawJSON), &args); err != nil {
							logger.Warn("invalid tool call JSON accumulated", "tool", currentTool.name, "error", err)
							Emit(ctx, ch, RelayStreamEvent{
								Type:  "error",
								Error: fmt.Sprintf("invalid tool call JSON for %s: %v", currentTool.name, err),
							})
						} else {
							Emit(ctx, ch, RelayStreamEvent{
								Type:     "tool_call",
								ToolCall: &ToolCall{ID: currentTool.id, Name: currentTool.name, Arguments: args},
							})
						}
						currentTool = nil
					}

				case "message_stop":
					Emit(ctx, ch, RelayStreamEvent{Type: "done", StopReason: stopReason, TTFTms: ttftMs})
					return

				case "message_delta":
					// Contains usage (output_tokens) and stop_reason
					var md struct {
						Delta *struct {
							StopReason string `json:"stop_reason"`
						} `json:"delta"`
						Usage *struct {
							OutputTokens        int `json:"output_tokens"`
							OutputTokensDetails struct {
								ThinkingTokens int `json:"thinking_tokens"`
							} `json:"output_tokens_details"`
						} `json:"usage"`
					}
					if err := json.Unmarshal([]byte(data), &md); err != nil {
						logger.Warn("stream: failed to parse anthropic content_block_stop metadata", "error", err)
					}
					if md.Delta != nil && md.Delta.StopReason != "" {
						stopReason = md.Delta.StopReason
					}
					if md.Usage != nil && md.Usage.OutputTokens > 0 {
						Emit(ctx, ch, RelayStreamEvent{
							Type: "usage",
							Usage: &RelayUsage{
								CompletionTokens: md.Usage.OutputTokens,
								ThinkingTokens:   md.Usage.OutputTokensDetails.ThinkingTokens,
							},
						})
					}

				case "message_start":
					// Contains input token count
					var ms struct {
						Message struct {
							Usage struct {
								InputTokens              int `json:"input_tokens"`
								CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
								CacheReadInputTokens     int `json:"cache_read_input_tokens"`
							} `json:"usage"`
						} `json:"message"`
					}
					if err := json.Unmarshal([]byte(data), &ms); err != nil {
						logger.Warn("stream: failed to parse anthropic message_start", "error", err)
					}
					// input_tokens leaves out cached input (a fully cached
					// prompt reports zero); PromptTokens includes it.
					u := ms.Message.Usage
					if prompt := u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens; prompt > 0 {
						Emit(ctx, ch, RelayStreamEvent{
							Type: "usage",
							Usage: &RelayUsage{
								PromptTokens:        prompt,
								CacheCreationTokens: u.CacheCreationInputTokens,
								CacheReadTokens:     u.CacheReadInputTokens,
							},
						})
					}

				case "error":
					Emit(ctx, ch, RelayStreamEvent{Type: "error", Error: data})
					return
				}
			}
		}
	}()
	return ch
}

// --- OpenAI streaming ---

type openaiStreamChoice struct {
	Delta struct {
		Content string `json:"content,omitempty"`
		// ReasoningContent carries the model's chain-of-thought on OpenAI-compatible
		// providers that expose it as a separate channel (DeepSeek, Qwen, MiniMax-M2,
		// some OpenRouter/z.ai routes). Without this field relay would drop it.
		ReasoningContent string `json:"reasoning_content,omitempty"`
		Role             string `json:"role,omitempty"`
		ToolCalls        []struct {
			Index    int    `json:"index"`
			ID       string `json:"id,omitempty"`
			Function struct {
				Name      string `json:"name,omitempty"`
				Arguments string `json:"arguments,omitempty"`
			} `json:"function"`
			ExtraContent json.RawMessage `json:"extra_content,omitempty"`
		} `json:"tool_calls,omitempty"`
	} `json:"delta"`
	FinishReason *string         `json:"finish_reason"`
	Error        json.RawMessage `json:"error,omitempty"`
}

type openaiStreamPayload struct {
	Choices []openaiStreamChoice `json:"choices"`
	Usage   *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
		PromptDetails    struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		CompletionDetails struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	} `json:"usage,omitempty"`
	// Error is set when the provider fails after the 200 response headers and
	// reports it as an ordinary data event (vLLM, OpenRouter and others).
	Error json.RawMessage `json:"error,omitempty"`
}

// failure returns the message of a failure reported in the event, or "". It is
// in the event itself, in its choice, or only in the finish reason.
func (p openaiStreamPayload) failure() string {
	message := inBandErrorMessage(p.Error)
	if message == "" && len(p.Choices) > 0 {
		choice := p.Choices[0]
		message = inBandErrorMessage(choice.Error)
		if message == "" && choice.FinishReason != nil {
			message = BrokenOff(*choice.FinishReason)
		}
	}
	return message
}

// openAIUsageGrace bounds the wait for the usage chunk, which OpenAI sends
// after the chunk carrying finish_reason. A provider that keeps the
// connection open without sending usage or [DONE] delays completion by at most
// this long.
const openAIUsageGrace = 3 * time.Second

// thinkSplitter separates inline <think>...</think> reasoning out of streamed
// content. Some OpenAI-compatible models (DeepSeek, Qwen, and local models via
// Ollama/openrouter) Emit chain-of-thought inline in delta.content wrapped in
// <think> tags rather than in a dedicated reasoning_content field. Left in the
// content stream this leaks reasoning into the assistant's answer text. The
// splitter is fed each content delta in order and routes the pieces to the
// content and thinking channels respectively. It is byte-accurate across chunk
// boundaries: a tag split across two deltas is buffered until it can be matched.
type thinkSplitter struct {
	inThink bool
	pending string // buffered bytes that may be the start of a (partial) tag
}

const (
	thinkOpen  = "<think>"
	thinkClose = "</think>"
)

// feed consumes one content delta and returns the visible content and the
// reasoning extracted from it (either may be empty).
func (s *thinkSplitter) feed(delta string) (content, thinking string) {
	buf := s.pending + delta
	s.pending = ""
	var c, t strings.Builder
	for len(buf) > 0 {
		if s.inThink {
			idx := strings.Index(buf, thinkClose)
			if idx == -1 {
				// No close tag yet. Keep a possible partial close tag suffix
				// buffered; Emit the rest as thinking.
				keep := partialSuffixLen(buf, thinkClose)
				t.WriteString(buf[:len(buf)-keep])
				s.pending = buf[len(buf)-keep:]
				buf = ""
				continue
			}
			t.WriteString(buf[:idx])
			buf = buf[idx+len(thinkClose):]
			s.inThink = false
		} else {
			idx := strings.Index(buf, thinkOpen)
			if idx == -1 {
				keep := partialSuffixLen(buf, thinkOpen)
				c.WriteString(buf[:len(buf)-keep])
				s.pending = buf[len(buf)-keep:]
				buf = ""
				continue
			}
			c.WriteString(buf[:idx])
			buf = buf[idx+len(thinkOpen):]
			s.inThink = true
		}
	}
	return c.String(), t.String()
}

// partialSuffixLen returns the length of the longest suffix of s that is a
// proper (non-empty) prefix of tag — i.e. bytes that might begin tag but can't
// be confirmed until more input arrives.
func partialSuffixLen(s, tag string) int {
	max := len(tag) - 1
	if max > len(s) {
		max = len(s)
	}
	for n := max; n > 0; n-- {
		if strings.HasPrefix(tag, s[len(s)-n:]) {
			return n
		}
	}
	return 0
}

// ProcessOpenAIStream converts OpenAI SSE events to RelayStreamEvents.
// Handles text deltas and tool call streaming by index.
// Also instruments TTFT (time-to-first-token) and runs a RepeatDetector to
// synthesise a finish_reason:"repeat" event when the stream loops.
func ProcessOpenAIStream(ctx context.Context, sseEvents <-chan SSEEvent, logger *slog.Logger) <-chan RelayStreamEvent {
	return ProcessOpenAIStreamWithOpts(ctx, sseEvents, logger, DefaultRepeatDetector(), time.Now())
}

func ProcessOpenAIStreamWithOpts(ctx context.Context, sseEvents <-chan SSEEvent, logger *slog.Logger, repeat *RepeatDetector, start time.Time) <-chan RelayStreamEvent {
	ch := make(chan RelayStreamEvent, StreamChannelBuffer)
	go func() {
		defer close(ch)

		// Accumulate tool calls by index. tools keeps every call in order of
		// arrival; open is the call that fragments of an index belong to.
		type toolAccum struct {
			index    int
			id, name string
			argsBuf  strings.Builder
			extra    json.RawMessage
		}
		var tools []*toolAccum
		open := make(map[int]*toolAccum)
		toolsEmitted := false
		var splitter thinkSplitter

		// Health signals accumulated across the stream so a reasoning-only or
		// empty response can be reported as a precise diagnostic at the end.
		var sawReasoning bool
		var contentLen int
		var finishReason string

		// TTFT: wall-clock milliseconds to the first content or tool-call delta.
		var ttftMs int
		var ttftEmitted bool

		emitTools := func() {
			if toolsEmitted {
				return
			}
			toolsEmitted = true
			// The text is complete too: what was held back as the possible
			// start of a think tag is part of it.
			if rest := splitter.pending; rest != "" && !splitter.inThink {
				contentLen += len(rest)
				Emit(ctx, ch, RelayStreamEvent{Type: "content", Content: rest})
			}
			// Sort by index so tool calls are emitted in the order the
			// model produced them.
			sort.SliceStable(tools, func(i, j int) bool { return tools[i].index < tools[j].index })
			for _, t := range tools {
				call := NewToolCall(t.id, t.name, t.argsBuf.String())
				KeepExtraContent(&call, t.extra)
				Emit(ctx, ch, RelayStreamEvent{Type: "tool_call", ToolCall: &call})
			}
		}

		// Some providers repeat the running total in every chunk, and hosts
		// bill each report. The total goes out once, before the stream ends.
		var usage *RelayUsage
		reportUsage := func() {
			if usage != nil {
				Emit(ctx, ch, RelayStreamEvent{Type: "usage", Usage: usage})
			}
		}

		// finish emits the terminal done event, preceded by a non-fatal health
		// diagnostic when the response produced no usable content/tool-calls.
		// The diagnostic rides an error-type event (so consumers that only
		// read .Error still see it) but is marked non-fatal via the Warning
		// field: downstream layers must surface it without terminating the
		// stream, because the terminal done event follows immediately.
		finish := func(stopReason string) {
			emitTools()
			reportUsage()
			health := DetectResponseHealth(ResponseSignals{
				SawReasoning: sawReasoning,
				ContentLen:   contentLen,
				ToolCalls:    len(tools),
				FinishReason: finishReason,
				StreamEnded:  true,
			})
			if d := health.Diagnostic(); d != "" {
				Emit(ctx, ch, RelayStreamEvent{Type: "error", Error: d, Warning: d})
			}
			Emit(ctx, ch, RelayStreamEvent{Type: "done", StopReason: stopReason, TTFTms: ttftMs})
		}

		// finished is set once finish_reason was seen. The answer is complete
		// then; only the trailing usage chunk is still awaited.
		finished := false
		var grace <-chan time.Time

		for {
			select {
			case <-ctx.Done():
				return
			case <-grace:
				finish(finishReason)
				return
			case evt, ok := <-sseEvents:
				if !ok {
					if finished {
						finish(finishReason)
					} else {
						reportUsage()
					}
					return
				}
				// Propagate SSE-level errors. After finish_reason they can no
				// longer affect the answer, only the usage report.
				if evt.Event == "error" {
					if finished {
						finish(finishReason)
						return
					}
					reportUsage()
					Emit(ctx, ch, RelayStreamEvent{Type: "error", Error: evt.Data})
					return
				}
				data := strings.TrimSpace(evt.Data)
				if data == "" {
					continue
				}
				if data == "[DONE]" {
					finish(finishReason)
					return
				}

				var oe openaiStreamPayload
				if err := json.Unmarshal([]byte(data), &oe); err != nil {
					logger.Debug("failed to parse openai event", "error", err)
					continue
				}
				if message := oe.failure(); message != "" && !finished {
					reportUsage()
					Emit(ctx, ch, RelayStreamEvent{Type: "error", Error: message})
					return
				}

				if oe.Usage != nil {
					usage = MergeUsage(usage, &RelayUsage{
						PromptTokens:     oe.Usage.PromptTokens,
						CompletionTokens: oe.Usage.CompletionTokens,
						TotalTokens:      oe.Usage.TotalTokens,
						CacheReadTokens:  oe.Usage.PromptDetails.CachedTokens,
						ThinkingTokens:   oe.Usage.CompletionDetails.ReasoningTokens,
					})
				}
				if finished {
					if oe.Usage != nil {
						finish(finishReason)
						return
					}
					continue
				}

				if len(oe.Choices) == 0 {
					continue
				}
				choice := oe.Choices[0]

				// Reasoning exposed as a dedicated channel (DeepSeek/Qwen/etc.):
				// route it to a thinking event so it never lands in the answer.
				if choice.Delta.ReasoningContent != "" {
					sawReasoning = true
					Emit(ctx, ch, RelayStreamEvent{Type: "thinking", Thinking: choice.Delta.ReasoningContent})
				}

				// Text content. Split out any inline <think>...</think> reasoning
				// so models that embed chain-of-thought in content don't leak it.
				if choice.Delta.Content != "" {
					content, thinking := splitter.feed(choice.Delta.Content)
					if thinking != "" {
						sawReasoning = true
						Emit(ctx, ch, RelayStreamEvent{Type: "thinking", Thinking: thinking})
					}
					if content != "" {
						// TTFT: record and Emit a dedicated event on the first token.
						if !ttftEmitted {
							ttftEmitted = true
							ttftMs = int(time.Since(start) / time.Millisecond)
							Emit(ctx, ch, RelayStreamEvent{Type: "ttft", TTFT: ttftMs})
						}
						contentLen += len(content)
						Emit(ctx, ch, RelayStreamEvent{Type: "content", Content: content})
						// Repeat detection: abort if stream is looping.
						if repeat != nil {
							repeat.Feed(content)
							if repeat.IsRepeating() {
								finishReason = "repeat"
								finish("repeat")
								return
							}
						}
					}
				}

				// Tool calls by index
				for _, tc := range choice.Delta.ToolCalls {
					// TTFT: first tool-call argument fragment counts as the first token.
					if !ttftEmitted && tc.Function.Arguments != "" {
						ttftEmitted = true
						ttftMs = int(time.Since(start) / time.Millisecond)
						Emit(ctx, ch, RelayStreamEvent{Type: "ttft", TTFT: ttftMs})
					}
					t := open[tc.Index]
					// Gemini's compatible endpoint sends parallel calls without
					// an index. Such a call begins with its name, and either a
					// new id or arguments although the last ones are complete.
					if t == nil || tc.Function.Name != "" &&
						(tc.ID != "" && t.id != "" && tc.ID != t.id ||
							strings.TrimSpace(tc.Function.Arguments) != "" && json.Valid([]byte(t.argsBuf.String()))) {
						t = &toolAccum{index: tc.Index}
						tools = append(tools, t)
						open[tc.Index] = t
					}
					if tc.ID != "" {
						t.id = tc.ID
					}
					if tc.Function.Name != "" {
						t.name = tc.Function.Name
					}
					if tc.Function.Arguments != "" {
						t.argsBuf.WriteString(tc.Function.Arguments)
					}
					if len(tc.ExtraContent) > 0 {
						t.extra = tc.ExtraContent
					}
				}

				// Some compatible servers send "" instead of null until the end.
				if choice.FinishReason != nil && *choice.FinishReason != "" {
					finishReason = *choice.FinishReason
					if oe.Usage != nil {
						finish(finishReason)
						return
					}
					// Tool calls are complete; the host need not wait for usage.
					emitTools()
					finished = true
					grace = time.After(openAIUsageGrace)
				}
			}
		}
	}()
	return ch
}

// NewToolCall builds a call from its wire fields. A call without arguments
// gets an empty object. Arguments that are not a JSON object are kept under
// "_raw", so a host can tell a broken call from one without arguments. A
// missing id is made up, because the next turn links the result to it.
func NewToolCall(id, name, arguments string) ToolCall {
	if id == "" {
		id = newToolCallID()
	}
	args := map[string]interface{}{}
	if strings.TrimSpace(arguments) != "" {
		if err := json.Unmarshal([]byte(arguments), &args); err != nil {
			args = map[string]interface{}{"_raw": arguments}
		} else if args == nil { // the document was "null"
			args = map[string]interface{}{}
		}
	}
	return ToolCall{ID: id, Name: name, Arguments: args}
}

// ExtraContentKey names the member in which Gemini's OpenAI-compatible endpoint
// signs a tool call, on the wire and in ToolCall.ProviderMetadata.
const ExtraContentKey = "extra_content"

// KeepExtraContent stores what came with a call for its replay.
func KeepExtraContent(call *ToolCall, extra json.RawMessage) {
	if len(extra) > 0 && string(extra) != "null" {
		call.ProviderMetadata = map[string]json.RawMessage{ExtraContentKey: extra}
	}
}

// newToolCallID returns an id that is unique in the conversation.
func newToolCallID() string { return "call_" + rand.Text() }

func Emit(ctx context.Context, ch chan<- RelayStreamEvent, evt RelayStreamEvent) {
	select {
	case ch <- evt:
	case <-ctx.Done():
	}
}

// ParseInlineToolCalls detects and extracts tool calls embedded in text content.
// Three text-embedded formats are recognized, tried in order:
//
//   - Moonshot/kimi (canopywave): <|tool_calls_section_begin|> <|tool_call_begin|>
//     functions.ToolName:0 <|tool_call_argument_begin|> {"arg":"val"} <|tool_call_end|>
//     <|tool_calls_section_end|>
//   - Hermes/Nous (Qwen, and most OpenAI-compatible local models served via
//     vLLM/SGLang/Ollama): each call is a JSON object {"name":...,"arguments":{...}}
//     wrapped in <tool_call>...</tool_call> XML tags, with parallel calls emitted
//     as repeated tag pairs. This is the format Qwen2.5/QwQ Emit; Qwen3-Coder uses
//     a structurally similar but distinct "qwen3_xml" variant not handled here.
//   - Bare JSON brace-match (last resort): a {"name":...,"arguments":{...}} object
//     found via strings.Index(text, `{"`) / strings.LastIndex(text, "}") without
//     any wrapper tags. Used by some fine-tuned models and direct JSON outputs.
//
// Providers that already surface tool calls through the structured tool_calls
// channel never reach this path — it is a fallback for models that inline them.
func ParseInlineToolCalls(text string) (cleanText string, toolCalls []ToolCall) {
	const marker = "<|tool_calls_section_begin|>"
	idx := strings.Index(text, marker)
	if idx < 0 {
		// Try Hermes/Nous <tool_call> format first.
		clean, calls := parseHermesToolCalls(text)
		if len(calls) > 0 {
			return clean, calls
		}
		// Tier 3: bare brace-match JSON fallback.
		return parseBraceMatchToolCall(text)
	}

	cleanText = strings.TrimSpace(text[:idx])
	section := text[idx:]

	// Extract individual tool calls
	calls := strings.Split(section, "<|tool_call_begin|>")
	for _, call := range calls[1:] { // skip first empty part
		endIdx := strings.Index(call, "<|tool_call_end|>")
		if endIdx < 0 {
			continue
		}
		call = call[:endIdx]

		// Parse function name: "functions.ToolName:0"
		nameStart := strings.TrimSpace(call)
		argStart := strings.Index(nameStart, "<|tool_call_argument_begin|>")
		if argStart < 0 {
			continue
		}
		funcLine := strings.TrimSpace(nameStart[:argStart])
		argJSON := strings.TrimSpace(nameStart[argStart+len("<|tool_call_argument_begin|>"):])

		// Extract tool name from "functions.ToolName:0"
		toolName := funcLine
		if dotIdx := strings.Index(funcLine, "."); dotIdx >= 0 {
			toolName = funcLine[dotIdx+1:]
		}
		if colonIdx := strings.Index(toolName, ":"); colonIdx >= 0 {
			toolName = toolName[:colonIdx]
		}

		// Parse arguments JSON
		var args map[string]interface{}
		if err := json.Unmarshal([]byte(argJSON), &args); err != nil {
			args = map[string]interface{}{"_raw": argJSON}
		}

		toolCalls = append(toolCalls, ToolCall{
			ID:        newToolCallID(),
			Name:      toolName,
			Arguments: args,
		})
	}

	return cleanText, toolCalls
}

// hermesToolCallOpen/Close delimit a Hermes/Nous-format tool call. Qwen and most
// OpenAI-compatible local models Emit calls as <tool_call>{json}</tool_call>.
const (
	hermesToolCallOpen  = "<tool_call>"
	hermesToolCallClose = "</tool_call>"
)

// parseHermesToolCalls extracts Hermes/Nous <tool_call>{"name","arguments"}</tool_call>
// blocks from text. It returns the text with every (well-formed) tool-call block
// removed and the parsed calls. A block whose body cannot be parsed as a function
// call is left in the cleaned text untouched, so malformed output is surfaced to
// the user rather than silently dropped.
func parseHermesToolCalls(text string) (cleanText string, toolCalls []ToolCall) {
	if !strings.Contains(text, hermesToolCallOpen) {
		return text, nil
	}

	var clean strings.Builder
	rest := text
	for {
		open := strings.Index(rest, hermesToolCallOpen)
		if open < 0 {
			clean.WriteString(rest)
			break
		}
		body := rest[open+len(hermesToolCallOpen):]
		close := strings.Index(body, hermesToolCallClose)
		if close < 0 {
			// Unterminated tag — keep the remainder verbatim and stop.
			clean.WriteString(rest)
			break
		}
		inner := strings.TrimSpace(body[:close])
		after := body[close+len(hermesToolCallClose):]

		if tc, ok := parseHermesCall(inner); ok {
			// Drop the block from the visible text.
			clean.WriteString(rest[:open])
			toolCalls = append(toolCalls, tc)
		} else {
			// Not a recognizable call: leave the whole block in place.
			clean.WriteString(rest[:open+len(hermesToolCallOpen)+close+len(hermesToolCallClose)])
		}
		rest = after
	}

	cleanText = strings.TrimSpace(clean.String())
	return cleanText, toolCalls
}

// parseHermesCall parses a single Hermes tool-call body — a JSON object with
// "name" and "arguments" keys. "arguments" may be either a nested object or a
// JSON-encoded string (both forms appear in the wild); a string is decoded one
// level.
func parseHermesCall(inner string) (ToolCall, bool) {
	var raw struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(inner), &raw); err != nil || raw.Name == "" {
		return ToolCall{}, false
	}

	args := map[string]interface{}{}
	if len(raw.Arguments) > 0 {
		if err := json.Unmarshal(raw.Arguments, &args); err != nil {
			// "arguments" came through as a JSON string — decode once more.
			var asString string
			if json.Unmarshal(raw.Arguments, &asString) == nil && asString != "" {
				if err := json.Unmarshal([]byte(asString), &args); err != nil {
					args = map[string]interface{}{"_raw": asString}
				}
			} else {
				args = map[string]interface{}{"_raw": string(raw.Arguments)}
			}
		}
	}

	return ToolCall{
		ID:        newToolCallID(),
		Name:      raw.Name,
		Arguments: args,
	}, true
}

// parseBraceMatchToolCall is the third and last tier in ParseInlineToolCalls.
// It looks for a bare {"name":...,"arguments":{...}} JSON object in text
// (without any wrapper tags) using a start/end brace search and attempts to
// parse it as a Hermes-shape tool call. On success it returns the text before
// the JSON object as clean text and a single parsed tool call. On failure —
// including malformed JSON or a missing "name" field — it returns the original
// text verbatim with no tool calls, so the caller sees the raw model output
// rather than a silent drop.
func parseBraceMatchToolCall(text string) (cleanText string, toolCalls []ToolCall) {
	start := strings.Index(text, `{"`)
	if start < 0 {
		return text, nil
	}
	end := strings.LastIndex(text, "}")
	if end <= start {
		return text, nil
	}
	// The JSON object must run to the end of the response. Trailing prose
	// after a JSON-shaped snippet is a strong signal the snippet is an
	// example or explanation (e.g. inside a code fence, or mid-sentence),
	// not an actual tool call — executing such a false positive would be
	// surprising and potentially destructive.
	if strings.TrimSpace(text[end+1:]) != "" {
		return text, nil
	}
	candidate := text[start : end+1]
	if tc, ok := parseHermesCall(candidate); ok {
		return strings.TrimSpace(text[:start]), []ToolCall{tc}
	}
	return text, nil
}

// Error-body parsing now lives in provider_errors.go (parseProviderError +
// formatAPIError), which classifies the failure and echoes the upstream
// correlation id uniformly across all provider request paths.
