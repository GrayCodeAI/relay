package adapters

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GrayCodeAI/relay/provider/core"
)

func TestNewGeminiOpenAIClient_OpenAI(t *testing.T) {
	t.Parallel()
	client := NewGeminiOpenAIClient("gemini-key", "https://generativelanguage.googleapis.com/v1beta/openai", &GeminiCompat)
	if client == nil || client.openAI == nil {
		t.Fatal("expected OpenAI client")
	}
	if client.Name() != "gemini" {
		t.Fatalf("Name = %q", client.Name())
	}
}

func TestGeminiOpenAIClient_ChatUsesOpenAIPath(t *testing.T) {
	t.Parallel()
	var path string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"id": "chat",
			"choices": []map[string]interface{}{
				{"message": map[string]string{"role": "assistant", "content": "ok"}, "finish_reason": "stop"},
			},
		})
	}))
	defer server.Close()

	client := NewGeminiOpenAIClient("key", server.URL, &GeminiCompat, core.WithRetry(core.NewRetryConfig(0, 0, 0)))
	resp, err := client.Chat(context.Background(), []core.RelayMessage{{Role: "user", Content: "hi"}}, core.ChatOptions{Model: "gemini-2.0-flash", MaxTokens: 16})
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Content != "ok" {
		t.Fatalf("resp = %+v", resp)
	}
	if !strings.Contains(path, "/chat/completions") {
		t.Fatalf("path = %q, want chat/completions", path)
	}
}

func TestGeminiOpenAIClient_Ping(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"data":[]}`)
	}))
	defer server.Close()
	client := NewGeminiOpenAIClient("key", server.URL, &GeminiCompat, core.WithTimeout(2*time.Second))
	if err := client.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// Gemini 3 signs its tool calls and refuses the next request with HTTP 400
// when a signature does not come back. No other provider knows the member.
func TestGeminiGetsItsThoughtSignaturesBack(t *testing.T) {
	const (
		signature = `{"google":{"thought_signature":"c2lnbmF0dXJl"}}`
		call      = `{"index":0,"id":"call-1","type":"function","function":{"name":"list","arguments":"{\"dir\":\".\"}"},"extra_content":` + signature + `}`
	)
	var body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		if strings.Contains(body, `"stream":true`) {
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[`+call+`]},"finish_reason":"tool_calls"}],"usage":{}}`+"\n\ndata: [DONE]\n\n")
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"tool_calls":[`+call+`]},"finish_reason":"tool_calls"}]}`)
	}))
	defer server.Close()
	client := NewGeminiOpenAIClient("key", server.URL, &GeminiCompat, core.WithRetry(core.NewRetryConfig(0, 0, 0)))
	question := core.RelayMessage{Role: "user", Content: "what is here?"}
	opts := core.ChatOptions{Model: "gemini-3-pro-preview"}

	resp, err := client.Chat(context.Background(), []core.RelayMessage{question}, opts)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := client.StreamChat(context.Background(), []core.RelayMessage{question}, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var streamed []core.ToolCall
	for ev := range stream.Events {
		if ev.ToolCall != nil {
			streamed = append(streamed, *ev.ToolCall)
		}
	}

	for name, calls := range map[string][]core.ToolCall{"complete": resp.ToolCalls, "streamed": streamed} {
		history := []core.RelayMessage{
			question,
			{Role: "assistant", ToolUse: calls},
			{Role: "user", ToolResults: []core.ToolResult{{ToolUseID: "call-1", Content: "README"}}},
		}
		if _, err := client.Chat(context.Background(), history, opts); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(body, `"extra_content":`+signature) {
			t.Errorf("%s: the signature did not come back: %s", name, body)
		}
		for format, other := range requestBodies(t, history, core.ChatOptions{}) {
			if strings.Contains(other, "c2lnbmF0dXJl") {
				t.Errorf("%s: %s was sent Gemini's signature: %s", name, format, other)
			}
		}
	}
}
