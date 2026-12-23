package httpapi

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/GrayCodeAI/relay/engine"
)

// errStreamIncomplete reports an engine stream that ended without a terminal
// event or an error.
var errStreamIncomplete = errors.New("the provider stream ended before completion")

// chunkWriter writes one chat completion as OpenAI stream chunks. The
// response starts with its first chunk, so a failure before that can still be
// answered with an HTTP status.
type chunkWriter struct {
	w            http.ResponseWriter
	flush        func()
	id           string
	created      int64
	model        string
	route        *engine.Route
	includeUsage bool
	usage        *engine.Usage // of the current provider request
	earlierUsage *engine.Usage // of the requests it continues
	tools        toolCallTracker
	started      bool
}

func (c *chunkWriter) start() {
	if c.started {
		return
	}
	c.started = true
	header := c.w.Header()
	header.Set("Content-Type", "text/event-stream")
	header.Set("Cache-Control", "no-cache")
	header.Set("Connection", "keep-alive")
	header.Set("X-Accel-Buffering", "no")
	setRouteHeaders(header, c.route)
	c.delta(map[string]any{"role": "assistant", "content": ""})
}

func (c *chunkWriter) chunk(choices []any, usage any) {
	chunk := map[string]any{
		"id": c.id, "object": "chat.completion.chunk", "created": c.created, "model": c.model, "choices": choices,
	}
	if c.includeUsage {
		// Every chunk carries the member once usage was asked for; it is null
		// on all but the last.
		chunk["usage"] = usage
	}
	_, _ = fmt.Fprintf(c.w, "data: %s\n\n", mustJSON(chunk))
	c.flush()
}

func (c *chunkWriter) delta(delta map[string]any) {
	c.start()
	c.chunk([]any{map[string]any{"index": 0, "delta": delta, "finish_reason": nil}}, nil)
}

func (c *chunkWriter) toolCalls(deltas []toolCallDelta) {
	for _, d := range deltas {
		c.delta(map[string]any{"tool_calls": []any{d}})
	}
}

// finish ends a completed stream.
func (c *chunkWriter) finish(reason string) {
	c.start()
	c.chunk([]any{map[string]any{
		"index": 0, "delta": map[string]any{}, "finish_reason": finishReason(reason, c.tools.count > 0),
	}}, nil)
	if usage := addUsage(c.earlierUsage, c.usage); c.includeUsage && usage != nil {
		// Without a provider report there is no usage chunk: zeros would claim
		// the request was free.
		c.chunk([]any{}, usageFrom(usage))
	}
	_, _ = fmt.Fprint(c.w, "data: [DONE]\n\n")
	c.flush()
}

// fail ends a failed stream. Neither finish_reason nor [DONE] is sent, so no
// client can take the partial answer for a whole one. Official OpenAI clients
// raise on an event whose data has an "error" member.
func (c *chunkWriter) fail(err error) {
	if !c.started {
		writeEngineError(c.w, err)
		return
	}
	_, e := fromEngineError(err)
	_, _ = fmt.Fprintf(c.w, "event: error\ndata: %s\n\n", mustJSON(e.envelope()))
	c.flush()
}

func (s *Server) handleChatStream(w http.ResponseWriter, r *http.Request, gr engine.GenerateRequest, includeUsage bool) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, apiError{Type: "api_error", Message: "response does not support streaming"})
		return
	}
	stream, err := s.gen.Stream(r.Context(), gr)
	if err != nil {
		if r.Context().Err() == nil {
			writeEngineError(w, err)
		}
		return
	}
	defer func() { _ = stream.Close() }()

	out := &chunkWriter{
		w: w, flush: flusher.Flush, id: randomID("chatcmpl-"), created: time.Now().Unix(),
		model: gr.Preference.PreferredModelID, includeUsage: includeUsage,
	}
	for stream.Next() {
		ev := stream.Event()
		if ev.Route != nil && ev.Route.Model != "" {
			out.model, out.route = ev.Route.Model, ev.Route
		}
		out.usage = mergeUsage(out.usage, ev.Usage)
		switch ev.Type {
		case engine.EventContentDelta:
			if ev.Content != "" {
				out.delta(map[string]any{"content": ev.Content})
			}
		case engine.EventThinkingDelta:
			// Reasoning has no place in the chat completions format, but it
			// shows the request is alive: let the client see the stream open.
			out.start()
		case engine.EventToolCallStart:
			out.toolCalls(out.tools.start(ev.ToolCall))
		case engine.EventToolCallDelta:
			out.toolCalls(out.tools.fragment(ev.ToolCall, ev.Content))
		case engine.EventToolCallDone:
			out.toolCalls(out.tools.done(ev.ToolCall))
		case engine.EventContinuation:
			// The reports that follow belong to another provider request.
			out.earlierUsage, out.usage = addUsage(out.earlierUsage, out.usage), nil
		case engine.EventDone:
			out.finish(ev.StopReason)
			return
		}
	}
	if r.Context().Err() != nil {
		return // The client is gone.
	}
	err = stream.Err()
	if err == nil {
		err = errStreamIncomplete
	}
	out.fail(err)
}

// addUsage returns the sum of two requests' usage, nil if neither has any.
func addUsage(a, b *engine.Usage) *engine.Usage {
	if a == nil || b == nil {
		return cmp.Or(a, b)
	}
	return &engine.Usage{
		PromptTokens:        a.PromptTokens + b.PromptTokens,
		CompletionTokens:    a.CompletionTokens + b.CompletionTokens,
		TotalTokens:         a.TotalTokens + b.TotalTokens,
		CacheCreationTokens: a.CacheCreationTokens + b.CacheCreationTokens,
		CacheReadTokens:     a.CacheReadTokens + b.CacheReadTokens,
		ThinkingTokens:      a.ThinkingTokens + b.ThinkingTokens,
	}
}

// mergeUsage combines partial reports of one request: providers may send prompt
// and completion counts in separate events, or cumulative counts repeatedly.
func mergeUsage(have, update *engine.Usage) *engine.Usage {
	if update == nil {
		return have
	}
	if have == nil {
		have = &engine.Usage{}
	}
	return &engine.Usage{
		PromptTokens:        max(have.PromptTokens, update.PromptTokens),
		CompletionTokens:    max(have.CompletionTokens, update.CompletionTokens),
		TotalTokens:         max(have.TotalTokens, update.TotalTokens),
		CacheCreationTokens: max(have.CacheCreationTokens, update.CacheCreationTokens),
		CacheReadTokens:     max(have.CacheReadTokens, update.CacheReadTokens),
		ThinkingTokens:      max(have.ThinkingTokens, update.ThinkingTokens),
	}
}

// toolCallDelta is one element of a chunk's delta.tool_calls. ID, type and
// name appear only on a call's first delta; clients concatenate arguments.
type toolCallDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments"`
	} `json:"function"`
	ExtraContent json.RawMessage `json:"extra_content,omitempty"`
}

func newToolCallDelta(index int, arguments string) toolCallDelta {
	d := toolCallDelta{Index: index}
	d.Function.Arguments = arguments
	return d
}

// toolCallTracker gives each call of one response a stable index and turns
// the engine's start, fragment and done events into deltas that carry every
// argument byte exactly once.
type toolCallTracker struct {
	count int
	byID  map[string]*trackedCall
}

type trackedCall struct {
	index    int
	streamed bool // argument fragments were sent
	done     bool
}

func (t *toolCallTracker) open(call *engine.ToolCall, arguments string) (*trackedCall, toolCallDelta) {
	tracked := &trackedCall{index: t.count}
	t.count++
	id := call.ID
	if id == "" {
		id = randomID("call_")
	}
	if t.byID == nil {
		t.byID = make(map[string]*trackedCall)
	}
	t.byID[id] = tracked
	d := newToolCallDelta(tracked.index, arguments)
	d.ID, d.Type, d.Function.Name = id, "function", call.Name
	d.ExtraContent = call.ProviderMetadata[extraContent]
	return tracked, d
}

func (t *toolCallTracker) start(call *engine.ToolCall) []toolCallDelta {
	// A call without an ID cannot be matched to its later events; its done
	// event carries everything.
	if call == nil || call.ID == "" || call.Name == "" || t.byID[call.ID] != nil {
		return nil
	}
	_, d := t.open(call, "")
	return []toolCallDelta{d}
}

func (t *toolCallTracker) fragment(call *engine.ToolCall, arguments string) []toolCallDelta {
	if call == nil || arguments == "" {
		return nil
	}
	tracked := t.byID[call.ID]
	if tracked == nil || tracked.done {
		return nil
	}
	tracked.streamed = true
	return []toolCallDelta{newToolCallDelta(tracked.index, arguments)}
}

func (t *toolCallTracker) done(call *engine.ToolCall) []toolCallDelta {
	if call == nil || call.Name == "" {
		return nil
	}
	// Calls without an ID are always distinct: Gemini sends parallel calls to
	// one function that way.
	if tracked := t.byID[call.ID]; call.ID != "" && tracked != nil {
		if tracked.done {
			return nil
		}
		tracked.done = true
		if tracked.streamed {
			return nil
		}
		return []toolCallDelta{newToolCallDelta(tracked.index, formatArguments(*call))}
	}
	tracked, d := t.open(call, formatArguments(*call))
	tracked.done = true
	return []toolCallDelta{d}
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte(`{"error":{"message":"marshal failed","type":"api_error"}}`)
	}
	return b
}
