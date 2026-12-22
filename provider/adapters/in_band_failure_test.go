package adapters

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/GrayCodeAI/relay/provider/core"
)

// Providers that fail after accepting a request report it with HTTP 200.
// OpenRouter: https://openrouter.ai/docs/api/reference/errors-and-debugging
// DeepSeek (finish reasons): https://api-docs.deepseek.com/api/create-chat-completion
func TestFailureInsideASuccessfulResponse(t *testing.T) {
	openAI := func(h *http.Client) core.Provider {
		c := NewOpenAIClient("key", "https://provider.test/v1", &OpenRouterCompat)
		c.SetHTTPClient(h)
		return c
	}
	azure := func(h *http.Client) core.Provider {
		c := NewAzureClient("key", "https://provider.test", "")
		c.SetHTTPClient(h)
		return c
	}
	concentrate := func(h *http.Client) core.Provider {
		c := NewConcentrateResponsesClient("key", "https://provider.test/v1")
		c.SetHTTPClient(h)
		return c
	}
	anthropic := func(h *http.Client) core.Provider {
		c := NewAnthropicClient("key", "https://provider.test")
		c.SetHTTPClient(h)
		return c
	}
	bedrock := func(h *http.Client) core.Provider {
		c := NewBedrockClient("id", "secret", "", "us-east-1")
		c.SetHTTPClient(h)
		return c
	}
	vertex := func(h *http.Client) core.Provider {
		c := NewVertexClient("project", "us-east5", "token")
		c.SetHTTPClient(h)
		return c
	}
	const overloaded = `{"type":"error","error":{"type":"overloaded_error","message":"upstream is gone"}}`
	for name, tc := range map[string]struct {
		client func(*http.Client) core.Provider
		body   string
		status int
	}{
		"openai error":          {openAI, `{"error":{"code":429,"message":"upstream is gone"}}`, 429},
		"openai error code":     {openAI, `{"error":{"code":"server_error","message":"upstream is gone"},"choices":[]}`, 502},
		"openai error text":     {openAI, `{"error":"upstream is gone"}`, 502},
		"openai choice":         {openAI, `{"choices":[{"message":{"content":"half an"},"finish_reason":"error","error":{"code":504,"message":"upstream is gone"}}]}`, 504},
		"openai finish reason":  {openAI, `{"choices":[{"message":{"content":"half an"},"finish_reason":"insufficient_system_resource"}]}`, 502},
		"openai generic reason": {openAI, `{"choices":[{"message":{"content":"half an"},"finish_reason":"error"}]}`, 502},
		"azure":                 {azure, `{"error":{"code":"InternalServerError","message":"upstream is gone"}}`, 502},
		"concentrate":           {concentrate, `{"status":"failed","error":{"code":"server_error","message":"upstream is gone"},"output":[]}`, 502},
		"anthropic":             {anthropic, overloaded, 502},
		"bedrock":               {bedrock, overloaded, 502},
		"vertex":                {vertex, overloaded, 502},
	} {
		t.Run(name, func(t *testing.T) {
			client := tc.client(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})})
			resp, err := client.Chat(context.Background(), []core.RelayMessage{{Role: "user", Content: "go"}}, core.ChatOptions{Model: "model"})
			var failure *core.RelayError
			if !errors.As(err, &failure) {
				t.Fatalf("the failure was returned as the answer %+v (error %v)", resp, err)
			}
			if failure.StatusCode != tc.status || !failure.IsRetriable() {
				t.Errorf("status = %d, want %d: %v", failure.StatusCode, tc.status, err)
			}
			if !strings.Contains(tc.body, "half an") && !strings.Contains(err.Error(), "upstream is gone") {
				t.Errorf("the provider's message is missing: %v", err)
			}
		})
	}
}

// An empty error field is no failure.
func TestEmptyErrorFieldIsNoFailure(t *testing.T) {
	for _, field := range []string{`null`, `""`, `{}`} {
		c := NewOpenAIClient("key", "https://provider.test/v1", &OpenRouterCompat)
		c.SetHTTPClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			body := `{"error":` + field + `,"choices":[{"message":{"content":"answer"},"finish_reason":"stop"}]}`
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
		})})
		resp, err := c.Chat(context.Background(), []core.RelayMessage{{Role: "user", Content: "go"}}, core.ChatOptions{Model: "model"})
		if err != nil || resp.Content != "answer" {
			t.Errorf("error field %s: answer = %+v, error = %v", field, resp, err)
		}
	}
}
