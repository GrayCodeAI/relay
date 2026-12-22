package adapters

import (
	"context"
	"io"
	"net/http"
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
