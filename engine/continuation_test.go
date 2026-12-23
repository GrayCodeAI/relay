package engine

import (
	"context"
	"testing"

	"github.com/GrayCodeAI/relay/llm"
	"github.com/GrayCodeAI/relay/provider/core"
)

// scriptedStreams answers every request with the next script.
type scriptedStreams struct {
	continuationProvider
	scripts [][]core.RelayStreamEvent
}

func (p *scriptedStreams) StreamChat(_ context.Context, messages []core.RelayMessage, _ core.ChatOptions) (*core.StreamResult, error) {
	script := p.scripts[len(p.requests)]
	p.requests = append(p.requests, append([]core.RelayMessage(nil), messages...))
	events := make(chan core.RelayStreamEvent, len(script))
	for _, event := range script {
		events <- event
	}
	close(events)
	return llm.NewStreamResult(events, "request", nil), nil
}

func (p *scriptedStreams) run(t *testing.T, limits Limits) (events []core.RelayStreamEvent) {
	t.Helper()
	stream, err := streamWithContinuation(t.Context(), p, []core.RelayMessage{{Role: "user", Content: "question"}}, core.ChatOptions{}, limits)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	for event := range stream.Events {
		events = append(events, event)
	}
	return events
}

// A model can spend its whole limit on thinking. There is no text to continue
// then, and Anthropic refuses the empty assistant message that would stand for
// it, which turned a cut-off answer into a failed request.
func TestAnswerWithoutTextIsNotContinued(t *testing.T) {
	provider := &scriptedStreams{scripts: [][]core.RelayStreamEvent{
		{{Type: "thinking", Thinking: "hm"}, {Type: "content", Content: "\n"}, {Type: "done", StopReason: "max_tokens"}},
		{{Type: "error", Error: "messages.1: all messages must have non-empty content"}},
	}}
	events := provider.run(t, Limits{})
	if last := events[len(events)-1]; last.Type != "done" || last.StopReason != "max_tokens" {
		t.Errorf("the stream ended with %+v, want the cut-off answer", last)
	}
	if len(provider.requests) != 1 {
		t.Errorf("the provider was asked again: %+v", provider.requests[1])
	}
}
