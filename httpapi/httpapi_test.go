package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GrayCodeAI/relay/engine"
)

// fakeGen is a minimal engine.Generate/Stream/ListModels implementation that
// records the translated request so tests can assert OpenAI → Relay mapping
// without touching any provider.
type fakeGen struct {
	gotReq    engine.GenerateRequest
	chatResp  *engine.GenerateResponse
	stream    []engine.Event
	streamErr error
	chatErr   error
	models    []engine.Model
	embedReq  engine.EmbeddingRequest
	embedResp *engine.EmbeddingResponse
	embedErr  error
}

func (f *fakeGen) Generate(_ context.Context, req engine.GenerateRequest) (*engine.GenerateResponse, error) {
	f.gotReq = req
	return f.chatResp, f.chatErr
}

func (f *fakeGen) Stream(_ context.Context, req engine.GenerateRequest) (engine.EventStreamer, error) {
	f.gotReq = req
	return &fakeStream{events: f.stream, err: f.streamErr}, nil
}

func (f *fakeGen) ListModels(_ context.Context, _ string, _ bool) ([]engine.Model, error) {
	return f.models, nil
}

func (f *fakeGen) Embed(_ context.Context, req engine.EmbeddingRequest) (*engine.EmbeddingResponse, error) {
	f.embedReq = req
	if f.embedErr != nil {
		return nil, f.embedErr
	}
	if f.embedResp != nil {
		return f.embedResp, nil
	}
	return &engine.EmbeddingResponse{
		Model:      req.Model,
		Embeddings: [][]float32{{0.1, 0.2}, {0.3, 0.4}},
		Usage:      &engine.Usage{PromptTokens: 2, TotalTokens: 2},
	}, nil
}

type fakeStream struct {
	err    error
	events []engine.Event
	idx    int
}

func (s *fakeStream) Next() bool { s.idx++; return s.idx <= len(s.events) }
func (s *fakeStream) Event() engine.Event {
	if s.idx < 1 || s.idx > len(s.events) {
		return engine.Event{}
	}
	return s.events[s.idx-1]
}
func (s *fakeStream) Err() error   { return s.err }
func (s *fakeStream) Close() error { return nil }

func TestChatCompletionTranslatesAndResponds(t *testing.T) {
	f := &fakeGen{chatResp: &engine.GenerateResponse{
		Content:      "hello",
		FinishReason: "stop",
		Usage:        &engine.Usage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5},
		Route:        &engine.Route{Provider: "openai", Model: "gpt-x"},
	}}
	srv := httptest.NewServer(New(f))
	defer srv.Close()

	body := `{"model":"gpt-x","temperature":0.5,"max_tokens":42,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi"}]}`
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var out chatCompletionResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Model != "gpt-x" || len(out.Choices) != 1 || out.Choices[0].Message.Content == nil || *out.Choices[0].Message.Content != "hello" || out.Choices[0].FinishReason != "stop" {
		t.Fatalf("response = %+v", out)
	}
	if out.Usage == nil || out.Usage.TotalTokens != 5 {
		t.Fatalf("usage = %+v", out.Usage)
	}
	if len(f.gotReq.Messages) != 2 || f.gotReq.Messages[0].Role != "system" || f.gotReq.Messages[1].Content != "hi" {
		t.Fatalf("translated messages = %+v", f.gotReq.Messages)
	}
	if f.gotReq.Limits.MaxOutputTokens != 42 || f.gotReq.Temperature == nil || *f.gotReq.Temperature != 0.5 {
		t.Fatalf("translated limits/temp = %+v", f.gotReq.Limits)
	}
}

func TestChatCompletionToolCallsAndStructuredParts(t *testing.T) {
	f := &fakeGen{chatResp: &engine.GenerateResponse{Content: "", FinishReason: "tool_calls"}}
	srv := httptest.NewServer(New(f))
	defer srv.Close()

	body := `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"https://x/y.png"}}]},{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"search","arguments":"{\"q\":1}"}}]},{"role":"tool","tool_call_id":"c1","content":"result"}]}`
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if len(f.gotReq.Messages) != 3 {
		t.Fatalf("messages = %+v", f.gotReq.Messages)
	}
	if len(f.gotReq.Messages[0].ContentParts) != 2 {
		t.Fatalf("content parts = %+v", f.gotReq.Messages[0].ContentParts)
	}
	if len(f.gotReq.Messages[1].ToolUse) != 1 || f.gotReq.Messages[1].ToolUse[0].Name != "search" {
		t.Fatalf("tool_use = %+v", f.gotReq.Messages[1].ToolUse)
	}
	if len(f.gotReq.Messages[2].ToolResults) != 1 || f.gotReq.Messages[2].ToolResults[0].ToolUseID != "c1" || f.gotReq.Messages[2].ToolResults[0].Content != "result" {
		t.Fatalf("tool_results = %+v", f.gotReq.Messages[2].ToolResults)
	}
}

func TestChatCompletionRejectsBadRequests(t *testing.T) {
	f := &fakeGen{chatResp: &engine.GenerateResponse{}}
	srv := httptest.NewServer(New(f))
	defer srv.Close()
	for _, tc := range []string{
		`{"messages":[{"role":"user","content":"hi"}]}`, // no model
		`{"model":"m"}`, // no messages
		`not json`,
	} {
		resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(tc))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("body %s: status = %d, want 400", tc, resp.StatusCode)
		}
	}
}

func TestChatStreamEmitsSSE(t *testing.T) {
	f := &fakeGen{stream: []engine.Event{
		{Type: engine.EventRouteSelected, Route: &engine.Route{Provider: "openai", Model: "gpt-x"}},
		{Type: engine.EventContentDelta, Content: "he"},
		{Type: engine.EventContentDelta, Content: "llo"},
		{Type: engine.EventDone, StopReason: "stop"},
	}}
	srv := httptest.NewServer(New(f))
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"gpt-x","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type = %q", ct)
	}
	raw, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(raw), `"content":"he"`) || !strings.Contains(string(raw), `"content":"llo"`) || !strings.Contains(string(raw), "data: [DONE]") {
		t.Fatalf("sse body missing deltas/DONE:\n%s", raw)
	}
}

func TestModelsAndHealth(t *testing.T) {
	f := &fakeGen{models: []engine.Model{{ID: "gpt-x", ProviderID: "openai"}, {ID: "claude-y", ProviderID: "anthropic"}}}
	srv := httptest.NewServer(New(f))
	defer srv.Close()
	for _, path := range []string{"/healthz", "/ready"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d", path, resp.StatusCode)
		}
	}
	resp, err := http.Get(srv.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Object string `json:"object"`
		Data   []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Object != "list" || len(out.Data) != 2 || out.Data[0].ID != "gpt-x" || out.Data[0].OwnedBy != "openai" {
		t.Fatalf("models = %+v", out)
	}
	resp2, _ := http.Get(srv.URL + "/nope")
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown path status = %d, want 404", resp2.StatusCode)
	}
}

func TestToGenerateRequestToolsAndStop(t *testing.T) {
	gr, err := toGenerateRequest(chatRequest{
		Model:    "m",
		Messages: []openAIMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		Tools: []openAITool{{Function: struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		}{Name: "search", Description: "find", Parameters: json.RawMessage(`{"type":"object"}`)}}},
		Stop: json.RawMessage(`["END","STOP"]`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(gr.Tools) != 1 || gr.Tools[0].Name != "search" || gr.Tools[0].Parameters["type"] != "object" {
		t.Fatalf("tools = %+v", gr.Tools)
	}
	if len(gr.Options.StopSequences) != 2 || gr.Options.StopSequences[0] != "END" {
		t.Fatalf("stop sequences = %v", gr.Options.StopSequences)
	}
}

var _ = bytes.NewReader

func TestEmbeddingsTranslatesAndResponds(t *testing.T) {
	f := &fakeGen{}
	srv := httptest.NewServer(New(f))
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/v1/embeddings", "application/json", bytes.NewBufferString(`{"model":"embed-x","input":["hello","world"]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d: %s", resp.StatusCode, b)
	}
	var out struct {
		Object string `json:"object"`
		Model  string `json:"model"`
		Data   []struct {
			Object    string    `json:"object"`
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
		Usage struct {
			PromptTokens int `json:"prompt_tokens"`
			TotalTokens  int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Object != "list" || out.Model != "embed-x" || len(out.Data) != 2 || out.Data[1].Index != 1 {
		t.Fatalf("embeddings response = %+v", out)
	}
	if len(f.embedReq.Input) != 2 || f.embedReq.Model != "embed-x" {
		t.Fatalf("generator saw %+v", f.embedReq)
	}
}

func TestEmbeddingsAcceptsSingleStringInput(t *testing.T) {
	f := &fakeGen{}
	srv := httptest.NewServer(New(f))
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/v1/embeddings", "application/json", bytes.NewBufferString(`{"model":"embed-x","input":"solo"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if len(f.embedReq.Input) != 1 || f.embedReq.Input[0] != "solo" {
		t.Fatalf("input = %v", f.embedReq.Input)
	}
}

func TestEmbeddingsRejectsBadInput(t *testing.T) {
	f := &fakeGen{}
	srv := httptest.NewServer(New(f))
	defer srv.Close()
	for _, body := range []string{
		`{"model":"embed-x","input":[]}`,
		`{"model":"embed-x","input":""}`,
		`{"model":"embed-x"}`,
		`not json`,
	} {
		resp, err := http.Post(srv.URL+"/v1/embeddings", "application/json", bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("body %q: status = %d, want 400", body, resp.StatusCode)
		}
	}
}

func TestAPIKeyAuth(t *testing.T) {
	f := &fakeGen{chatResp: &engine.GenerateResponse{Content: "ok"}}
	srv := httptest.NewServer(NewWithOptions(f, Options{APIKey: "secret"}))
	defer srv.Close()

	// No key: 401 on /v1/*.
	resp, err := http.Get(srv.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no key: status = %d, want 401", resp.StatusCode)
	}
	// Wrong key: 401.
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong key: status = %d, want 401", resp.StatusCode)
	}
	// Bearer key: 200.
	req, _ = http.NewRequest(http.MethodGet, srv.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer secret")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bearer key: status = %d, want 200", resp.StatusCode)
	}
	// x-api-key header: 200.
	req, _ = http.NewRequest(http.MethodGet, srv.URL+"/v1/models", nil)
	req.Header.Set("x-api-key", "secret")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("x-api-key: status = %d, want 200", resp.StatusCode)
	}
	// Health stays open without a key.
	resp, err = http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz without key: status = %d", resp.StatusCode)
	}
	// No key configured: open.
	srv2 := httptest.NewServer(New(f))
	defer srv2.Close()
	resp, err = http.Get(srv2.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("no key configured: status = %d", resp.StatusCode)
	}
}
