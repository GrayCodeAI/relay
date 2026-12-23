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
	client := func(name string) func(*http.Client) core.Provider {
		return func(h *http.Client) core.Provider { return adapterWith(name, h) }
	}
	openAI, azure, concentrate := client("openai"), client("azure"), client("concentrate")
	anthropic, bedrock, vertex := client("anthropic"), client("bedrock"), client("vertex")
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

// adapterWith is one of the adapters that make requests of their own.
func adapterWith(name string, h *http.Client) core.Provider {
	switch name {
	case "openai":
		c := NewOpenAIClient("key", "https://provider.test/v1", &OpenRouterCompat)
		c.SetHTTPClient(h)
		return c
	case "azure":
		c := NewAzureClient("key", "https://provider.test", "")
		c.SetHTTPClient(h)
		return c
	case "concentrate":
		c := NewConcentrateResponsesClient("key", "https://provider.test/v1")
		c.SetHTTPClient(h)
		return c
	case "anthropic":
		c := NewAnthropicClient("key", "https://provider.test")
		c.SetHTTPClient(h)
		return c
	case "bedrock":
		c := NewBedrockClient("id", "secret", "", "us-east-1")
		c.SetHTTPClient(h)
		return c
	case "vertex":
		c := NewVertexClient("project", "us-east5", "token")
		c.SetHTTPClient(h)
		return c
	case "gemini":
		c := NewGeminiClient("key", "https://provider.test")
		c.httpClient = h
		return c
	}
	panic(name)
}

var adapterNames = []string{"openai", "azure", "concentrate", "anthropic", "bedrock", "vertex", "gemini"}

// answers sends body to every request.
func answers(contentType, body string) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
}

func TestFailureInsteadOfAStream(t *testing.T) {
	for _, name := range adapterNames {
		for body, want := range map[string]string{
			`{"error":{"type":"overloaded_error","message":"upstream is gone"}}`: "upstream is gone",
			"\n {\"choices\":[],\"content\":[]}":                                 "in one piece",
			"<!DOCTYPE html><html>Log in</html>":                                 "web page",
		} {
			kind := "application/json"
			if strings.HasPrefix(body, "<") {
				kind = "text/html; charset=utf-8"
			}
			stream, err := adapterWith(name, answers(kind, body)).StreamChat(t.Context(), []core.RelayMessage{{Role: "user", Content: "go"}}, core.ChatOptions{Model: "model"})
			var failure *core.RelayError
			if !errors.As(err, &failure) || failure.StatusCode != http.StatusBadGateway || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %q gave %v, %v", name, body, stream, err)
			}
		}
	}
}

// Some servers name the wrong type.
func TestAStreamNeedsNoRightContentType(t *testing.T) {
	const body = "\n: hello\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	stream, err := adapterWith("openai", answers("application/json", body)).StreamChat(t.Context(), []core.RelayMessage{{Role: "user", Content: "go"}}, core.ChatOptions{Model: "model"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var text, last string
	for event := range stream.Events {
		text += event.Content
		last = event.Type
	}
	if text != "hi" || last != "done" {
		t.Errorf("read %q, then %q", text, last)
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
