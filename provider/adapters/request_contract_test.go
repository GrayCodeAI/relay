package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/GrayCodeAI/relay/provider/core"
)

// requestBodies sends one chat through every provider format and returns the
// body each of them put on the wire.
func requestBodies(t *testing.T, messages []core.RelayMessage, opts core.ChatOptions) map[string]string {
	t.Helper()
	opts.Model = "model"
	bodies := map[string]string{}
	for _, format := range []string{"openai", "azure", "gemini", "concentrate", "anthropic", "anthropic cached", "bedrock", "vertex"} {
		httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			bodies[format] = string(body)
			return jsonResponse(http.StatusBadRequest, map[string]any{}), err
		})}
		var client core.Provider
		opts := opts
		switch format {
		case "openai":
			c := NewOpenAIClient("key", "https://provider.test/v1", &OpenAICompat)
			c.SetHTTPClient(httpClient)
			client = c
		case "azure":
			c := NewAzureClient("key", "https://provider.test", "")
			c.SetHTTPClient(httpClient)
			client = c
		case "gemini":
			c := NewGeminiClient("key", "https://provider.test")
			c.httpClient = httpClient
			client = c
		case "concentrate":
			c := NewConcentrateResponsesClient("key", "https://provider.test/v1")
			c.SetHTTPClient(httpClient)
			client = c
		case "bedrock":
			c := NewBedrockClient("id", "secret", "", "us-east-1")
			c.SetHTTPClient(httpClient)
			client = c
		case "vertex":
			c := NewVertexClient("project", "us-east5", "token")
			c.SetHTTPClient(httpClient)
			client = c
		default:
			c := NewAnthropicClient("key", "https://provider.test")
			c.SetHTTPClient(httpClient)
			opts.EnableCaching = format == "anthropic cached"
			client = c
		}
		if _, err := client.Chat(context.Background(), messages, opts); err == nil {
			t.Fatalf("%s: the scripted HTTP 400 was reported as a success", format)
		}
		if bodies[format] == "" {
			t.Fatalf("%s: no request was sent", format)
		}
	}
	return bodies
}

func TestEveryFormatSendsTheSystemPrompt(t *testing.T) {
	question := []core.RelayMessage{{Role: "user", Content: "question"}}
	for format, body := range requestBodies(t, question, core.ChatOptions{System: "be careful"}) {
		if strings.Count(body, "be careful") != 1 || !strings.Contains(body, "question") {
			t.Errorf("%s did not send the system prompt: %s", format, body)
		}
	}
}

// Compaction summaries and injected context arrive as further system messages,
// and OpenAI clients may send one as content parts.
func TestEveryFormatKeepsEverySystemMessage(t *testing.T) {
	messages := []core.RelayMessage{
		{Role: "system", Content: "first rule"},
		{Role: "system", ContentParts: []core.ContentPart{{Type: "text", Text: "second rule"}}},
		{Role: "user", Content: "question"},
		{Role: "system", Content: "third rule"},
	}
	for format, body := range requestBodies(t, messages, core.ChatOptions{System: "from options"}) {
		for _, want := range []string{"from options", "first rule", "second rule", "third rule", "question"} {
			if strings.Count(body, want) != 1 {
				t.Errorf("%s did not send %q: %s", format, want, body)
			}
		}
	}
}

// A session resumed after an interrupted tool call has no result for it, and
// every provider refuses a call without one.
func TestEveryFormatAnswersAnInterruptedToolCall(t *testing.T) {
	messages := []core.RelayMessage{
		{Role: "assistant", ToolUse: []core.ToolCall{{ID: "call-1", Name: "list", Arguments: map[string]any{"dir": "."}}}},
		{Role: "user", Content: "go on"},
	}
	for format, body := range requestBodies(t, messages, core.ChatOptions{}) {
		if strings.Count(body, "Tool execution was interrupted") != 1 {
			t.Errorf("%s left the call without a result: %s", format, body)
		}
	}
}

// Hosts attach a picture a tool returned to the message that carries its
// result. OpenAI rejects anything between the results of one turn, so the
// picture has to follow the last of them.
func TestEveryFormatSendsPicturesReturnedByTools(t *testing.T) {
	messages := []core.RelayMessage{
		{Role: "user", Content: "question"},
		{Role: "assistant", ToolUse: []core.ToolCall{
			{ID: "call-1", Name: "screenshot", Arguments: map[string]any{"page": 1}},
			{ID: "call-2", Name: "list", Arguments: map[string]any{"dir": "."}},
		}},
		{Role: "user", ToolResults: []core.ToolResult{{ToolUseID: "call-1", Content: "first result"}}, Images: []string{"data:image/png;base64,UElDVFVSRQ=="}},
		{Role: "user", ToolResults: []core.ToolResult{{ToolUseID: "call-2", Content: "second result"}}},
	}
	for format, body := range requestBodies(t, messages, core.ChatOptions{}) {
		picture := strings.Index(body, "UElDVFVSRQ==")
		if picture < 0 {
			t.Errorf("%s dropped the picture: %s", format, body)
		} else if picture < strings.Index(body, "second result") {
			t.Errorf("%s put the picture between the results: %s", format, body)
		}
	}
}

// Prompt caching is an optimization. It must not change what is asked.
func TestAnthropicCachingKeepsEveryOption(t *testing.T) {
	temperature, topP, topK := 0.5, 0.9, 7
	bodies := requestBodies(t, []core.RelayMessage{{Role: "user", Content: "question"}}, core.ChatOptions{
		System: "be careful", MaxTokens: 100, Temperature: &temperature, TopP: &topP, TopK: &topK,
		StopSequences: []string{"END"}, OutputSchema: `{"type":"object","properties":{"answer":{"type":"string"}}}`,
		ServiceTier: "standard_only", MetadataUserID: "user-1",
		Tools: []core.RelayTool{{Name: "list", Parameters: map[string]any{"type": "object"}}}, ToolChoice: &core.ToolChoiceOption{Type: "any"},
	})
	var plain, cached map[string]any
	if err := errors.Join(json.Unmarshal([]byte(bodies["anthropic"]), &plain), json.Unmarshal([]byte(bodies["anthropic cached"]), &cached)); err != nil {
		t.Fatal(err)
	}
	for key, want := range plain {
		got, ok := cached[key]
		if !ok {
			t.Errorf("caching drops %q = %v", key, want)
			continue
		}
		// Caching turns these into blocks with a cache_control field.
		if key != "system" && key != "messages" && key != "tools" && !reflect.DeepEqual(got, want) {
			t.Errorf("caching changes %q from %v to %v", key, want, got)
		}
	}
}
