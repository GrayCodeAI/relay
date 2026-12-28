package conversation

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GrayCodeAI/relay/llm"
	"github.com/GrayCodeAI/relay/provider/core"
)

// Each call consumes a script. Reading the output channel to completion
// synchronizes access to the captured prompts and all provider calls.
type scriptedProvider struct {
	mockStreamProvider
	replies [][]core.RelayStreamEvent
	prompts [][]core.RelayMessage
	closed  atomic.Int32
}

func (p *scriptedProvider) StreamChat(_ context.Context, messages []core.RelayMessage, _ core.ChatOptions) (*core.StreamResult, error) {
	index := len(p.prompts)
	p.prompts = append(p.prompts, messages)
	if index >= len(p.replies) {
		return nil, errors.New("no more replies")
	}
	reply := p.replies[index]
	ch := make(chan core.RelayStreamEvent, len(reply))
	for _, evt := range reply {
		ch <- evt
	}
	// A nil slice leaves the stream open to simulate an unresponsive provider.
	if reply != nil {
		close(ch)
	}
	return llm.NewStreamResult(ch, "", func() { p.closed.Add(1) }), nil
}

func readEvents(t *testing.T, events <-chan Event) []Event {
	t.Helper()
	var got []Event
	timeout := time.After(3 * time.Second)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				return got
			}
			got = append(got, ev)
		case <-timeout:
			t.Fatal("conversation stream did not close")
		}
	}
}

func startScript(t *testing.T, p *scriptedProvider) (*Engine, []Event) {
	t.Helper()
	e := testEngine(t)
	e.provider = p
	events, err := e.Prompt(t.Context(), "hello", PromptOpts{Model: "demo", MaxTokens: 10})
	if err != nil {
		t.Fatal(err)
	}
	return e, readEvents(t, events)
}

func TestStreamRequiresTerminalEvent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		reply []core.RelayStreamEvent
	}{
		{"empty close", []core.RelayStreamEvent{}},
		{"partial close", []core.RelayStreamEvent{{Type: "content", Content: "part"}}},
		{"cancelled", []core.RelayStreamEvent{{Type: "cancelled", Error: "stopped"}}},
		{"error with no detail", []core.RelayStreamEvent{{Type: "error"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &scriptedProvider{replies: [][]core.RelayStreamEvent{tc.reply}}
			e, got := startScript(t, p)
			if len(got) == 0 || got[len(got)-1].Type != EventError || got[len(got)-1].Error == "" {
				t.Errorf("expected a terminal error, got %+v", got)
			}
			if n := p.closed.Load(); n != 1 {
				t.Errorf("closed %d streams", n)
			}
			roots, err := e.ListConversations(t.Context())
			if err != nil || len(roots) != 1 {
				t.Fatalf("roots: %v, %v", roots, err)
			}
			nodes, err := e.GetSubtree(t.Context(), roots[0].ID)
			if err != nil || len(nodes) != 1 {
				t.Fatalf("unexpected saved reply: %v, %v", nodes, err)
			}
		})
	}
}

func TestContinuationFailurePreservesOnlyLastSavedNode(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		more [][]core.RelayStreamEvent
	}{
		{"open", nil},
		{"bare close", [][]core.RelayStreamEvent{{}}},
		{"error", [][]core.RelayStreamEvent{{{Type: "error", Error: "interrupted"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := []core.RelayStreamEvent{{Type: "content", Content: "part"}, {Type: "done", StopReason: "max_tokens"}}
			p := &scriptedProvider{replies: append([][]core.RelayStreamEvent{first}, tc.more...)}
			e, got := startScript(t, p)
			if len(got) != 2 || got[1].Type != EventError || got[1].Error == "" || got[1].NodeID == "" {
				t.Fatalf("expected delta then error with recovery ID, got %+v", got)
			}
			node, err := e.ResolveNode(t.Context(), got[1].NodeID)
			if err != nil || node.Content != "part" || node.StopReason != "max_tokens" {
				t.Fatalf("saved node = %+v, %v", node, err)
			}
			if n := p.closed.Load(); int(n) != len(p.replies) {
				t.Errorf("closed %d streams", n)
			}
		})
	}
}

func TestFollowUpUsesLastCumulativeAnswer(t *testing.T) {
	t.Parallel()
	p := &scriptedProvider{replies: [][]core.RelayStreamEvent{
		{{Type: "content", Content: "hello "}, {Type: "done", StopReason: "max_tokens"}},
		{{Type: "content", Content: "world"}, {Type: "usage", Usage: &core.RelayUsage{PromptTokens: 4, CompletionTokens: 3}}, {Type: "done", StopReason: "end_turn"}},
		{{Type: "content", Content: "yes"}, {Type: "done"}},
	}}
	e, got := startScript(t, p)
	if len(got) != 3 || got[2].Type != EventDone {
		t.Fatalf("first turn: %+v", got)
	}
	id := got[2].NodeID
	node, err := e.ResolveNode(t.Context(), id)
	if err != nil || node.Content != "hello world" || node.TokensIn != 4 || node.TokensOut != 3 {
		t.Errorf("final node = %+v, %v", node, err)
	}
	next, err := e.PromptFrom(t.Context(), id, "again", PromptOpts{})
	if err != nil {
		t.Fatal(err)
	}
	got = readEvents(t, next)
	if len(got) != 2 || got[1].Type != EventDone || len(p.prompts) != 3 {
		t.Fatalf("follow-up: %+v", got)
	}
	followUp, err := e.ResolveNode(t.Context(), got[1].NodeID)
	if err != nil || followUp.Model != "demo" {
		t.Errorf("follow-up did not retain model: %+v, %v", followUp, err)
	}
	messages := p.prompts[2]
	if len(messages) != 3 || messages[1].Role != "assistant" || messages[1].Content != "hello world" || messages[2].Content != "again" {
		t.Errorf("follow-up prompt = %+v", messages)
	}
	if n := p.closed.Load(); n != 3 {
		t.Errorf("closed %d streams", n)
	}
}

func TestMissingUsageCannotContinueForever(t *testing.T) {
	t.Parallel()
	p := &scriptedProvider{}
	for range defaultGroupBudgetMultiplier + 1 {
		p.replies = append(p.replies, []core.RelayStreamEvent{{Type: "content", Content: "x"}, {Type: "done", StopReason: "max_tokens"}})
	}
	e, got := startScript(t, p)
	if len(p.prompts) != defaultGroupBudgetMultiplier || len(got) == 0 || got[len(got)-1].Type != EventDone {
		t.Fatalf("unexpected continuation: %+v, %d calls", got, len(p.prompts))
	}
	node, err := e.ResolveNode(t.Context(), got[len(got)-1].NodeID)
	if err != nil || node.Content != strings.Repeat("x", defaultGroupBudgetMultiplier) || node.TokensOut != 0 {
		t.Fatalf("saved node: %+v, %v", node, err)
	}
}

func TestCancelUnresponsiveStream(t *testing.T) {
	t.Parallel()
	p := &scriptedProvider{replies: [][]core.RelayStreamEvent{nil}}
	e := testEngine(t)
	e.provider = p
	ctx, cancel := context.WithCancel(t.Context())
	events, err := e.Prompt(ctx, "hi", PromptOpts{})
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	got := readEvents(t, events)
	if len(got) != 1 || got[0].Type != EventError || got[0].Error == "" {
		t.Errorf("expected cancellation error, got %+v", got)
	}
	if n := p.closed.Load(); n != 1 {
		t.Errorf("closed %d streams", n)
	}
}

func TestNonFatalWarningKeepsDoneAndUsage(t *testing.T) {
	t.Parallel()
	p := &scriptedProvider{replies: [][]core.RelayStreamEvent{{
		{Type: "usage", Usage: &core.RelayUsage{PromptTokens: 9}},
		{Type: "error", Warning: "empty response", Error: "empty response"},
		{Type: "done", StopReason: "end_turn", Usage: &core.RelayUsage{CompletionTokens: 1}},
	}}}
	e, got := startScript(t, p)
	if len(got) != 2 || got[0].Type != EventWarning || got[0].Content != "empty response" || got[1].Type != EventDone {
		t.Fatalf("expected warning then success, got %+v", got)
	}
	node, err := e.ResolveNode(t.Context(), got[1].NodeID)
	if err != nil || node.TokensIn != 9 || node.TokensOut != 1 {
		t.Fatalf("persisted usage: %+v, %v", node, err)
	}
}

type invalidStreamProvider struct {
	mockStreamProvider
	result *core.StreamResult
}

func (p *invalidStreamProvider) StreamChat(context.Context, []core.RelayMessage, core.ChatOptions) (*core.StreamResult, error) {
	return p.result, nil
}

func TestInvalidStreamFailsBeforeStartingReader(t *testing.T) {
	t.Parallel()
	var closed atomic.Int32
	for _, sr := range []*core.StreamResult{nil, llm.NewStreamResult(nil, "", func() { closed.Add(1) })} {
		e := testEngine(t)
		e.provider = &invalidStreamProvider{result: sr}
		if _, err := e.Prompt(t.Context(), "hello", PromptOpts{}); err == nil {
			t.Fatal("expected an error for missing stream or channel")
		}
	}
	if n := closed.Load(); n != 1 {
		t.Errorf("closed %d streams, want 1", n)
	}
}
