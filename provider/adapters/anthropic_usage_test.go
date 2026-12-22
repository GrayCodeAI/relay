package adapters

import (
	"bytes"
	"context"
	"io"
	"net/http"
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
