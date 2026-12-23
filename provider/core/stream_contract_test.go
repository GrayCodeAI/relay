package core

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func collectStream(t *testing.T, process func(context.Context, <-chan SSEEvent, *slog.Logger) <-chan RelayStreamEvent, payloads ...string) []RelayStreamEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	in := make(chan SSEEvent, len(payloads))
	for _, p := range payloads {
		in <- SSEEvent{Data: p}
	}
	close(in)
	var out []RelayStreamEvent
	for ev := range process(ctx, in, slog.Default()) {
		out = append(out, ev)
	}
	if ctx.Err() != nil {
		t.Fatal("stream did not finish")
	}
	return out
}

// OpenAI sends the include_usage chunk after the chunk carrying
// finish_reason, with an empty choices array. It must reach the host, and
// before the terminal done event, because hosts stop reading at done.
func TestOpenAIStreamReportsUsageSentAfterFinishReason(t *testing.T) {
	events := collectStream(
		t, ProcessOpenAIStream,
		`{"choices":[{"delta":{"content":"hi"},"finish_reason":null}],"usage":null}`,
		`{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":null}`,
		`{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}}`,
		`[DONE]`,
	)
	usageAt, doneAt := -1, -1
	for i, ev := range events {
		switch ev.Type {
		case "usage":
			usageAt = i
			if ev.Usage.PromptTokens != 7 || ev.Usage.CompletionTokens != 2 {
				t.Fatalf("usage = %+v", ev.Usage)
			}
		case "done":
			if doneAt >= 0 {
				t.Fatal("more than one done event")
			}
			doneAt = i
			if ev.StopReason != "stop" {
				t.Fatalf("stop reason = %q", ev.StopReason)
			}
		}
	}
	if usageAt < 0 || doneAt < usageAt {
		t.Fatalf("usage at %d, done at %d in %+v", usageAt, doneAt, events)
	}
}

// Anthropic sends no input_json_delta fragments (or only empty ones) for a
// tool called without arguments. That is a valid call with empty input.
func TestAnthropicStreamAcceptsToolCallWithoutArguments(t *testing.T) {
	events := collectStream(
		t, ProcessAnthropicStream,
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t1","name":"list_files","input":{}}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":""}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`,
		`{"type":"message_stop"}`,
	)
	var call *ToolCall
	for _, ev := range events {
		if ev.Type == "error" {
			t.Fatalf("unexpected stream error: %s", ev.Error)
		}
		if ev.Type == "tool_call" {
			call = ev.ToolCall
		}
	}
	if call == nil || call.Name != "list_files" || call.Arguments == nil || len(call.Arguments) != 0 {
		t.Fatalf("tool call = %+v", call)
	}
}

// The thinking_delta payload carries its text in "thinking", not "text".
func TestAnthropicStreamReportsThinkingDeltas(t *testing.T) {
	events := collectStream(
		t, ProcessAnthropicStream,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"step one"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_stop"}`,
	)
	for _, ev := range events {
		if ev.Type == "thinking" && ev.Thinking == "step one" {
			return
		}
	}
	t.Fatalf("no thinking event in %+v", events)
}

func terminal(events []RelayStreamEvent) RelayStreamEvent {
	if len(events) == 0 {
		return RelayStreamEvent{}
	}
	return events[len(events)-1]
}

// Providers that fail after sending 200 report the failure as a data event.
// A following [DONE] must not turn the partial answer into a success.
func TestOpenAIStreamReportsInBandErrors(t *testing.T) {
	for name, payload := range map[string]string{
		"object": `{"error":{"message":"engine crashed","type":"server_error","code":500}}`,
		"string": `{"error":"engine crashed"}`,
	} {
		t.Run(name, func(t *testing.T) {
			events := collectStream(t, ProcessOpenAIStream,
				`{"choices":[{"delta":{"content":"partial"},"finish_reason":null}]}`, payload, `[DONE]`)
			last := terminal(events)
			if last.Type != "error" || !strings.Contains(last.Error, "engine crashed") {
				t.Fatalf("terminal event = %+v", last)
			}
		})
	}
}

// OpenRouter puts the error next to the partial text or in the choice, and
// DeepSeek only gives a finish reason. The partial text is not the answer.
func TestOpenAIStreamReportsAnAnswerBrokenOff(t *testing.T) {
	for name, tc := range map[string]struct{ payload, want string }{
		"choice error":    {`{"choices":[{"delta":{"content":""},"finish_reason":"error","error":{"code":502,"message":"upstream is gone"}}]}`, "upstream is gone"},
		"finish reason":   {`{"choices":[{"delta":{},"finish_reason":"error"}]}`, "error"},
		"out of capacity": {`{"choices":[{"delta":{},"finish_reason":"insufficient_system_resource"}]}`, "insufficient_system_resource"},
	} {
		t.Run(name, func(t *testing.T) {
			events := collectStream(t, ProcessOpenAIStream,
				`{"choices":[{"delta":{"content":"partial"},"finish_reason":null}]}`, tc.payload, `[DONE]`)
			if last := terminal(events); last.Type != "error" || !strings.Contains(last.Error, tc.want) {
				t.Fatalf("terminal event = %+v", last)
			}
		})
	}
}

func TestOpenAIStreamIgnoresNullError(t *testing.T) {
	events := collectStream(t, ProcessOpenAIStream,
		`{"choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}],"error":null}`, `[DONE]`)
	if last := terminal(events); last.Type != "done" || last.StopReason != "stop" {
		t.Fatalf("terminal event = %+v", last)
	}
}

// A provider that closes the connection right after finish_reason completed
// the answer, even without usage or [DONE].
func TestOpenAIStreamCompletesWhenClosedAfterFinishReason(t *testing.T) {
	events := collectStream(t, ProcessOpenAIStream,
		`{"choices":[{"delta":{"content":"hi"},"finish_reason":"length"}]}`)
	if last := terminal(events); last.Type != "done" || last.StopReason != "length" {
		t.Fatalf("terminal event = %+v", last)
	}
}

// A provider that holds the connection open after finish_reason must not
// hang the turn.
func TestOpenAIStreamBoundsTheWaitForUsage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		in := make(chan SSEEvent, 1)
		in <- SSEEvent{Data: `{"choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}]}`}
		start := time.Now()
		var last RelayStreamEvent
		for ev := range ProcessOpenAIStream(ctx, in, slog.Default()) {
			last = ev
		}
		if last.Type != "done" || time.Since(start) != openAIUsageGrace {
			t.Fatalf("terminal event = %+v after %v", last, time.Since(start))
		}
	})
}

// Some compatible servers send "finish_reason": "" instead of null while the
// answer is still being written.
func TestOpenAIStreamReadsPastAnEmptyFinishReason(t *testing.T) {
	events := collectStream(t, ProcessOpenAIStream,
		`{"choices":[{"delta":{"content":"one "},"finish_reason":""}]}`,
		`{"choices":[{"delta":{"content":"two"},"finish_reason":""}]}`,
		`{"choices":[{"delta":{},"finish_reason":"stop"}]}`, `[DONE]`)
	var text string
	for _, ev := range events {
		text += ev.Content
	}
	if last := terminal(events); text != "one two" || last.Type != "done" || last.StopReason != "stop" {
		t.Fatalf("text = %q, terminal event = %+v", text, last)
	}
}

// Gemini's compatible endpoint streams every call whole and without an index,
// so the index alone cannot tell parallel calls apart.
func TestOpenAIStreamSeparatesCallsThatShareAnIndex(t *testing.T) {
	const (
		callA     = `{"id":"","type":"function","function":{"name":"read","arguments":"{\"path\":\"a\"}"}}`
		callB     = `{"id":"","type":"function","function":{"name":"read","arguments":"{\"path\":\"b\"}"}}`
		finished  = `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`
		callDelta = `{"choices":[{"delta":{"tool_calls":[%s]}}]}`
	)
	for name, tc := range map[string]struct {
		deltas []string
		want   []string
	}{
		"one chunk each": {deltas: []string{callA, callB}, want: []string{"a", "b"}},
		"same chunk":     {deltas: []string{callA + "," + callB}, want: []string{"a", "b"}},
		"fragments with ids": {
			deltas: []string{
				`{"id":"1","function":{"name":"read","arguments":""}}`, `{"function":{"arguments":"{\"path\":\"a\"}"}}`,
				`{"id":"2","function":{"name":"read","arguments":""}}`, `{"function":{"arguments":"{\"path\":\"b\"}"}}`,
			},
			want: []string{"a", "b"},
		},
		// One call: servers that repeat the name, or that send a new id with
		// every fragment.
		"repeated name": {
			deltas: []string{
				`{"id":"1","function":{"name":"read","arguments":"{\"path\":"}}`,
				`{"id":"1","function":{"name":"read","arguments":"\"a\"}"}}`,
				`{"id":"1","function":{"name":"read","arguments":""}}`,
			},
			want: []string{"a"},
		},
		"changing id": {
			deltas: []string{
				`{"id":"1","function":{"name":"read","arguments":"{\"path\":"}}`,
				`{"id":"2","function":{"arguments":"\"a\"}"}}`,
			},
			want: []string{"a"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var payloads []string
			for _, delta := range tc.deltas {
				payloads = append(payloads, fmt.Sprintf(callDelta, delta))
			}
			var got []string
			for _, ev := range collectStream(t, ProcessOpenAIStream, append(payloads, finished)...) {
				if ev.Type == "tool_call" {
					path, _ := ev.ToolCall.Arguments["path"].(string)
					got = append(got, path)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("calls = %q, want %q", got, tc.want)
			}
		})
	}
}

// An event with blank data carries nothing. Some servers send one to keep the
// connection open.
func TestOpenAIStreamSkipsBlankEvents(t *testing.T) {
	body := io.NopCloser(strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"one \"}}]}\n\n" +
		"data: \n\n: ping\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"two\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	var text string
	var last RelayStreamEvent
	for ev := range ProcessOpenAIStream(t.Context(), ParseSSEStream(t.Context(), body, slog.Default()), slog.Default()) {
		text += ev.Content
		last = ev
	}
	if text != "one two" || last.Type != "done" || last.StopReason != "stop" {
		t.Fatalf("text = %q, terminal event = %+v", text, last)
	}
}

// "<" and "<t" could begin a think tag, so they are held back until more text
// arrives. At the end of the answer nothing more does.
func TestOpenAIStreamKeepsTheLastCharacters(t *testing.T) {
	for _, answer := range []string{"a <", "<ul><li>x</li><t"} {
		var text string
		for _, ev := range collectStream(t, ProcessOpenAIStream,
			fmt.Sprintf(`{"choices":[{"delta":{"content":%q}}]}`, answer),
			`{"choices":[{"delta":{},"finish_reason":"length"}]}`, `[DONE]`) {
			text += ev.Content
		}
		if text != answer {
			t.Errorf("text = %q, want %q", text, answer)
		}
	}
}

func TestStreamsReportCachedAndReasoningTokens(t *testing.T) {
	var usage *RelayUsage
	for _, ev := range collectStream(t, ProcessOpenAIStream,
		`{"choices":[{"delta":{"content":"x"},"finish_reason":"stop"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":8},"completion_tokens_details":{"reasoning_tokens":3}}}`) {
		usage = MergeUsage(usage, ev.Usage)
	}
	if usage == nil || usage.CacheReadTokens != 8 || usage.ThinkingTokens != 3 {
		t.Fatalf("openai usage = %+v", usage)
	}
	usage = nil
	for _, ev := range collectStream(t, ProcessAnthropicStream,
		`{"type":"message_start","message":{"usage":{"input_tokens":0,"cache_read_input_tokens":90,"cache_creation_input_tokens":4}}}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":6}}`,
		`{"type":"message_stop"}`) {
		usage = MergeUsage(usage, ev.Usage)
	}
	if usage == nil || usage.CacheReadTokens != 90 || usage.CacheCreationTokens != 4 || usage.CompletionTokens != 6 {
		t.Fatalf("anthropic usage = %+v", usage)
	}
}

// The next turn links a tool result to its call by id. Gemini's compatible
// endpoint sends empty ids and then refuses a result with an empty one.
func TestCallsWithoutAnIDGetOne(t *testing.T) {
	seen := map[string]bool{}
	for range 2 { // two turns of one conversation
		for _, ev := range collectStream(t, ProcessOpenAIStream,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"","function":{"name":"a","arguments":"{}"}},{"index":1,"function":{"name":"b","arguments":"{}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`) {
			if ev.Type == "tool_call" {
				if ev.ToolCall.ID == "" || seen[ev.ToolCall.ID] {
					t.Errorf("call %s has the id %q", ev.ToolCall.Name, ev.ToolCall.ID)
				}
				seen[ev.ToolCall.ID] = true
			}
		}
	}
	if len(seen) != 4 {
		t.Fatalf("ids = %v", seen)
	}
}

// Gemini's compatible endpoint repeats the running total in every chunk. Hosts
// bill each report, so an exchange must make exactly one.
func TestOpenAIStreamReportsUsageOnce(t *testing.T) {
	const usage = `"usage":{"prompt_tokens":100,"completion_tokens":%d,"total_tokens":%d}`
	total := func(completion int) string { return fmt.Sprintf(usage, completion, 100+completion) }
	for name, payloads := range map[string][]string{
		"in every chunk": {
			`{"choices":[{"delta":{"content":"a"}}],` + total(1) + `}`,
			`{"choices":[{"delta":{"content":"b"}}],` + total(2) + `}`,
			`{"choices":[{"delta":{"content":"c"},"finish_reason":"stop"}],` + total(3) + `}`,
		},
		"in every chunk and after the end": {
			`{"choices":[{"delta":{"content":"a"}}],` + total(1) + `}`,
			`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
			`{"choices":[],` + total(3) + `}`,
		},
		"until the provider fails": {
			`{"choices":[{"delta":{"content":"a"}}],` + total(2) + `}`,
			`{"choices":[{"delta":{"content":"b"}}],` + total(3) + `}`,
			`{"error":{"message":"overloaded"}}`,
		},
		"until the connection drops": {
			`{"choices":[{"delta":{"content":"a"}}],` + total(2) + `}`,
			`{"choices":[{"delta":{"content":"b"}}],` + total(3) + `}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			var reports []RelayUsage
			for _, ev := range collectStream(t, ProcessOpenAIStream, payloads...) {
				if ev.Usage != nil {
					reports = append(reports, *ev.Usage)
				}
			}
			if want := (RelayUsage{PromptTokens: 100, CompletionTokens: 3, TotalTokens: 103}); len(reports) != 1 || reports[0] != want {
				t.Errorf("reports = %+v, want only %+v", reports, want)
			}
		})
	}
}
