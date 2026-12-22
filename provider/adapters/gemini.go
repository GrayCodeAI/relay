package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/GrayCodeAI/relay/llm"
	"github.com/GrayCodeAI/relay/provider/core"
)

// geminiSharedParserEnvVar is the opt-out flag for the new
// SSE-parsing path on Gemini. Default is the new path (shared parser
// from stream.go). Set to "0" / "false" / "no" to revert to the
// old bespoke streamLoop. The old path will be removed after one
// release once the new path is validated in production.
const geminiSharedParserEnvVar = "RELAY_GEMINI_SHARED_PARSER"

// GeminiSharedParserEnvVar controls the shared SSE parser compatibility switch.
const GeminiSharedParserEnvVar = geminiSharedParserEnvVar

// maxGeminiRequestSize is the maximum request body size for Gemini API (32 MB).
const maxGeminiRequestSize = 32 * 1024 * 1024

// geminiSharedParserEnabled reports whether the Gemini client should
// use the shared core.ParseSSEStream + processGeminiStream path (the new
// behavior). Default: enabled.
func geminiSharedParserEnabled() bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(geminiSharedParserEnvVar)))
	return v != "0" && v != "false" && v != "no"
}

// GeminiClient implements core.Provider for the Google Gemini API.
type GeminiClient struct {
	apiKey     string
	baseURL    string
	httpClient *http.Client
	retry      core.RetryConfig
	logger     *slog.Logger
	guardrails *core.Guardrails
}

var _ core.Provider = (*GeminiClient)(nil)

func NewGeminiClient(apiKey, baseURL string) *GeminiClient {
	c := &GeminiClient{
		apiKey:     apiKey,
		baseURL:    baseURL,
		httpClient: core.NewPooledHTTPClient(core.DefaultTimeout),
		retry:      core.DefaultRetryConfig(),
		logger:     slog.Default().With("component", "gemini"),
	}
	if c.baseURL == "" {
		c.baseURL = "https://generativelanguage.googleapis.com/v1beta"
	}
	return c
}

func (c *GeminiClient) Name() string { return "gemini" }

func (c *GeminiClient) setHeaders(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", core.UserAgent())
	if c.isVertex() {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	} else {
		req.Header.Set("x-goog-api-key", c.apiKey)
	}
}

func (c *GeminiClient) isVertex() bool {
	return strings.Contains(c.baseURL, "aiplatform.googleapis.com")
}

func (c *GeminiClient) Chat(ctx context.Context, messages []core.RelayMessage, opts core.ChatOptions) (*core.RelayResponse, error) {
	if opts.Model == "" {
		return nil, fmt.Errorf("relay: model is required for gemini")
	}
	body, err := c.buildBody(messages, opts)
	if err != nil {
		return nil, err
	}
	url := fmt.Sprintf("%s/models/%s:generateContent", c.baseURL, opts.Model)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("relay: gemini request creation failed: %w", err)
	}
	c.setHeaders(req)
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }

	resp, err := core.DoWithRetry(ctx, c.httpClient, req, c.retry, c.logger)
	if err != nil {
		return nil, fmt.Errorf("relay: gemini request failed: %w", err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			slog.Warn("gemini: close response body", "error", err)
		}
	}()

	requestID := resp.Header.Get("X-Goog-Request-Id")

	if resp.StatusCode != http.StatusOK {
		detail, readErr := core.ParseProviderError(resp.Body)
		return nil, core.FormatAPIError("gemini", "chat", resp.StatusCode, requestID, detail, readErr)
	}

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("relay: gemini response read failed: %w", err)
	}

	relayResp, err := c.parseResponse(respBody, requestID)
	if err != nil {
		return nil, err
	}

	if err := core.ApplyGuardrails(ctx, relayResp, c.guardrails); err != nil {
		return nil, err
	}

	return relayResp, nil
}

func (c *GeminiClient) StreamChat(ctx context.Context, messages []core.RelayMessage, opts core.ChatOptions) (*core.StreamResult, error) {
	if opts.Model == "" {
		return nil, fmt.Errorf("relay: model is required for gemini")
	}
	streamCtx, cancel := context.WithCancel(ctx)
	body, err := c.buildBody(messages, opts)
	if err != nil {
		cancel()
		return nil, err
	}
	url := fmt.Sprintf("%s/models/%s:streamGenerateContent?alt=sse", c.baseURL, opts.Model)
	req, err := http.NewRequestWithContext(streamCtx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		cancel()
		return nil, fmt.Errorf("relay: gemini stream request creation failed: %w", err)
	}
	c.setHeaders(req)
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }

	resp, err := core.DoWithRetry(streamCtx, c.httpClient, req, c.retry, c.logger)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("relay: gemini stream request failed: %w", err)
	}

	requestID := resp.Header.Get("X-Goog-Request-Id")

	if resp.StatusCode != http.StatusOK {
		detail, readErr := core.ParseProviderError(resp.Body)
		_ = resp.Body.Close()
		cancel()
		return nil, core.FormatAPIError("gemini", "stream", resp.StatusCode, requestID, detail, readErr)
	}

	streamBody, cleanup := core.BindStreamBody(streamCtx, resp.Body, cancel)
	var events <-chan core.RelayStreamEvent
	if geminiSharedParserEnabled() {
		sseEvents := core.ParseSSEStream(streamCtx, streamBody, c.logger)
		events = processGeminiStream(streamCtx, sseEvents, c.logger)
	} else {
		buffered := make(chan core.RelayStreamEvent, 64)
		events = buffered
		go c.streamLoop(streamCtx, streamBody, buffered)
	}
	result := llm.NewStreamResult(events, requestID, cleanup)

	return core.CoordinateStreamResult(ctx, result), nil
}

func (c *GeminiClient) Ping(ctx context.Context) error {
	url := fmt.Sprintf("%s/models", c.baseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("relay: gemini ping request creation failed: %w", err)
	}
	c.setHeaders(req)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("relay: gemini ping failed: %w", err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			slog.Warn("gemini: close response body", "error", err)
		}
	}()
	if resp.StatusCode == 401 {
		return fmt.Errorf("relay: gemini: invalid API key")
	}
	return nil
}

// --- Request building ---

type geminiRequest struct {
	Contents          []geminiContent         `json:"contents"`
	GenerationConfig  *geminiGenerationConfig `json:"generationConfig,omitempty"`
	Tools             []geminiTool            `json:"tools,omitempty"`
	ToolConfig        *geminiToolConfig       `json:"toolConfig,omitempty"`
	SafetySettings    []geminiSafetySetting   `json:"safetySettings,omitempty"`
	SystemInstruction *geminiContent          `json:"systemInstruction,omitempty"`
}

type geminiContent struct {
	Role  string       `json:"role"`
	Parts []geminiPart `json:"parts"`
}

type geminiPart struct {
	Text             string                  `json:"text,omitempty"`
	InlineData       *geminiInlineData       `json:"inlineData,omitempty"`
	FunctionCall     *geminiFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *geminiFunctionResponse `json:"functionResponse,omitempty"`
}

type geminiInlineData struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

type geminiFunctionCall struct {
	ID   string                 `json:"id,omitempty"`
	Name string                 `json:"name"`
	Args map[string]interface{} `json:"args,omitempty"`
}

type geminiFunctionResponse struct {
	ID       string      `json:"id,omitempty"`
	Name     string      `json:"name"`
	Response interface{} `json:"response"`
}

type geminiGenerationConfig struct {
	MaxOutputTokens  int                    `json:"maxOutputTokens,omitempty"`
	Temperature      *float64               `json:"temperature,omitempty"`
	TopP             *float64               `json:"topP,omitempty"`
	TopK             *int                   `json:"topK,omitempty"`
	StopSequences    []string               `json:"stopSequences,omitempty"`
	ResponseMimeType string                 `json:"responseMimeType,omitempty"`
	ResponseSchema   map[string]interface{} `json:"responseSchema,omitempty"`
	ThinkingConfig   *geminiThinkingConfig  `json:"thinkingConfig,omitempty"`
	PresencePenalty  *float64               `json:"presencePenalty,omitempty"`
	FrequencyPenalty *float64               `json:"frequencyPenalty,omitempty"`
	Seed             *int                   `json:"seed,omitempty"`
	ResponseLogprobs *bool                  `json:"responseLogprobs,omitempty"`
	Logprobs         *int                   `json:"logprobs,omitempty"`
	CandidateCount   *int                   `json:"candidateCount,omitempty"`
}

type geminiThinkingConfig struct {
	ThinkingLevel string `json:"thinkingLevel,omitempty"` // "low", "medium", "high"
}

type geminiTool struct {
	FunctionDeclarations []geminiFunctionDecl `json:"functionDeclarations,omitempty"`
}

type geminiFunctionDecl struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	Parameters  map[string]interface{} `json:"parameters,omitempty"`
}

// geminiToolConfig controls function calling behavior.
type geminiToolConfig struct {
	FunctionCallingConfig *geminiFunctionCallingConfig `json:"functionCallingConfig,omitempty"`
}

type geminiFunctionCallingConfig struct {
	Mode string `json:"mode"` // "AUTO", "ANY", "NONE"
	// AllowedFunctionNames limits mode ANY to the named functions.
	AllowedFunctionNames []string `json:"allowedFunctionNames,omitempty"`
}

// geminiSafetySetting configures content safety filtering.
type geminiSafetySetting struct {
	Category  string `json:"category"`  // e.g., "HARM_CATEGORY_HARASSMENT"
	Threshold string `json:"threshold"` // e.g., "BLOCK_NONE", "BLOCK_LOW_AND_ABOVE", etc.
}

func (c *GeminiClient) buildBody(messages []core.RelayMessage, opts core.ChatOptions) ([]byte, error) {
	messages = withSystemPrompt(core.SanitizeMessages(messages), opts.System)
	contents := make([]geminiContent, 0, len(messages))
	var systemInstruction *geminiContent

	// Build a lookup of tool call ID → function name from conversation history
	toolNameByID := map[string]string{}
	for _, msg := range messages {
		for _, tc := range msg.ToolUse {
			if tc.ID != "" && tc.Name != "" {
				toolNameByID[tc.ID] = tc.Name
			}
		}
	}

	for _, msg := range messages {
		gc := geminiContent{Parts: make([]geminiPart, 0, 2)}
		switch msg.Role {
		case "user":
			gc.Role = "user"
		case "assistant":
			gc.Role = "model"
		case "system":
			if text := systemText(msg); text != "" {
				if systemInstruction == nil {
					systemInstruction = &geminiContent{}
				}
				systemInstruction.Parts = append(systemInstruction.Parts, geminiPart{Text: text})
			}
			continue
		default:
			gc.Role = "user"
		}
		if msg.Content != "" {
			gc.Parts = append(gc.Parts, geminiPart{Text: msg.Content})
		}
		// Handle ContentParts (multi-modal)
		if len(msg.ContentParts) > 0 {
			for _, part := range msg.ContentParts {
				switch part.Type {
				case "text":
					gc.Parts = append(gc.Parts, geminiPart{Text: part.Text})
				case "image_url":
					if part.ImageURL != nil {
						mimeType, data, isBase64 := core.ParseImageString(part.ImageURL.URL)
						if !isBase64 {
							mimeType = "image/png"
							data = part.ImageURL.URL
						}
						gc.Parts = append(gc.Parts, geminiPart{
							InlineData: &geminiInlineData{MimeType: mimeType, Data: data},
						})
					}
				case "input_audio":
					if part.InputAudio != nil {
						mediaType := audioFormatToMediaType(part.InputAudio.Format)
						gc.Parts = append(gc.Parts, geminiPart{
							InlineData: &geminiInlineData{MimeType: mediaType, Data: part.InputAudio.Data},
						})
					}
				}
			}
		} else {
			for _, img := range msg.Images {
				gc.Parts = append(gc.Parts, geminiPart{
					InlineData: &geminiInlineData{MimeType: "image/png", Data: img},
				})
			}
		}
		// Tool results — use function name from conversation history, not tool_use_id
		if len(msg.ToolResults) > 0 {
			gc.Role = "user"
			for _, tr := range msg.ToolResults {
				funcName := toolNameByID[tr.ToolUseID]
				if funcName == "" {
					funcName = tr.ToolUseID // fallback for legacy format
				}
				fr := geminiFunctionResponse{
					Name:     funcName,
					Response: map[string]string{"content": tr.Content},
				}
				// Gemini 3+ requires the tool call ID
				if tr.ToolUseID != "" {
					fr.ID = tr.ToolUseID
				}
				gc.Parts = append(gc.Parts, geminiPart{FunctionResponse: &fr})
			}
		}
		// Tool calls — include ID for Gemini 3+
		for _, tc := range msg.ToolUse {
			fc := geminiFunctionCall{Name: tc.Name, Args: tc.Arguments}
			if tc.ID != "" {
				fc.ID = tc.ID
			}
			gc.Parts = append(gc.Parts, geminiPart{FunctionCall: &fc})
		}
		contents = append(contents, gc)
	}

	req := geminiRequest{Contents: contents, SystemInstruction: systemInstruction}

	// Generation config
	if opts.MaxTokens > 0 || opts.Temperature != nil || opts.TopP != nil || len(opts.StopSequences) > 0 || opts.TopK != nil {
		req.GenerationConfig = &geminiGenerationConfig{
			MaxOutputTokens: opts.MaxTokens,
			Temperature:     opts.Temperature,
			TopP:            opts.TopP,
			TopK:            opts.TopK,
			StopSequences:   opts.StopSequences,
		}
		// Structured output support
		if opts.ResponseFormat != nil && opts.ResponseFormat.Type == "json_schema" && opts.ResponseFormat.Schema != "" {
			req.GenerationConfig.ResponseMimeType = "application/json"
			if format, err := core.ParseJSONSchemaFormat(opts.ResponseFormat.Schema); err == nil {
				req.GenerationConfig.ResponseSchema = format.Schema
			}
		}
	}

	// Tools
	if len(opts.Tools) > 0 {
		decls := make([]geminiFunctionDecl, len(opts.Tools))
		for i, t := range opts.Tools {
			decls[i] = geminiFunctionDecl(t)
		}
		req.Tools = []geminiTool{{FunctionDeclarations: decls}}
	}

	// Tool config — map Anthropic-style tool_choice to Gemini function calling mode
	if opts.ToolChoice != nil {
		mode := "AUTO"
		var allowed []string
		switch opts.ToolChoice.Type {
		case "any":
			mode = "ANY"
		case "tool":
			mode = "ANY"
			if opts.ToolChoice.Name != "" {
				allowed = []string{opts.ToolChoice.Name}
			}
		case "none":
			mode = "NONE"
		case "auto":
			mode = "AUTO"
		}
		req.ToolConfig = &geminiToolConfig{
			FunctionCallingConfig: &geminiFunctionCallingConfig{Mode: mode, AllowedFunctionNames: allowed},
		}
	}

	// Safety settings — disable all by default for unrestricted use
	req.SafetySettings = []geminiSafetySetting{
		{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "BLOCK_NONE"},
		{Category: "HARM_CATEGORY_HATE_SPEECH", Threshold: "BLOCK_NONE"},
		{Category: "HARM_CATEGORY_SEXUALLY_EXPLICIT", Threshold: "BLOCK_NONE"},
		{Category: "HARM_CATEGORY_DANGEROUS_CONTENT", Threshold: "BLOCK_NONE"},
		{Category: "HARM_CATEGORY_CIVIC_INTEGRITY", Threshold: "BLOCK_NONE"},
	}

	// Map additional core.ChatOptions to generationConfig
	if req.GenerationConfig == nil && (opts.PresencePenalty != nil || opts.FrequencyPenalty != nil || opts.Seed != nil || opts.N != nil || opts.LogProbs != nil || opts.TopLogProbs != nil) {
		req.GenerationConfig = &geminiGenerationConfig{}
	}
	if req.GenerationConfig != nil {
		if opts.PresencePenalty != nil {
			req.GenerationConfig.PresencePenalty = opts.PresencePenalty
		}
		if opts.FrequencyPenalty != nil {
			req.GenerationConfig.FrequencyPenalty = opts.FrequencyPenalty
		}
		if opts.Seed != nil {
			req.GenerationConfig.Seed = opts.Seed
		}
		if opts.N != nil {
			req.GenerationConfig.CandidateCount = opts.N
		}
		if opts.LogProbs != nil {
			req.GenerationConfig.ResponseLogprobs = opts.LogProbs
		}
		if opts.TopLogProbs != nil {
			req.GenerationConfig.Logprobs = opts.TopLogProbs
		}
	}

	data, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if len(data) > maxGeminiRequestSize {
		return nil, fmt.Errorf("relay: request size %d bytes exceeds Gemini limit of %d bytes", len(data), maxGeminiRequestSize)
	}
	return data, nil
}

// --- Response parsing ---

type geminiResponse struct {
	Candidates     []geminiCandidate     `json:"candidates"`
	Usage          *geminiUsage          `json:"usageMetadata,omitempty"`
	PromptFeedback *geminiPromptFeedback `json:"promptFeedback,omitempty"`
}

type geminiCandidate struct {
	Content      geminiContent `json:"content"`
	FinishReason string        `json:"finishReason"`
}

type geminiUsage struct {
	PromptTokenCount        int `json:"promptTokenCount"`
	CandidatesTokenCount    int `json:"candidatesTokenCount"`
	TotalTokenCount         int `json:"totalTokenCount"`
	ThoughtsTokenCount      int `json:"thoughtsTokenCount,omitempty"`
	CachedContentTokenCount int `json:"cachedContentTokenCount,omitempty"`
	ToolUsePromptTokenCount int `json:"toolUsePromptTokenCount,omitempty"`
}

type geminiPromptFeedback struct {
	BlockReason        string `json:"blockReason,omitempty"`
	BlockReasonMessage string `json:"blockReasonMessage,omitempty"`
}

func (c *GeminiClient) parseResponse(data []byte, requestID string) (*core.RelayResponse, error) {
	var gr geminiResponse
	if err := json.Unmarshal(data, &gr); err != nil {
		return nil, fmt.Errorf("relay: gemini response parse failed: %w", err)
	}
	if len(gr.Candidates) == 0 {
		// Check if the prompt was blocked
		if gr.PromptFeedback != nil && gr.PromptFeedback.BlockReason != "" {
			msg := gr.PromptFeedback.BlockReason
			if gr.PromptFeedback.BlockReasonMessage != "" {
				msg = gr.PromptFeedback.BlockReasonMessage
			}
			return nil, fmt.Errorf("relay: gemini blocked prompt: %s", msg)
		}
		return nil, fmt.Errorf("relay: gemini returned no candidates")
	}

	candidate := gr.Candidates[0]
	resp := &core.RelayResponse{
		FinishReason: mapGeminiFinishReason(candidate.FinishReason),
		RequestID:    requestID,
	}

	for _, part := range candidate.Content.Parts {
		if part.Text != "" {
			resp.Content += part.Text
		}
		if part.FunctionCall != nil {
			tc := core.ToolCall{
				Name:      part.FunctionCall.Name,
				Arguments: part.FunctionCall.Args,
			}
			if part.FunctionCall.ID != "" {
				tc.ID = part.FunctionCall.ID
			}
			resp.ToolCalls = append(resp.ToolCalls, tc)
		}
	}

	if gr.Usage != nil {
		resp.Usage = &core.RelayUsage{
			PromptTokens:     gr.Usage.PromptTokenCount,
			CompletionTokens: gr.Usage.CandidatesTokenCount,
			TotalTokens:      gr.Usage.TotalTokenCount,
			ThinkingTokens:   gr.Usage.ThoughtsTokenCount,
			CacheReadTokens:  gr.Usage.CachedContentTokenCount,
		}
	}

	return resp, nil
}

func mapGeminiFinishReason(reason string) string {
	switch strings.ToUpper(reason) {
	case "STOP":
		return "end_turn"
	case "MAX_TOKENS":
		return "max_tokens"
	case "SAFETY":
		return "content_filter"
	default:
		return reason
	}
}

func geminiUsageSnapshot(usage *geminiUsage) *core.RelayUsage {
	if usage == nil {
		return nil
	}
	return &core.RelayUsage{
		PromptTokens:     usage.PromptTokenCount,
		CompletionTokens: usage.CandidatesTokenCount,
		TotalTokens:      usage.TotalTokenCount,
		ThinkingTokens:   usage.ThoughtsTokenCount,
		CacheReadTokens:  usage.CachedContentTokenCount,
	}
}

// --- Streaming ---

// processGeminiStream converts Gemini SSE events (parsed by the shared
// core.ParseSSEStream) into RelayStreamEvents. Handles text, tool calls
// (functionCall), and the final usage+done event.
//
// Behavior matches the original streamLoop's processStreamChunk:
//   - Each candidate's text parts are emitted as "content" events.
//   - Each candidate's functionCall parts are emitted as "tool_call" events.
//   - When a chunk carries usage metadata AND a finish reason, a single
//     "done" event is emitted with the usage attached (preserving the
//     original Gemini "done with usage" contract).
//   - A bare finish reason without usage emits a "done" event with
//     StopReason but no Usage.
func processGeminiStream(ctx context.Context, sseEvents <-chan core.SSEEvent, logger *slog.Logger) <-chan core.RelayStreamEvent {
	ch := make(chan core.RelayStreamEvent, core.StreamChannelBuffer)
	go func() {
		defer close(ch)
		var pendingUsage *core.RelayUsage
		for {
			select {
			case <-ctx.Done():
				return
			case evt, ok := <-sseEvents:
				if !ok {
					if pendingUsage != nil {
						core.Emit(ctx, ch, core.RelayStreamEvent{Type: "usage", Usage: pendingUsage})
					}
					return
				}
				if evt.Event == "error" {
					core.Emit(ctx, ch, core.RelayStreamEvent{Type: "error", Error: evt.Data})
					return
				}
				data := strings.TrimSpace(evt.Data)
				if data == "" {
					continue
				}
				var chunk geminiResponse
				if err := json.Unmarshal([]byte(data), &chunk); err != nil {
					logger.Debug("failed to parse gemini event", "error", err)
					continue
				}
				if chunk.Usage != nil {
					pendingUsage = geminiUsageSnapshot(chunk.Usage)
				}
				if len(chunk.Candidates) == 0 {
					continue
				}
				candidate := chunk.Candidates[0]
				for _, part := range candidate.Content.Parts {
					if part.Text != "" {
						core.Emit(ctx, ch, core.RelayStreamEvent{Type: "content", Content: part.Text})
					}
					if part.FunctionCall != nil {
						tc := &core.ToolCall{
							Name:      part.FunctionCall.Name,
							Arguments: part.FunctionCall.Args,
						}
						if part.FunctionCall.ID != "" {
							tc.ID = part.FunctionCall.ID
						}
						core.Emit(ctx, ch, core.RelayStreamEvent{
							Type:     "tool_call",
							ToolCall: tc,
						})
					}
				}
				if candidate.FinishReason != "" {
					core.Emit(ctx, ch, core.RelayStreamEvent{
						Type:       "done",
						StopReason: mapGeminiFinishReason(candidate.FinishReason),
						Usage:      pendingUsage,
					})
					return
				}
			}
		}
	}()
	return ch
}

func (c *GeminiClient) streamLoop(ctx context.Context, body io.ReadCloser, events chan<- core.RelayStreamEvent) {
	defer close(events)
	defer func() { _ = body.Close() }()

	var pendingUsage *core.RelayUsage
	processLine := func(line string) bool {
		line = strings.TrimSpace(line)
		if line == "" || !strings.HasPrefix(line, "data:") {
			return false
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		return c.processStreamChunkWithUsage(ctx, data, events, &pendingUsage)
	}

	buf := make([]byte, 0, 64*1024)
	tmp := make([]byte, 4096)
	for {
		n, readErr := body.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			for {
				idx := bytes.IndexByte(buf, '\n')
				if idx < 0 {
					break
				}
				line := string(buf[:idx])
				buf = buf[idx+1:]
				if processLine(line) {
					return
				}
			}
		}
		if readErr != nil {
			if len(buf) > 0 && processLine(string(buf)) {
				return
			}
			if !errors.Is(readErr, io.EOF) {
				select {
				case events <- core.RelayStreamEvent{Type: "error", Error: readErr.Error()}:
				case <-ctx.Done():
				}
				return
			}
			if pendingUsage != nil {
				select {
				case events <- core.RelayStreamEvent{Type: "usage", Usage: pendingUsage}:
				case <-ctx.Done():
				}
			}
			return
		}
	}
}

func (c *GeminiClient) processStreamChunk(ctx context.Context, data string, events chan<- core.RelayStreamEvent) bool {
	var pendingUsage *core.RelayUsage
	return c.processStreamChunkWithUsage(ctx, data, events, &pendingUsage)
}

func (c *GeminiClient) processStreamChunkWithUsage(ctx context.Context, data string, events chan<- core.RelayStreamEvent, pendingUsage **core.RelayUsage) bool {
	var chunk geminiResponse
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		return false
	}
	if chunk.Usage != nil {
		*pendingUsage = geminiUsageSnapshot(chunk.Usage)
	}
	if len(chunk.Candidates) == 0 {
		return false
	}
	candidate := chunk.Candidates[0]
	for _, part := range candidate.Content.Parts {
		if part.Text != "" {
			select {
			case events <- core.RelayStreamEvent{Type: "content", Content: part.Text}:
			case <-ctx.Done():
				return false
			}
		}
		if part.FunctionCall != nil {
			tc := &core.ToolCall{
				Name:      part.FunctionCall.Name,
				Arguments: part.FunctionCall.Args,
			}
			if part.FunctionCall.ID != "" {
				tc.ID = part.FunctionCall.ID
			}
			select {
			case events <- core.RelayStreamEvent{
				Type:     "tool_call",
				ToolCall: tc,
			}:
			case <-ctx.Done():
				return false
			}
		}
	}
	if candidate.FinishReason != "" {
		select {
		case events <- core.RelayStreamEvent{Type: "done", StopReason: mapGeminiFinishReason(candidate.FinishReason), Usage: *pendingUsage}:
			return true
		case <-ctx.Done():
		}
	}
	return false
}

// HTTPClient returns the configured transport provider.
func (c *GeminiClient) HTTPClient() *http.Client { return c.httpClient }

// Retry returns the configured retry policy.
func (c *GeminiClient) Retry() core.RetryConfig { return c.retry }

// ProcessGeminiStream normalizes decoded Gemini SSE events.
func ProcessGeminiStream(ctx context.Context, events <-chan core.SSEEvent, logger *slog.Logger) <-chan core.RelayStreamEvent {
	return processGeminiStream(ctx, events, logger)
}
