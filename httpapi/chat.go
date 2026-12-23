package httpapi

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/GrayCodeAI/relay/engine"
)

type chatRequest struct {
	Model               string                `json:"model"`
	Messages            []openAIMessage       `json:"messages"`
	Stream              bool                  `json:"stream"`
	Temperature         *float64              `json:"temperature"`
	MaxTokens           *int                  `json:"max_tokens"`
	MaxCompletionTokens *int                  `json:"max_completion_tokens"`
	Tools               []openAITool          `json:"tools"`
	ToolChoice          json.RawMessage       `json:"tool_choice"` // string or object
	ParallelToolCalls   *bool                 `json:"parallel_tool_calls"`
	ResponseFormat      *openAIResponseFormat `json:"response_format"`
	Stop                json.RawMessage       `json:"stop"` // string or []string
	PresencePenalty     *float64              `json:"presence_penalty"`
	FrequencyPenalty    *float64              `json:"frequency_penalty"`
	TopP                *float64              `json:"top_p"`
	TopK                *int                  `json:"top_k"`
	Seed                *int                  `json:"seed"`
	ServiceTier         string                `json:"service_tier"`
	ReasoningEffort     string                `json:"reasoning_effort"`
	StreamOptions       *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	User string `json:"user"`

	// Decoded only to reject them: answering as if they had been honored
	// would be wrong.
	N            *int            `json:"n"`
	LogProbs     *bool           `json:"logprobs"`
	TopLogProbs  *int            `json:"top_logprobs"`
	Modalities   []string        `json:"modalities"`
	Functions    json.RawMessage `json:"functions"`
	FunctionCall json.RawMessage `json:"function_call"`
}

type openAIMessage struct {
	Role       string             `json:"role"`
	Content    json.RawMessage    `json:"content"` // string, parts or null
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
	ExtraContent json.RawMessage `json:"extra_content"`
}

// extraContent is the member of a tool call that holds Gemini's signature. It
// is no part of OpenAI's API. Gemini needs it back, so clients get it as well.
const extraContent = "extra_content"

type openAITool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type openAIResponseFormat struct {
	Type       string          `json:"type"`
	JSONSchema json.RawMessage `json:"json_schema"`
}

// absent reports a JSON value that was omitted or null.
func absent(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) == 0 || bytes.Equal(raw, []byte("null"))
}

// unsupportedParameter names the first parameter the gateway cannot honor.
func (r chatRequest) unsupportedParameter() string {
	switch {
	case r.N != nil && *r.N != 1:
		return "n"
	case r.LogProbs != nil && *r.LogProbs, r.TopLogProbs != nil && *r.TopLogProbs > 0:
		return "logprobs"
	case !absent(r.Functions):
		return "functions"
	case !absent(r.FunctionCall):
		return "function_call"
	}
	for _, modality := range r.Modalities {
		if modality != "text" {
			return "modalities"
		}
	}
	return ""
}

func toGenerateRequest(req chatRequest) (engine.GenerateRequest, error) {
	if strings.TrimSpace(req.Model) == "" {
		return engine.GenerateRequest{}, errors.New("model is required")
	}
	if len(req.Messages) == 0 {
		return engine.GenerateRequest{}, errors.New("messages must not be empty")
	}
	gr := engine.GenerateRequest{
		Preference:  engine.Preference{PreferredModelID: req.Model},
		Temperature: req.Temperature,
		Metadata:    engine.Metadata{UserID: req.User},
		Options: engine.GenerationOptions{
			TopP:             req.TopP,
			TopK:             req.TopK,
			PresencePenalty:  req.PresencePenalty,
			FrequencyPenalty: req.FrequencyPenalty,
			ReasoningEffort:  req.ReasoningEffort,
			ServiceTier:      req.ServiceTier,
			Seed:             req.Seed,
		},
	}
	// max_completion_tokens supersedes the deprecated max_tokens.
	if req.MaxCompletionTokens != nil {
		gr.Limits.MaxOutputTokens = *req.MaxCompletionTokens
	} else if req.MaxTokens != nil {
		gr.Limits.MaxOutputTokens = *req.MaxTokens
	}
	// It limits the whole answer, so the engine must not continue a cut-off one.
	gr.Limits.MaxTotalOutputTokens = gr.Limits.MaxOutputTokens
	var err error
	if gr.Options.ToolChoice, err = parseToolChoice(req.ToolChoice, req.ParallelToolCalls); err != nil {
		return engine.GenerateRequest{}, err
	}
	if gr.Options.StopSequences, err = parseStop(req.Stop); err != nil {
		return engine.GenerateRequest{}, err
	}
	if err := applyResponseFormat(&gr, req.ResponseFormat); err != nil {
		return engine.GenerateRequest{}, err
	}
	for _, tool := range req.Tools {
		if tool.Type != "" && tool.Type != "function" {
			return engine.GenerateRequest{}, fmt.Errorf("tool type %q is not supported", tool.Type)
		}
		if tool.Function.Name == "" {
			return engine.GenerateRequest{}, errors.New("every tool requires function.name")
		}
		var params map[string]any
		if !absent(tool.Function.Parameters) {
			if err := json.Unmarshal(tool.Function.Parameters, &params); err != nil {
				return engine.GenerateRequest{}, fmt.Errorf("parameters of tool %q: %w", tool.Function.Name, err)
			}
		}
		if params == nil {
			params = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		gr.Tools = append(gr.Tools, engine.Tool{
			Name: tool.Function.Name, Description: tool.Function.Description, Parameters: params,
		})
	}
	for i, m := range req.Messages {
		msg, err := toEngineMessage(m)
		if err != nil {
			return engine.GenerateRequest{}, fmt.Errorf("messages[%d]: %w", i, err)
		}
		gr.Messages = append(gr.Messages, msg)
	}
	return gr, nil
}

// parseToolChoice maps OpenAI's tool_choice and parallel_tool_calls onto the
// engine's vocabulary (auto, none, any, tool).
func parseToolChoice(raw json.RawMessage, parallel *bool) (*engine.ToolChoice, error) {
	serial := parallel != nil && !*parallel
	if absent(raw) {
		if serial {
			return &engine.ToolChoice{Type: "auto", DisableParallelToolUse: true}, nil
		}
		return nil, nil
	}
	choice := &engine.ToolChoice{DisableParallelToolUse: serial}
	var mode string
	if json.Unmarshal(raw, &mode) == nil {
		switch mode {
		case "auto", "none":
			choice.Type = mode
		case "required":
			choice.Type = "any"
		default:
			return nil, fmt.Errorf("tool_choice %q is not supported", mode)
		}
		return choice, nil
	}
	var named struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &named); err != nil {
		return nil, errors.New("tool_choice must be a string or an object")
	}
	if named.Type != "function" || named.Function.Name == "" {
		return nil, errors.New(`tool_choice must be {"type": "function", "function": {"name": ...}}`)
	}
	choice.Type, choice.Name = "tool", named.Function.Name
	return choice, nil
}

func parseStop(raw json.RawMessage) ([]string, error) {
	if absent(raw) {
		return nil, nil
	}
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return []string{one}, nil
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err != nil {
		return nil, errors.New("stop must be a string or an array of strings")
	}
	return many, nil
}

func applyResponseFormat(gr *engine.GenerateRequest, format *openAIResponseFormat) error {
	if format == nil {
		return nil
	}
	switch format.Type {
	case "", "text":
		return nil
	case "json_object":
		gr.Options.ResponseFormat = &engine.ResponseFormat{Type: "json_object"}
		return nil
	case "json_schema":
		var envelope struct {
			Name   string         `json:"name"`
			Schema map[string]any `json:"schema"`
		}
		if absent(format.JSONSchema) || json.Unmarshal(format.JSONSchema, &envelope) != nil ||
			envelope.Name == "" || envelope.Schema == nil {
			return errors.New("response_format json_schema requires a name and a schema")
		}
		gr.OutputSchema = string(format.JSONSchema)
		return nil
	default:
		return fmt.Errorf("response_format type %q is not supported", format.Type)
	}
}

func toEngineMessage(m openAIMessage) (engine.Message, error) {
	msg := engine.Message{Role: m.Role}
	if m.Role == "developer" {
		msg.Role = "system"
	}
	text, parts, err := parseContent(m.Content)
	if err != nil {
		return engine.Message{}, err
	}
	msg.Content, msg.ContentParts = text, parts
	if m.Role == "tool" {
		if m.ToolCallID == "" {
			return engine.Message{}, errors.New("a tool message requires tool_call_id")
		}
		for _, part := range parts {
			if part.Type != "text" {
				return engine.Message{}, fmt.Errorf("a tool message cannot contain %s parts", part.Type)
			}
			text += part.Text
		}
		// The engine's vocabulary has no tool role: a user turn carries results.
		return engine.Message{Role: "user", ToolResults: []engine.ToolResult{{ToolUseID: m.ToolCallID, Content: text}}}, nil
	}
	for _, call := range m.ToolCalls {
		args, err := parseArguments(call.Function.Arguments)
		if err != nil {
			return engine.Message{}, fmt.Errorf("arguments of tool call %q: %w", call.ID, err)
		}
		use := engine.ToolCall{ID: call.ID, Name: call.Function.Name, Arguments: args}
		if !absent(call.ExtraContent) {
			use.ProviderMetadata = map[string]json.RawMessage{extraContent: call.ExtraContent}
		}
		msg.ToolUse = append(msg.ToolUse, use)
	}
	return msg, nil
}

func parseContent(raw json.RawMessage) (string, []engine.ContentPart, error) {
	if absent(raw) {
		return "", nil, nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text, nil, nil
	}
	var in []struct {
		Type       string                 `json:"type"`
		Text       string                 `json:"text"`
		Refusal    string                 `json:"refusal"`
		ImageURL   *engine.ImageURLPart   `json:"image_url"`
		InputAudio *engine.InputAudioPart `json:"input_audio"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", nil, errors.New("content must be a string or an array of parts")
	}
	parts := make([]engine.ContentPart, 0, len(in))
	for _, p := range in {
		switch {
		case p.Type == "text":
			parts = append(parts, engine.ContentPart{Type: "text", Text: p.Text})
		case p.Type == "refusal":
			parts = append(parts, engine.ContentPart{Type: "text", Text: p.Refusal})
		case p.Type == "image_url" && p.ImageURL != nil:
			// Relay takes anything else for a path and reads the file, which is
			// meant for the program it is embedded in, not for remote clients.
			if url := p.ImageURL.URL; !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "data:") {
				return "", nil, errors.New("image_url.url must be an http, https or data URL")
			}
			parts = append(parts, engine.ContentPart{Type: "image_url", ImageURL: p.ImageURL})
		case p.Type == "input_audio" && p.InputAudio != nil:
			parts = append(parts, engine.ContentPart{Type: "input_audio", InputAudio: p.InputAudio})
		default:
			return "", nil, fmt.Errorf("content part type %q is not supported", p.Type)
		}
	}
	return "", parts, nil
}

// parseArguments reads tool-call arguments, which OpenAI sends as a string
// holding a JSON document. A bare object is accepted as well.
func parseArguments(raw json.RawMessage) (map[string]any, error) {
	if absent(raw) {
		return map[string]any{}, nil
	}
	document := []byte(raw)
	var encoded string
	if json.Unmarshal(raw, &encoded) == nil {
		if strings.TrimSpace(encoded) == "" {
			return map[string]any{}, nil
		}
		document = []byte(encoded)
	}
	var args map[string]any
	if json.Unmarshal(document, &args) != nil || args == nil {
		return nil, errors.New("must be a JSON object")
	}
	return args, nil
}

// formatArguments renders tool-call arguments as OpenAI's JSON string.
func formatArguments(call engine.ToolCall) string {
	// Provider adapters keep arguments that were not a JSON object under
	// "_raw". The client gets what the model wrote and can judge it.
	if raw, ok := call.Arguments["_raw"].(string); ok && len(call.Arguments) == 1 {
		return raw
	}
	if len(call.Arguments) == 0 {
		return "{}"
	}
	raw, err := json.Marshal(call.Arguments)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	var req chatRequest
	if !s.readJSON(w, r, &req) {
		return
	}
	if param := req.unsupportedParameter(); param != "" {
		writeError(w, http.StatusBadRequest, unsupported(param))
		return
	}
	gr, err := toGenerateRequest(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, invalidRequest(err.Error()))
		return
	}
	if req.Stream {
		s.handleChatStream(w, r, gr, req.StreamOptions != nil && req.StreamOptions.IncludeUsage)
		return
	}
	resp, err := s.gen.Generate(r.Context(), gr)
	if err != nil {
		if r.Context().Err() == nil {
			writeEngineError(w, err)
		}
		return
	}
	setRouteHeaders(w.Header(), resp.Route)
	writeJSON(w, http.StatusOK, openAIResponseFrom(resp, req.Model))
}

type chatChoice struct {
	Index        int       `json:"index"`
	Message      oaMessage `json:"message"`
	FinishReason string    `json:"finish_reason"`
}

type oaMessage struct {
	Role string `json:"role"`
	// Content is null when the model only called tools.
	Content   *string             `json:"content"`
	ToolCalls []openAIToolCallOut `json:"tool_calls,omitempty"`
}

type openAIToolCallOut struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
	ExtraContent json.RawMessage `json:"extra_content,omitempty"`
}

type usageObject struct {
	PromptTokens     int            `json:"prompt_tokens"`
	CompletionTokens int            `json:"completion_tokens"`
	TotalTokens      int            `json:"total_tokens"`
	PromptDetails    map[string]int `json:"prompt_tokens_details,omitempty"`
	CompletionDetail map[string]int `json:"completion_tokens_details,omitempty"`
}

func usageFrom(u *engine.Usage) *usageObject {
	if u == nil {
		return nil
	}
	out := &usageObject{
		PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens,
		TotalTokens: max(u.TotalTokens, u.PromptTokens+u.CompletionTokens),
	}
	if u.CacheReadTokens > 0 {
		out.PromptDetails = map[string]int{"cached_tokens": u.CacheReadTokens}
	}
	if u.ThinkingTokens > 0 {
		out.CompletionDetail = map[string]int{"reasoning_tokens": u.ThinkingTokens}
	}
	return out
}

type chatCompletionResponse struct {
	ID      string       `json:"id"`
	Object  string       `json:"object"`
	Created int64        `json:"created"`
	Model   string       `json:"model"`
	Choices []chatChoice `json:"choices"`
	Usage   *usageObject `json:"usage,omitempty"`
}

func randomID(prefix string) string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

func openAIResponseFrom(resp *engine.GenerateResponse, requestedModel string) chatCompletionResponse {
	model := requestedModel
	if resp.Route != nil && resp.Route.Model != "" {
		model = resp.Route.Model
	}
	message := oaMessage{Role: "assistant"}
	if resp.Content != "" || len(resp.ToolCalls) == 0 {
		message.Content = &resp.Content
	}
	for _, call := range resp.ToolCalls {
		out := openAIToolCallOut{ID: call.ID, Type: "function", ExtraContent: call.ProviderMetadata[extraContent]}
		if out.ID == "" {
			out.ID = randomID("call_")
		}
		out.Function.Name = call.Name
		out.Function.Arguments = formatArguments(call)
		message.ToolCalls = append(message.ToolCalls, out)
	}
	return chatCompletionResponse{
		ID:      randomID("chatcmpl-"),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   model,
		Choices: []chatChoice{{Message: message, FinishReason: finishReason(resp.FinishReason, len(resp.ToolCalls) > 0)}},
		Usage:   usageFrom(resp.Usage),
	}
}

// finishReason maps the stop reasons of every provider family onto OpenAI's.
// Output that was cut short must never be reported as a normal stop.
func finishReason(reason string, calledTools bool) string {
	switch strings.ToLower(reason) {
	case "tool_calls", "tool_use", "function_call":
		return "tool_calls"
	case "length", "max_tokens", "model_context_window_exceeded",
		"repeat": // Relay stopped a model that was repeating itself.
		return "length"
	case "content_filter", "refusal", "safety", "recitation", "blocklist", "prohibited_content", "spii":
		return "content_filter"
	}
	if calledTools {
		// Gemini, among others, reports a plain stop after tool calls.
		return "tool_calls"
	}
	return "stop"
}

// setRouteHeaders names the provider and model that served the request.
func setRouteHeaders(header http.Header, route *engine.Route) {
	if route == nil {
		return
	}
	for name, value := range map[string]string{"X-Relay-Provider": route.Provider, "X-Relay-Model": route.Model} {
		if value != "" {
			header.Set(name, value)
		}
	}
	if route.Attempts > 0 {
		header.Set("X-Relay-Attempts", strconv.Itoa(route.Attempts))
	}
}
