package adapters

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/GrayCodeAI/relay/provider/core"
)

// The Messages API counts cached input apart from input_tokens; RelayUsage
// promises the total. Streamed or not, every Anthropic client must agree.
func TestAnthropicUsageIncludesCachedInput(t *testing.T) {
	const (
		counts = `"input_tokens":50,"cache_read_input_tokens":9000,"cache_creation_input_tokens":400`
		reply  = `{"content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{` + counts + `,"output_tokens":20,"output_tokens_details":{"thinking_tokens":5}}}`
	)
	chunks := []string{
		`{"type":"message_start","message":{"usage":{` + counts + `,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":20,"output_tokens_details":{"thinking_tokens":5}}}`,
		`{"type":"message_stop"}`,
	}
	want := core.RelayUsage{PromptTokens: 9450, CompletionTokens: 20, TotalTokens: 9470, CacheCreationTokens: 400, CacheReadTokens: 9000, ThinkingTokens: 5}
	for name, client := range map[string]func(*http.Client) core.Provider{
		"anthropic": func(h *http.Client) core.Provider {
			c := NewAnthropicClient("key", "https://provider.test")
			c.SetHTTPClient(h)
			return c
		},
		"bedrock": func(h *http.Client) core.Provider {
			c := NewBedrockClient("id", "secret", "", "us-east-1")
			c.SetHTTPClient(h)
			return c
		},
		"vertex": func(h *http.Client) core.Provider {
			c := NewVertexClient("project", "us-east5", "token")
			c.SetHTTPClient(h)
			return c
		},
	} {
		t.Run(name, func(t *testing.T) {
			body := []byte(reply)
			provider := client(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body))}, nil
			})})
			question := []core.RelayMessage{{Role: "user", Content: "go"}}
			resp, err := provider.Chat(context.Background(), question, core.ChatOptions{Model: "model"})
			if err != nil {
				t.Fatal(err)
			}
			if *resp.Usage != want {
				t.Errorf("usage = %+v, want %+v", *resp.Usage, want)
			}

			body = nil
			for _, chunk := range chunks {
				if name == "bedrock" {
					body = append(body, buildEventStreamFrame(chunk)...)
				} else {
					body = append(body, "data: "+chunk+"\n\n"...)
				}
			}
			stream, err := provider.StreamChat(context.Background(), question, core.ChatOptions{Model: "model"})
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			var streamed *core.RelayUsage
			for ev := range stream.Events {
				streamed = core.MergeUsage(streamed, ev.Usage)
			}
			if streamed == nil || *streamed != want {
				t.Errorf("streamed usage = %+v, want %+v", streamed, want)
			}
		})
	}
}

// Cached input is part of PromptTokens, reasoning is part of CompletionTokens,
// and both are reported on their own, streamed or not.
func TestUsageIsCompleteInBothModes(t *testing.T) {
	const (
		openAIUsage = `"usage":{"prompt_tokens":9450,"completion_tokens":20,"total_tokens":9470,"prompt_tokens_details":{"cached_tokens":9000},"completion_tokens_details":{"reasoning_tokens":5}}`
		openAIReply = `{"choices":[{"message":{"content":"hi"},"finish_reason":"stop"}],` + openAIUsage + `}`
		openAISSE   = `data: {"choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}]}` + "\n\n" + `data: {"choices":[],` + openAIUsage + `}` + "\n\ndata: [DONE]\n\n"
		respUsage   = `"usage":{"input_tokens":9450,"output_tokens":20,"total_tokens":9470,"input_tokens_details":{"cached_tokens":9000},"output_tokens_details":{"reasoning_tokens":5}}`
		respReply   = `{"id":"r","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"hi"}]}],` + respUsage + `}`
		// Gemini counts thoughts apart from the candidates.
		geminiReply = `{"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":9450,"candidatesTokenCount":15,"thoughtsTokenCount":5,"totalTokenCount":9470,"cachedContentTokenCount":9000}}`
	)
	want := core.RelayUsage{PromptTokens: 9450, CompletionTokens: 20, TotalTokens: 9470, CacheReadTokens: 9000, ThinkingTokens: 5}
	for name, tc := range map[string]struct {
		client        func(*http.Client) core.Provider
		reply, stream string
	}{
		"openai": {func(h *http.Client) core.Provider {
			c := NewOpenAIClient("key", "https://provider.test/v1", &OpenAICompat)
			c.SetHTTPClient(h)
			return c
		}, openAIReply, openAISSE},
		"azure": {func(h *http.Client) core.Provider {
			c := NewAzureClient("key", "https://provider.test", "")
			c.SetHTTPClient(h)
			return c
		}, openAIReply, openAISSE},
		"concentrate": {func(h *http.Client) core.Provider {
			c := NewConcentrateResponsesClient("key", "https://provider.test/v1")
			c.SetHTTPClient(h)
			return c
		}, respReply, `data: {"type":"response.completed","response":` + respReply + "}\n\n"},
		"gemini": {func(h *http.Client) core.Provider {
			c := NewGeminiClient("key", "https://provider.test")
			c.httpClient = h
			return c
		}, geminiReply, "data: " + geminiReply + "\n\n"},
	} {
		t.Run(name, func(t *testing.T) {
			body := tc.reply
			client := tc.client(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})})
			question := []core.RelayMessage{{Role: "user", Content: "go"}}
			resp, err := client.Chat(context.Background(), question, core.ChatOptions{Model: "model"})
			if err != nil {
				t.Fatal(err)
			}
			if resp.Usage == nil || *resp.Usage != want {
				t.Errorf("usage = %+v, want %+v", resp.Usage, want)
			}
			body = tc.stream
			stream, err := client.StreamChat(context.Background(), question, core.ChatOptions{Model: "model"})
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			var streamed *core.RelayUsage
			for ev := range stream.Events {
				streamed = core.MergeUsage(streamed, ev.Usage)
			}
			if streamed == nil || *streamed != want {
				t.Errorf("streamed usage = %+v, want %+v", streamed, want)
			}
		})
	}
}
