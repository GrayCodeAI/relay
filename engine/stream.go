package engine

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/GrayCodeAI/relay/llm"
	"github.com/GrayCodeAI/relay/provider/core"
)

// Stream is a normalized, pull-based event stream. Next must not be called
// concurrently. Close is idempotent and may be called from another goroutine.
//
// Callers must call Close, or read until Next returns false. Cancelling the
// request context ends the stream with an EventCancelled terminal and releases
// the provider request at once, but the goroutine delivering that terminal
// waits until it is read or Close is called.
type Stream struct {
	ctx    context.Context
	cancel context.CancelFunc
	source *core.StreamResult
	route  Route
	events chan Event
	closed chan struct{}

	mu          sync.Mutex
	current     Event
	err         error
	once        sync.Once
	releaseOnce sync.Once
}

func newStream(ctx context.Context, cancel context.CancelFunc, source *core.StreamResult, route Route) *Stream {
	if ctx == nil {
		ctx = context.Background()
	}
	s := &Stream{
		ctx: ctx, cancel: cancel, source: source, route: route,
		events: make(chan Event, 32), closed: make(chan struct{}),
	}
	go s.forward()
	return s
}

// Next advances to the next event.
func (s *Stream) Next() bool {
	if s == nil {
		return false
	}
	event, ok := <-s.events
	if !ok {
		return false
	}
	s.mu.Lock()
	s.current = event
	s.mu.Unlock()
	return true
}

// Event returns the most recent event produced by Next.
func (s *Stream) Event() Event {
	if s == nil {
		return Event{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current
}

// Err returns the terminal stream error, if any.
func (s *Stream) Err() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Close cancels generation and releases provider resources.
func (s *Stream) Close() error {
	if s == nil {
		return nil
	}
	s.once.Do(func() {
		if s.closed != nil {
			close(s.closed)
		}
		s.release()
	})
	return nil
}

// release cancels the request and closes the provider stream without
// closing the consumer side.
func (s *Stream) release() {
	s.releaseOnce.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
		if s.source != nil {
			s.source.Close()
		}
	})
}

func (s *Stream) forward() {
	defer close(s.events)
	defer s.Close()
	if !s.emit(Event{Type: EventRouteSelected, Route: cloneRoute(&s.route)}) {
		// The context ended before the first event; the stream must still
		// finish with the cancelled terminal instead of closing silently.
		if !s.isClosed() {
			s.finishCancelled(s.source.RequestID)
		}
		return
	}
	for {
		select {
		case <-s.ctx.Done():
			if !s.isClosed() {
				s.finishCancelled(s.source.RequestID)
			}
			return
		case event, ok := <-s.source.Events:
			if !ok {
				if s.ctx.Err() == nil {
					s.setError(classify("stream", s.route, core.ErrStreamTruncated))
				} else if !s.isClosed() {
					s.finishCancelled(s.source.RequestID)
				}
				return
			}
			if event.RequestID == "" && s.source != nil {
				event.RequestID = s.source.RequestID
			}
			if isTerminalFailure(event) && s.ctx.Err() != nil {
				// The caller cancelled or the request deadline passed, and the
				// provider reported the consequence. Only the engine's own
				// context decides this: an upstream timeout carries the same
				// timeout kind but is a provider failure.
				if !s.isClosed() {
					s.finishCancelled(event.RequestID)
				}
				return
			}
			normalized, err := normalizeEvent(event, s.route)
			if err != nil {
				s.setError(classify("stream", s.route, err))
				return
			}
			if !s.emit(normalized) {
				if !s.isClosed() && s.ctx.Err() != nil {
					s.finishCancelled(normalized.RequestID)
				}
				return
			}
			if normalized.Type == EventDone {
				return
			}
		}
	}
}

func (s *Stream) emit(event Event) bool {
	select {
	case s.events <- event:
		return true
	case <-s.ctx.Done():
		return false
	}
}

// finishCancelled records the caller's cancellation as the terminal error and
// emits the terminal cancelled event. The provider request is released first,
// so a host that cancels without draining or closing the stream strands only
// this goroutine, not the upstream connection.
func (s *Stream) finishCancelled(requestID string) {
	err := s.ctx.Err()
	if err == nil {
		return
	}
	s.setError(classify("stream", s.route, err))
	s.release()
	s.emitCancellation(err, requestID)
}

func (s *Stream) emitCancellation(err error, requestID string) {
	if err == nil || s.isClosed() {
		return
	}
	kind := llm.ErrKindCanceled
	if errors.Is(err, context.DeadlineExceeded) {
		kind = llm.ErrKindTimeout
	}
	event := Event{
		Type:      EventCancelled,
		Error:     err.Error(),
		RequestID: requestID,
		ErrorInfo: &llm.StreamErrorInfo{Kind: kind},
		Route:     cloneRoute(&s.route),
	}
	select {
	case s.events <- event:
	case <-s.closed:
	}
}

func (s *Stream) isClosed() bool {
	if s.closed == nil {
		return false
	}
	select {
	case <-s.closed:
		return true
	default:
		return false
	}
}

func (s *Stream) setError(err error) {
	s.mu.Lock()
	s.err = err
	s.mu.Unlock()
}

func normalizeEvent(event core.RelayStreamEvent, route Route) (Event, error) {
	out := Event{
		Content: event.Content, Thinking: event.Thinking, RequestID: event.RequestID,
		Error: event.Error, Warning: event.Warning, ErrorInfo: cloneErrorInfo(event.ErrorInfo),
		Usage: fromClientUsage(event.Usage), StopReason: event.StopReason,
		TTFTms: event.TTFTms, TTFT: event.TTFT, Route: cloneRoute(event.Route),
		ProviderBlock: cloneProviderBlock(event.ProviderBlock),
	}
	if out.TTFTms == 0 {
		out.TTFTms = event.TTFT
	}
	switch event.Type {
	case "content":
		out.Type = EventContentDelta
	case "thinking":
		out.Type = EventThinkingDelta
	case "tool_call":
		out.Type = EventToolCallDone
	case "tool_input_delta":
		out.Type = EventToolCallDelta
	case "done":
		// Usage remains attached to done for backward-friendly single-event
		// accounting; future providers may also emit EventUsage separately.
		out.Type = EventDone
	case "ttft":
		out.Type = EventTTFT
	case "continuation":
		out.Type = EventContinuation
	case "cancelled", "canceled":
		// forward handles the caller's own cancellation before normalizing, so
		// a cancellation reaching here came from a context the provider owns
		// (for example an adapter-side timeout): an upstream failure.
		return Event{}, &Error{
			Code: ErrorProviderUnavailable, Operation: "stream", Provider: route.Provider, Model: route.Model,
			Message: event.Error, Retryable: true,
		}
	case "error":
		if event.Warning != "" {
			// Non-fatal health diagnostic (e.g. a reasoning-only response):
			// client/core marks these with Warning so they can be surfaced
			// without terminating the stream — the terminal done/usage event
			// follows. Forward as a warning event; do not set Err()/stop.
			return Event{
				Type: EventWarning, RequestID: event.RequestID, Error: event.Error,
				ErrorInfo: cloneErrorInfo(event.ErrorInfo), Warning: event.Warning,
				Route: cloneRoute(event.Route),
			}, nil
		}
		if event.ErrorInfo != nil && event.ErrorInfo.Kind == llm.ErrKindTruncated {
			return Event{}, core.ErrStreamTruncated
		}
		return Event{}, streamEventError(event, route)
	default:
		out.Type = event.Type
	}
	if event.ToolCall != nil {
		out.ToolCall = cloneToolCall(event.ToolCall)
	}
	return out, nil
}

// streamEventError converts a fatal provider stream event into the engine's
// typed error. It prefers the event's cause and ErrorInfo over its message text
// so hosts can tell an authentication failure from a rate limit or an outage.
func streamEventError(event core.RelayStreamEvent, route Route) error {
	// forward checked the caller's context, so a timeout or a cancellation here
	// is the provider's.
	theirs := errors.Is(event.Cause, context.Canceled) || errors.Is(event.Cause, context.DeadlineExceeded)
	if event.Cause != nil && !theirs {
		return classify("stream", route, event.Cause)
	}
	err := &Error{
		Code: ErrorProviderUnavailable, Operation: "stream", Provider: route.Provider, Model: route.Model,
		Message: event.Error, Retryable: theirs, Cause: event.Cause,
	}
	info := event.ErrorInfo
	if info == nil {
		return err
	}
	err.Retryable = info.Retryable
	switch info.Kind {
	case llm.ErrKindRateLimited:
		err.Code = ErrorRateLimited
	case llm.ErrKindAuth:
		err.Code = ErrorAuthentication
	case llm.ErrKindContextExceeded:
		err.Code = ErrorContextExceeded
	case llm.ErrKindInvalidRequest, llm.ErrKindContentFiltered:
		err.Code = ErrorInvalidRequest
	case llm.ErrKindCanceled, llm.ErrKindTimeout:
		err.Retryable = true
	}
	return err
}

func cloneErrorInfo(info *llm.StreamErrorInfo) *llm.StreamErrorInfo {
	if info == nil {
		return nil
	}
	cloned := *info
	return &cloned
}

func cloneProviderBlock(block *llm.ProviderBlock) *llm.ProviderBlock {
	if block == nil {
		return nil
	}
	cloned := *block
	cloned.Data = append([]byte(nil), block.Data...)
	return &cloned
}

func cloneToolCall(call *llm.ToolCall) *llm.ToolCall {
	if call == nil {
		return nil
	}
	cloned := *call
	if call.RawArguments != nil {
		cloned.RawArguments = append([]byte(nil), call.RawArguments...)
	}
	if call.ProviderMetadata != nil {
		cloned.ProviderMetadata = make(map[string]json.RawMessage, len(call.ProviderMetadata))
		for key, value := range call.ProviderMetadata {
			cloned.ProviderMetadata[key] = append(json.RawMessage(nil), value...)
		}
	}
	return &cloned
}

// isTerminalFailure reports whether a provider event ends the stream with a
// failure. Warning-marked errors are non-fatal diagnostics.
func isTerminalFailure(event core.RelayStreamEvent) bool {
	return event.Type == "cancelled" || event.Type == "canceled" || event.Type == "error" && event.Warning == ""
}
