// Package httpapi exposes Relay's engine facade over HTTP so non-Go hosts
// (Python, TypeScript, any OpenAI-SDK client) can use Relay without
// embedding it. It is the only HTTP surface: engine stays the single
// provider-routing path, and this package only translates.
//
// Supported surface:
//
//	POST /v1/chat/completions  OpenAI-compatible; stream=true emits SSE
//	GET  /v1/models            catalog rows as OpenAI model objects
//	GET  /healthz              liveness
//	GET  /ready                engine can generate (catalog loadable)
//
// The handler never reads provider credentials: credentials live in the
// Engine's SecretStore (OS keyring / configured store), exactly as for Go
// hosts. Requests address models by the model id Relay resolves; use
// "model" in the request body. Unknown models are rejected by the engine.
package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/GrayCodeAI/relay/engine"
)

// Generator is the subset of engine.Engine this server needs. Declaring it
// here keeps httpapi testable with a fake and avoids importing engine
// internals — the server only ever talks to the host facade.
type Generator interface {
	Generate(ctx context.Context, req engine.GenerateRequest) (*engine.GenerateResponse, error)
	Stream(ctx context.Context, req engine.GenerateRequest) (engine.EventStreamer, error)
	ListModels(ctx context.Context, providerID string, refresh bool) ([]engine.Model, error)
	Embed(ctx context.Context, req engine.EmbeddingRequest) (*engine.EmbeddingResponse, error)
}

// Options configures a Server.
type Options struct {
	// APIKey, when non-empty, requires a bearer token (Authorization:
	// Bearer <key> or x-api-key header) on every /v1/* route. /healthz
	// and /ready stay open for load balancers. A non-empty APIKey must
	// not be used with a non-loopback listen address without TLS.
	APIKey string
}

// Server is an http.Handler wrapping a Relay Generator.
type Server struct {
	gen    Generator
	apiKey string
}

// New returns a Server backed by gen with no authentication. Prefer
// NewWithOptions for any network-exposed deployment.
func New(gen Generator) *Server { return &Server{gen: gen} }

// NewWithOptions returns a Server backed by gen with the given options.
func NewWithOptions(gen Generator, opts Options) *Server {
	return &Server{gen: gen, apiKey: opts.APIKey}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/healthz":
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	case r.Method == http.MethodGet && r.URL.Path == "/ready":
		s.handleReady(w, r)
	case strings.HasPrefix(r.URL.Path, "/v1/"):
		if !s.authorized(r) {
			writeError(w, http.StatusUnauthorized, "invalid_api_key", "missing or invalid API key")
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions":
			s.handleChat(w, r)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/embeddings":
			s.handleEmbeddings(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
			s.handleModels(w, r)
		default:
			writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"message": "not found", "type": "not_found"}})
		}
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"message": "not found", "type": "not_found"}})
	}
}

// authorized reports whether the request carries the configured API key.
// When no key is configured every request passes.
func (s *Server) authorized(r *http.Request) bool {
	if s.apiKey == "" {
		return true
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if token == "" {
		token = r.Header.Get("x-api-key")
	}
	// Constant-time comparison to avoid timing oracles on the key.
	return subtle.ConstantTimeCompare([]byte(token), []byte(s.apiKey)) == 1
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	_, err := s.gen.ListModels(ctx, "", false)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "relay_not_ready", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	models, err := s.gen.ListModels(ctx, r.URL.Query().Get("provider"), false)
	if err != nil {
		writeError(w, http.StatusBadGateway, "relay_error", err.Error())
		return
	}
	out := make([]modelObject, 0, len(models))
	for _, m := range models {
		out = append(out, modelObject{ID: m.ID, Object: "model", OwnedBy: m.ProviderID})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": out})
}

// --- request translation -------------------------------------------------

type chatRequest struct {
	Model            string                `json:"model"`
	Messages         []openAIMessage       `json:"messages"`
	Stream           bool                  `json:"stream"`
	Temperature      *float64              `json:"temperature"`
	MaxTokens        *int                  `json:"max_tokens"`
	Tools            []openAITool          `json:"tools"`
	ToolChoice       *openAIToolChoice     `json:"tool_choice"`
	ResponseFormat   *openAIResponseFormat `json:"response_format"`
	Stop             json.RawMessage       `json:"stop"`
	PresencePenalty  *float64              `json:"presence_penalty"`
	FrequencyPenalty *float64              `json:"frequency_penalty"`
	TopP             *float64              `json:"top_p"`
	TopK             *int                  `json:"top_k"`
	ReasoningEffort  string                `json:"reasoning_effort"`
	StreamOptions    *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	User string `json:"user"`
}

type openAIMessage struct {
	Role       string             `json:"role"`
	Content    json.RawMessage    `json:"content"`
	ToolCallID string             `json:"tool_call_id,omitempty"`
	Name       string             `json:"name,omitempty"`
	ToolCalls  []openAIToolCallIn `json:"tool_calls,omitempty"`
}

type openAIToolCallIn struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
}

type openAITool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type openAIToolChoice struct {
	Type     string `json:"type"`
	Function struct {
		Name string `json:"name"`
	} `json:"function"`
}

type openAIResponseFormat struct {
	Type       string          `json:"type"`
	JSONSchema json.RawMessage `json:"json_schema"`
}

type modelObject struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	OwnedBy string `json:"owned_by"`
}

func toGenerateRequest(req chatRequest) (engine.GenerateRequest, error) {
	if strings.TrimSpace(req.Model) == "" {
		return engine.GenerateRequest{}, errors.New("model is required")
	}
	if len(req.Messages) == 0 {
		return engine.GenerateRequest{}, errors.New("messages must not be empty")
	}
	gr := engine.GenerateRequest{
		Preference: engine.Preference{PreferredModelID: req.Model},
		Limits:     engine.Limits{MaxOutputTokens: 0},
		Options:    engine.GenerationOptions{},
	}
	if req.MaxTokens != nil {
		gr.Limits.MaxOutputTokens = *req.MaxTokens
	}
	gr.Temperature = req.Temperature
	if req.TopP != nil {
		gr.Options.TopP = req.TopP
	}
	if req.TopK != nil {
		gr.Options.TopK = req.TopK
	}
	gr.Options.PresencePenalty = req.PresencePenalty
	gr.Options.FrequencyPenalty = req.FrequencyPenalty
	if req.ReasoningEffort != "" {
		gr.Options.ReasoningEffort = req.ReasoningEffort
	}
	if req.ToolChoice != nil {
		choice := &engine.ToolChoice{Type: req.ToolChoice.Type}
		if req.ToolChoice.Type == "function" {
			choice.Name = req.ToolChoice.Function.Name
		}
		gr.Options.ToolChoice = choice
	}
	if req.ResponseFormat != nil && req.ResponseFormat.Type == "json_schema" {
		gr.OutputSchema = string(req.ResponseFormat.JSONSchema)
	}
	var stops []string
	switch {
	case len(req.Stop) > 0 && req.Stop[0] == '[':
		if err := json.Unmarshal(req.Stop, &stops); err != nil {
			return engine.GenerateRequest{}, fmt.Errorf("stop: %w", err)
		}
	case len(req.Stop) > 0 && req.Stop[0] == '"':
		var s string
		if err := json.Unmarshal(req.Stop, &s); err != nil {
			return engine.GenerateRequest{}, fmt.Errorf("stop: %w", err)
		}
		stops = []string{s}
	}
	if len(stops) > 0 {
		gr.Options.StopSequences = stops
	}
	for _, tm := range req.Tools {
		var params map[string]any
		if len(tm.Function.Parameters) > 0 {
			_ = json.Unmarshal(tm.Function.Parameters, &params)
		}
		gr.Tools = append(gr.Tools, engine.Tool{
			Name:        tm.Function.Name,
			Description: tm.Function.Description,
			Parameters:  params,
		})
	}
	msgs := make([]engine.Message, 0, len(req.Messages))
	for _, m := range req.Messages {
		msg := engine.Message{Role: m.Role}
		if len(m.Content) > 0 && m.Content[0] == '"' {
			var text string
			if err := json.Unmarshal(m.Content, &text); err != nil {
				return engine.GenerateRequest{}, fmt.Errorf("message content: %w", err)
			}
			msg.Content = text
		} else if len(m.Content) > 0 {
			var parts []struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				ImageURL *struct {
					URL string `json:"url"`
				} `json:"image_url"`
			}
			if err := json.Unmarshal(m.Content, &parts); err != nil {
				return engine.GenerateRequest{}, fmt.Errorf("message content: %w", err)
			}
			for _, p := range parts {
				switch p.Type {
				case "text":
					msg.ContentParts = append(msg.ContentParts, engine.ContentPart{Type: "text", Text: p.Text})
				case "image_url":
					if p.ImageURL != nil {
						msg.ContentParts = append(msg.ContentParts, engine.ContentPart{
							Type:     "image_url",
							ImageURL: &engine.ImageURLPart{URL: p.ImageURL.URL},
						})
					}
				}
			}
			if len(msg.ContentParts) == 0 {
				msg.Content = string(m.Content)
			}
		}
		if m.Role == "tool" {
			msg.ToolResults = []engine.ToolResult{{
				ToolUseID: m.ToolCallID,
				Content:   msg.Content,
				IsError:   false,
			}}
		}
		for _, tc := range m.ToolCalls {
			var args map[string]any
			if len(tc.Function.Arguments) > 0 {
				_ = json.Unmarshal(tc.Function.Arguments, &args)
			}
			msg.ToolUse = append(msg.ToolUse, engine.ToolCall{
				ID:        tc.ID,
				Name:      tc.Function.Name,
				Arguments: args,
			})
		}
		msgs = append(msgs, msg)
	}
	gr.Messages = msgs
	return gr, nil
}

// --- chat handling ------------------------------------------------------

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "could not read request body")
		return
	}
	var req chatRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON: "+err.Error())
		return
	}
	gr, err := toGenerateRequest(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if req.Stream {
		s.handleChatStream(w, r, gr)
		return
	}
	resp, err := s.gen.Generate(r.Context(), gr)
	if err != nil {
		writeError(w, http.StatusBadGateway, "relay_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, openAIResponseFrom(resp, req.Model, false))
}

type chatChoice struct {
	Index        int       `json:"index"`
	Message      oaMessage `json:"message"`
	FinishReason string    `json:"finish_reason"`
}

type oaMessage struct {
	Role      string              `json:"role"`
	Content   string              `json:"content,omitempty"`
	ToolCalls []openAIToolCallOut `json:"tool_calls,omitempty"`
}

type openAIToolCallOut struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type usageObject struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type chatCompletionResponse struct {
	ID      string       `json:"id"`
	Object  string       `json:"object"`
	Created int64        `json:"created"`
	Model   string       `json:"model"`
	Choices []chatChoice `json:"choices"`
	Usage   *usageObject `json:"usage,omitempty"`
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "chatcmpl-" + strconv.FormatInt(time.Now().UnixNano()%1000000000, 10) + "-" + fmt.Sprintf("%x", b)
}

func openAIResponseFrom(resp *engine.GenerateResponse, requestedModel string, _ bool) chatCompletionResponse {
	model := requestedModel
	if resp.Route != nil && resp.Route.Model != "" {
		model = resp.Route.Model
	}
	var usage *usageObject
	if resp.Usage != nil {
		usage = &usageObject{
			PromptTokens:     resp.Usage.PromptTokens,
			CompletionTokens: resp.Usage.CompletionTokens,
			TotalTokens:      resp.Usage.TotalTokens,
		}
	}
	ch := chatChoice{
		Index:        0,
		Message:      oaMessage{Role: "assistant", Content: resp.Content},
		FinishReason: mapFinishReason(resp.FinishReason),
	}
	for _, tc := range resp.ToolCalls {
		raw, _ := json.Marshal(tc.Arguments)
		var out openAIToolCallOut
		out.ID = tc.ID
		out.Type = "function"
		out.Function.Name = tc.Name
		out.Function.Arguments = string(raw)
		ch.Message.ToolCalls = append(ch.Message.ToolCalls, out)
	}
	return chatCompletionResponse{
		ID:      newID(),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   model,
		Choices: []chatChoice{ch},
		Usage:   usage,
	}
}

func mapFinishReason(r string) string {
	switch r {
	case "tool_calls":
		return "tool_calls"
	case "length":
		return "length"
	default:
		return "stop"
	}
}

func (s *Server) handleChatStream(w http.ResponseWriter, r *http.Request, gr engine.GenerateRequest) {
	stream, err := s.gen.Stream(r.Context(), gr)
	if err != nil {
		writeError(w, http.StatusBadGateway, "relay_error", err.Error())
		return
	}
	defer stream.Close()
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming_unsupported", "response does not support flushing")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	id := newID()
	model := gr.Preference.PreferredModelID
	created := time.Now().Unix()
	roleSent := false
	writeChunk := func(delta map[string]any, finish *string) {
		chunk := map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   model,
		}
		if delta != nil {
			chunk["choices"] = []any{map[string]any{"index": 0, "delta": delta, "finish_reason": nil}}
		} else {
			chunk["choices"] = []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": *finish}}
		}
		_, _ = fmt.Fprintf(w, "data: %s\n\n", mustJSON(chunk))
		flusher.Flush()
	}
	for stream.Next() {
		ev := stream.Event()
		if ev.Route != nil && ev.Route.Model != "" {
			model = ev.Route.Model
		}
		switch ev.Type {
		case engine.EventContentDelta:
			if !roleSent {
				writeChunk(map[string]any{"role": "assistant"}, nil)
				roleSent = true
			}
			writeChunk(map[string]any{"content": ev.Content}, nil)
		case engine.EventToolCallStart, engine.EventToolCallDone:
			if ev.ToolCall != nil && ev.ToolCall.Name != "" {
				if !roleSent {
					writeChunk(map[string]any{"role": "assistant"}, nil)
					roleSent = true
				}
				args, _ := json.Marshal(ev.ToolCall.Arguments)
				writeChunk(map[string]any{"tool_calls": []any{map[string]any{
					"index": 0,
					"id":    ev.ToolCall.ID,
					"type":  "function",
					"function": map[string]any{
						"name":      ev.ToolCall.Name,
						"arguments": string(args),
					},
				}}}, nil)
			}
		case engine.EventUsage:
			// Terminal usage chunk only when requested via include_usage;
			// the default path emits finish_reason on the final chunk.
		case engine.EventDone:
			finish := "stop"
			switch ev.StopReason {
			case "tool_calls":
				finish = "tool_calls"
			case "length":
				finish = "length"
			}
			writeChunk(nil, &finish)
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			flusher.Flush()
			return
		case engine.EventCancelled:
			writeChunk(nil, new("stop"))
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			flusher.Flush()
			return
		}
	}
	if err := stream.Err(); err != nil {
		writeChunk(nil, new("stop"))
		_, _ = fmt.Fprintf(w, "event: error\ndata: %s\n\n", mustJSON(map[string]any{"error": err.Error()}))
		flusher.Flush()
		return
	}
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte(`{"error":"marshal failed"}`)
	}
	return b
}

// --- embeddings -----------------------------------------------------------

type embeddingRequest struct {
	Model    string          `json:"model"`
	Input    json.RawMessage `json:"input"` // string or []string
	Encoding json.RawMessage `json:"encoding_format,omitempty"`
}

func (s *Server) handleEmbeddings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request", "embeddings requires POST")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "could not read request body")
		return
	}
	var req embeddingRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON: "+err.Error())
		return
	}
	inputs, err := parseEmbeddingInput(req.Input)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	resp, err := s.gen.Embed(r.Context(), engine.EmbeddingRequest{Model: req.Model, Input: inputs})
	if err != nil {
		writeError(w, http.StatusBadGateway, "relay_error", err.Error())
		return
	}
	data := make([]map[string]any, 0, len(resp.Embeddings))
	for i, vec := range resp.Embeddings {
		data = append(data, map[string]any{
			"object":    "embedding",
			"index":     i,
			"embedding": vec,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"model":  resp.Model,
		"data":   data,
		"usage":  embeddingUsageJSON(resp.Usage),
	})
}

// embeddingUsageJSON renders OpenAI-style token usage, tolerating a nil
// Usage (some providers do not report embedding tokens).
func embeddingUsageJSON(u *engine.Usage) map[string]any {
	if u == nil {
		return map[string]any{"prompt_tokens": 0, "total_tokens": 0}
	}
	return map[string]any{"prompt_tokens": u.PromptTokens, "total_tokens": u.TotalTokens}
}

func parseEmbeddingInput(raw json.RawMessage) ([]string, error) {
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		if single == "" {
			return nil, errors.New("input is required")
		}
		return []string{single}, nil
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err != nil || len(many) == 0 {
		return nil, errors.New("input must be a non-empty string or array of strings")
	}
	return many, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, typ, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"message": msg, "type": typ, "code": nil},
	})
}
