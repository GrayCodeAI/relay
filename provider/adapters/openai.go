package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"github.com/GrayCodeAI/relay/llm"
	"github.com/GrayCodeAI/relay/provider/core"
)

const (
	// maxOpenAIRequestSize is the maximum request body size for OpenAI API (32 MB).
	maxOpenAIRequestSize = 32 * 1024 * 1024
)

type OpenAIClient struct {
	apiKey             string
	baseURL            string
	providerName       string
	compat             *OpenAICompatConfig
	httpClient         *http.Client
	retry              core.RetryConfig
	logger             *slog.Logger
	defaultModel       string
	defaultMaxTokens   int
	defaultTemperature *float64
	guardrails         *core.Guardrails
	useMimoAuth        bool
}

// Compile-time check that OpenAIClient implements core.Provider.
var _ core.Provider = (*OpenAIClient)(nil)

// NewOpenAIClient creates a configured OpenAI/compatible provider.
func NewOpenAIClient(apiKey, baseURL string, compat *OpenAICompatConfig, opts ...core.ClientOption) *OpenAIClient {
	c := &OpenAIClient{
		apiKey:       apiKey,
		baseURL:      baseURL,
		providerName: "openai",
		compat:       compat,
		httpClient:   core.NewPooledHTTPClient(core.DefaultTimeout),
		retry:        core.DefaultRetryConfig(),
		logger:       slog.Default(),
	}
	if c.baseURL == "" {
		c.baseURL = "https://api.openai.com/v1"
	}
	if c.compat == nil {
		c.compat = &OpenAICompat
	}
	for _, opt := range opts {
		opt.Apply(c)
	}
	return c
}

// Name returns the provider name.
func (c *OpenAIClient) Name() string { return c.providerName }

func (c *OpenAIClient) setHeaders(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	if c.useMimoAuth {
		mimoAuthHeaders(req, c.apiKey)
	} else {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	req.Header.Set("User-Agent", core.UserAgent())
}

func (c *OpenAIClient) setBearerHeaders(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Del("api-key")
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("User-Agent", core.UserAgent())
}

// doRequestWithMimoAuthRetry runs the HTTP request; on 401 with MiMo api-key auth, retries once with Bearer.
func (c *OpenAIClient) doRequestWithMimoAuthRetry(ctx context.Context, client *http.Client, req *http.Request, body []byte) (*http.Response, error) {
	return doWithMimoAuthRetry(ctx, client, c.retry, c.logger, c.useMimoAuth, req, body, c.setBearerHeaders)
}

type (
	OpenAIRequest  = openaiRequest
	OpenAIResponse = openaiResponse
)

type openaiRequest struct {
	Model               string                   `json:"model"`
	Messages            []map[string]interface{} `json:"messages"`
	MaxTokens           *int                     `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int                     `json:"max_completion_tokens,omitempty"`
	Temperature         *float64                 `json:"temperature,omitempty"`
	TopP                *float64                 `json:"top_p,omitempty"`
	Stream              bool                     `json:"stream,omitempty"`
	StreamOptions       *streamOptions           `json:"stream_options,omitempty"`
	Tools               []map[string]interface{} `json:"tools,omitempty"`
	ToolChoice          interface{}              `json:"tool_choice,omitempty"`
	ParallelToolCalls   *bool                    `json:"parallel_tool_calls,omitempty"`
	ResponseFormat      interface{}              `json:"response_format,omitempty"`
	ReasoningEffort     string                   `json:"reasoning_effort,omitempty"`
	Thinking            map[string]interface{}   `json:"thinking,omitempty"`
	// Reasoning is OpenRouter's unified reasoning object (enabled / effort / max_tokens).
	// Docs: https://openrouter.ai/docs/guides/best-practices/reasoning-tokens
	Reasoning          map[string]interface{} `json:"reasoning,omitempty"`
	ChatTemplateKwargs map[string]interface{} `json:"chat_template_kwargs,omitempty"`
	EnableThinking     *bool                  `json:"enable_thinking,omitempty"` // Qwen/DashScope-style top-level flag
	Stop               interface{}            `json:"stop,omitempty"`
	ServiceTier        string                 `json:"service_tier,omitempty"`
	User               string                 `json:"user,omitempty"`
	PresencePenalty    *float64               `json:"presence_penalty,omitempty"`
	FrequencyPenalty   *float64               `json:"frequency_penalty,omitempty"`
	N                  *int                   `json:"n,omitempty"`
	LogProbs           *bool                  `json:"logprobs,omitempty"`
	TopLogProbs        *int                   `json:"top_logprobs,omitempty"`
	Seed               *int                   `json:"seed,omitempty"`
	Store              *bool                  `json:"store,omitempty"`
	Metadata           map[string]string      `json:"metadata,omitempty"`
	Modalities         []string               `json:"modalities,omitempty"`
	Audio              map[string]interface{} `json:"audio,omitempty"`
	Prediction         map[string]interface{} `json:"prediction,omitempty"`
	WebSearchOptions   map[string]interface{} `json:"web_search_options,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type openaiResponse struct {
	ID      string `json:"id"`
	Choices []struct {
		Message struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content,omitempty"`
			ToolCalls        []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls,omitempty"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		TotalTokens         int `json:"total_tokens"`
		PromptTokensDetails *struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details,omitempty"`
	} `json:"usage"`
}

// openaiReply is a response as received, with the errors a provider may report
// in it although it answered HTTP 200, the reasoning it used and what came with
// its tool calls.
type openaiReply struct {
	openaiResponse
	reported struct {
		Error   json.RawMessage `json:"error"`
		Choices []struct {
			Error   json.RawMessage `json:"error"`
			Message struct {
				ToolCalls []struct {
					ExtraContent json.RawMessage `json:"extra_content"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			CompletionTokensDetails struct {
				ReasoningTokens int `json:"reasoning_tokens"`
			} `json:"completion_tokens_details"`
		} `json:"usage"`
	}
}

func (r *openaiReply) UnmarshalJSON(data []byte) error {
	if err := json.Unmarshal(data, &r.openaiResponse); err != nil {
		return err
	}
	return json.Unmarshal(data, &r.reported)
}

// failure returns the error that the provider reports for the whole response,
// for its choice, or as a finish reason.
func (r openaiReply) failure(provider, requestID string) error {
	err := core.InBandError(provider, "chat", requestID, r.reported.Error)
	if err != nil || len(r.Choices) == 0 {
		return err
	}
	if err := core.InBandError(provider, "chat", requestID, r.reported.Choices[0].Error); err != nil {
		return err
	}
	if message := core.BrokenOff(r.Choices[0].FinishReason); message != "" {
		return core.FormatAPIError(provider, "chat", http.StatusBadGateway, requestID, core.ProviderErrorDetail{Message: message}, nil)
	}
	return nil
}

// toolCalls returns the calls of the first choice.
func (r openaiReply) toolCalls() []core.ToolCall {
	var calls []core.ToolCall
	for i, tc := range r.Choices[0].Message.ToolCalls {
		call := core.NewToolCall(tc.ID, tc.Function.Name, tc.Function.Arguments)
		core.KeepExtraContent(&call, r.reported.Choices[0].Message.ToolCalls[i].ExtraContent)
		calls = append(calls, call)
	}
	return calls
}

func (r openaiReply) usage() *core.RelayUsage {
	if r.Usage == nil {
		return nil
	}
	usage := &core.RelayUsage{
		PromptTokens:     r.Usage.PromptTokens,
		CompletionTokens: r.Usage.CompletionTokens,
		TotalTokens:      r.Usage.TotalTokens,
		ThinkingTokens:   r.reported.Usage.CompletionTokensDetails.ReasoningTokens,
	}
	if r.Usage.PromptTokensDetails != nil {
		usage.CacheReadTokens = r.Usage.PromptTokensDetails.CachedTokens
	}
	return usage
}

// callArguments returns the arguments of a call to replay. Providers accept
// only an object, and nil would be sent as null.
func callArguments(call core.ToolCall) map[string]interface{} {
	if call.Arguments == nil {
		return map[string]interface{}{}
	}
	return call.Arguments
}

// openAIToolChoice converts an Anthropic-style core.ToolChoiceOption to OpenAI wire format.
// Anthropic: {type: "auto"|"any"|"tool"|"none", name: "X"}
// OpenAI:    "auto" | "none" | "required" | {type: "function", function: {name: "X"}}
func openAIToolChoice(tc *core.ToolChoiceOption) interface{} {
	if tc == nil {
		return nil
	}
	switch tc.Type {
	case "auto":
		return "auto"
	case "none":
		return "none"
	case "any":
		return "required" // Anthropic "any" = OpenAI "required"
	case "tool":
		// Anthropic: {type: "tool", name: "X"}
		// OpenAI:    {type: "function", function: {name: "X"}}
		if tc.Name != "" {
			return map[string]interface{}{
				"type": "function",
				"function": map[string]interface{}{
					"name": tc.Name,
				},
			}
		}
		return "required"
	default:
		return tc.Type // pass through unknown values
	}
}

// withSystemPrompt returns messages led by the request's system prompt. An
// existing leading system message is extended, because some OpenAI-compatible
// servers accept only one.
func withSystemPrompt(messages []core.RelayMessage, system string) []core.RelayMessage {
	if system == "" {
		return messages
	}
	lead := core.RelayMessage{Role: "system", Content: system}
	if len(messages) > 0 && messages[0].Role == "system" {
		lead, messages = messages[0], messages[1:]
		if len(lead.ContentParts) > 0 {
			lead.ContentParts = append([]core.ContentPart{{Type: "text", Text: system}}, lead.ContentParts...)
		} else {
			lead.Content = system + "\n\n" + lead.Content
		}
	}
	return append([]core.RelayMessage{lead}, messages...)
}

// buildRequestBase builds an OpenAI-compatible request body.
// When compat is non-nil, MaxTokensField and SupportsUsageInStreaming overrides are applied.
// For providers with RequiresReasoningPassback set, the reasoning_content captured from
// a prior assistant turn (core.RelayMessage.Thinking) is forwarded back into assistant
// messages. DeepSeek requires this whenever that turn performed a tool call, otherwise
// it returns HTTP 400. For all other providers reasoning_content is not transmitted.
func buildRequestBase(messages []core.RelayMessage, opts core.ChatOptions, stream bool, compat *OpenAICompatConfig) openaiRequest {
	var msgs []map[string]interface{}
	for _, m := range withSystemPrompt(messages, opts.System) {
		if len(m.ToolResults) > 0 {
			for _, tr := range m.ToolResults {
				toolMsg := map[string]interface{}{
					"role":         "tool",
					"content":      tr.Content,
					"tool_call_id": tr.ToolUseID,
				}
				msgs = append(msgs, toolMsg)
			}
			continue
		}
		msg := map[string]interface{}{"role": m.Role, "content": m.Content}
		// Forward the prior assistant turn's reasoning_content back to providers
		// that require it (DeepSeek tool-call round-trips), as an assistant field.
		if compat != nil && compat.RequiresReasoningPassback &&
			m.Role == "assistant" && m.Thinking != "" {
			msg["reasoning_content"] = m.Thinking
		}
		// Handle ContentParts (multi-modal): takes precedence over Content/Images
		if len(m.ContentParts) > 0 {
			content := make([]map[string]interface{}, 0, len(m.ContentParts))
			for _, part := range m.ContentParts {
				switch part.Type {
				case "text":
					content = append(content, map[string]interface{}{"type": "text", "text": part.Text})
				case "image_url":
					if part.ImageURL != nil {
						urlVal := part.ImageURL.URL
						detail := part.ImageURL.Detail
						entry := map[string]interface{}{
							"type":      "image_url",
							"image_url": map[string]interface{}{"url": urlVal},
						}
						if detail != "" {
							entry["image_url"].(map[string]interface{})["detail"] = detail //nolint:errcheck
						}
						content = append(content, entry)
					}
				case "input_audio":
					if part.InputAudio != nil {
						content = append(content, map[string]interface{}{
							"type": "input_audio",
							"input_audio": map[string]interface{}{
								"data":   part.InputAudio.Data,
								"format": part.InputAudio.Format,
							},
						})
					}
				}
			}
			msg["content"] = content
		} else if len(m.Images) > 0 {
			// Legacy Images field: build multi-part content array
			content := make([]map[string]interface{}, 0, 1+len(m.Images))
			if m.Content != "" {
				content = append(content, map[string]interface{}{"type": "text", "text": m.Content})
			}
			for _, img := range m.Images {
				content = append(content, map[string]interface{}{
					"type":      "image_url",
					"image_url": map[string]interface{}{"url": core.OpenAIImageURL(img)},
				})
			}
			msg["content"] = content
		}
		if len(m.ToolUse) > 0 {
			toolCalls := make([]map[string]interface{}, len(m.ToolUse))
			for i, tc := range m.ToolUse {
				args, _ := json.Marshal(callArguments(tc))
				toolCalls[i] = map[string]interface{}{
					"id":   tc.ID,
					"type": "function",
					"function": map[string]interface{}{
						"name":      tc.Name,
						"arguments": string(args),
					},
				}
				if extra := tc.ProviderMetadata[core.ExtraContentKey]; compat != nil && compat.RequiresExtraContentPassback && len(extra) > 0 {
					toolCalls[i][core.ExtraContentKey] = extra
				}
			}
			msg["tool_calls"] = toolCalls
		}
		msgs = append(msgs, msg)
	}
	// Kimi/Moonshot context-cache injection (MoonshotAI-Cookbook pattern):
	// prepend a {"role":"cache","content":<id>} message so the provider
	// attaches a previously created context cache to this request.
	// Guarded by SupportsCacheRole so other providers are never affected.
	if compat != nil && compat.SupportsCacheRole && opts.KimiContextCacheID != "" {
		cacheMsg := map[string]interface{}{
			"role":    "cache",
			"content": opts.KimiContextCacheID,
		}
		if opts.KimiCacheResetTTL {
			cacheMsg["reset_ttl"] = true
		}
		msgs = append([]map[string]interface{}{cacheMsg}, msgs...)
	}
	req := openaiRequest{Model: opts.Model, Messages: msgs, Temperature: opts.Temperature, Stream: stream}
	if len(opts.Tools) > 0 {
		tools := make([]map[string]interface{}, len(opts.Tools))
		for i, t := range opts.Tools {
			tools[i] = map[string]interface{}{
				"type": "function",
				"function": map[string]interface{}{
					"name":        t.Name,
					"description": t.Description,
					"parameters":  t.Parameters,
				},
			}
		}
		req.Tools = tools
	}
	// When OmitMaxTokens is set, leave max_tokens unset so the provider applies
	// its own default. Sending the 4096 default can trigger an
	// insufficient_user_quota hold for providers that pre-authorize the maximum
	// token cost (e.g. Agnes AI).
	if compat == nil || !compat.OmitMaxTokens {
		maxTok := opts.MaxTokens
		if maxTok == 0 {
			maxTok = 4096
		}
		if compat != nil && compat.MaxTokensField == "max_completion_tokens" {
			req.MaxCompletionTokens = &maxTok
		} else {
			req.MaxTokens = &maxTok
		}
	}
	if stream {
		if compat == nil || compat.SupportsUsageInStreaming {
			req.StreamOptions = &streamOptions{IncludeUsage: true}
		}
	}
	if opts.ResponseFormat != nil {
		rf := map[string]interface{}{"type": opts.ResponseFormat.Type}
		if opts.ResponseFormat.Schema != "" && opts.ResponseFormat.Type == "json_schema" {
			if format, err := core.ParseJSONSchemaFormat(opts.ResponseFormat.Schema); err == nil {
				rf["json_schema"] = format.OpenAI()
			}
		}
		req.ResponseFormat = rf
	}
	if compat != nil && compat.SupportsReasoningEffort && opts.ReasoningEffort != "" {
		req.ReasoningEffort = opts.ReasoningEffort
	}
	// Map core.ChatOptions fields that apply to all OpenAI-compatible providers
	if opts.TopP != nil {
		req.TopP = opts.TopP
	}
	if len(opts.StopSequences) > 0 {
		req.Stop = opts.StopSequences
	}
	if opts.ServiceTier != "" {
		req.ServiceTier = opts.ServiceTier
	}
	if opts.MetadataUserID != "" {
		req.User = opts.MetadataUserID
	}
	if opts.ToolChoice != nil {
		req.ToolChoice = openAIToolChoice(opts.ToolChoice)
		if opts.ToolChoice.DisableParallelToolUse && len(opts.Tools) > 0 {
			parallel := false
			req.ParallelToolCalls = &parallel
		}
	}
	if opts.PresencePenalty != nil {
		req.PresencePenalty = opts.PresencePenalty
	}
	if opts.FrequencyPenalty != nil {
		req.FrequencyPenalty = opts.FrequencyPenalty
	}
	if opts.WebSearchOptions != "" {
		var wso map[string]interface{}
		if json.Unmarshal([]byte(opts.WebSearchOptions), &wso) == nil {
			req.WebSearchOptions = wso
		}
	}
	if opts.Prediction != "" {
		var pred map[string]interface{}
		if json.Unmarshal([]byte(opts.Prediction), &pred) == nil {
			req.Prediction = pred
		}
	}
	if len(opts.Modalities) > 0 {
		req.Modalities = opts.Modalities
	}
	if opts.AudioConfig != "" {
		var audio map[string]interface{}
		if json.Unmarshal([]byte(opts.AudioConfig), &audio) == nil {
			req.Audio = audio
		}
	}
	if opts.N != nil {
		req.N = opts.N
	}
	if opts.LogProbs != nil {
		req.LogProbs = opts.LogProbs
	}
	if opts.TopLogProbs != nil {
		req.TopLogProbs = opts.TopLogProbs
	}
	if opts.Seed != nil {
		req.Seed = opts.Seed
	}
	if opts.Store != nil {
		req.Store = opts.Store
	}
	if len(opts.Metadata) > 0 {
		req.Metadata = opts.Metadata
	}
	if compat != nil {
		thinkingEnabled := opts.ThinkingEnabled
		if thinkingEnabled == nil {
			thinkingEnabled = opts.GLMThinkingEnabled // deprecated Z.AI-era alias
		}
		if thinkingEnabled == nil && compat.DefaultDisableThinking {
			disabled := false
			thinkingEnabled = &disabled
		}
		if thinkingEnabled != nil {
			switch compat.ThinkingFormat {
			case "zai", "longcat", "kimi", "deepseek", "xiaomi":
				// Official thinking={"type":"enabled"|"disabled"} shape used by
				// Z.AI, LongCat, Kimi (k2.5/k2.6), DeepSeek V4, and Xiaomi MiMo.
				thinkingType := "disabled"
				if *thinkingEnabled {
					thinkingType = "enabled"
				}
				req.Thinking = map[string]interface{}{"type": thinkingType}
			case "minimax":
				// MiniMax OpenAI docs: thinking.type is "disabled" | "adaptive"
				// (not "enabled"). Default when omitted is thinking on.
				thinkingType := "disabled"
				if *thinkingEnabled {
					thinkingType = "adaptive"
				}
				req.Thinking = map[string]interface{}{"type": thinkingType}
			case "agnes":
				// Agnes OpenAI docs: chat_template_kwargs.enable_thinking
				req.ChatTemplateKwargs = map[string]interface{}{"enable_thinking": *thinkingEnabled}
			case "qwen":
				// Qwen/DashScope OpenAI-compatible: top-level enable_thinking
				// (https://docs.qwencloud.com/developer-guides/text-generation/thinking).
				v := *thinkingEnabled
				req.EnableThinking = &v
			case "openrouter":
				// OpenRouter unified reasoning object. On/off is controlled with the
				// boolean "enabled" field; the docs warn NOT to send effort:"none"
				// to disable because models with mandatory reasoning reject it.
				// (https://openrouter.ai/docs/guides/best-practices/reasoning-tokens)
				req.Reasoning = map[string]interface{}{"enabled": *thinkingEnabled}
			}
		}
	}
	return req
}

func (c *OpenAIClient) buildRequest(messages []core.RelayMessage, opts core.ChatOptions, stream bool) openaiRequest {
	return buildRequestBase(messages, opts, stream, c.compat)
}

// buildOpenAIRequest constructs the http.Request (and returns the body
// bytes for the doRequestWithMimoAuthRetry path) for both Chat and
// StreamChat. The body itself is built by buildRequest/buildRequestBase
// above; this helper is just the request-construction dedup. If
// stream is true, the request gets the `Accept: text/event-stream`
// header.
func (c *OpenAIClient) buildOpenAIRequest(ctx context.Context, messages []core.RelayMessage, opts core.ChatOptions, stream bool) (*http.Request, []byte, error) {
	messages = core.SanitizeMessages(messages)
	if opts.Model == "" {
		return nil, nil, fmt.Errorf("relay: model is required for %s", c.providerName)
	}

	reqBody := c.buildRequest(messages, opts, stream)
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, nil, fmt.Errorf("relay: marshal openai request: %w", err)
	}
	if len(body) > maxOpenAIRequestSize {
		return nil, nil, fmt.Errorf("relay: request size %d bytes exceeds OpenAI limit of %d bytes", len(body), maxOpenAIRequestSize)
	}
	req, err := http.NewRequestWithContext(ctx, "POST", c.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, nil, fmt.Errorf("relay: failed to create request: %w", err)
	}
	c.setHeaders(req)
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	return req, body, nil
}

// Chat sends a non-streaming request.
func (c *OpenAIClient) Chat(ctx context.Context, messages []core.RelayMessage, opts core.ChatOptions) (*core.RelayResponse, error) {
	req, body, err := c.buildOpenAIRequest(ctx, messages, opts, false)
	if err != nil {
		return nil, err
	}

	c.logger.Debug("openai chat", "provider", c.providerName, "model", opts.Model, "base_url", c.baseURL)

	resp, err := c.doRequestWithMimoAuthRetry(ctx, c.httpClient, req, body)
	if err != nil {
		return nil, fmt.Errorf("relay: %s request failed: %w", c.providerName, err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			slog.Warn("openai: close response body", "error", err)
		}
	}()

	requestID := core.ExtractRequestID(resp.Header)

	if resp.StatusCode != 200 {
		detail, readErr := core.ParseProviderError(resp.Body)
		return nil, core.FormatAPIError(c.providerName, "chat", resp.StatusCode, requestID, detail, readErr)
	}

	var or openaiReply
	if err := json.NewDecoder(resp.Body).Decode(&or); err != nil {
		return nil, fmt.Errorf("relay: failed to decode %s response: %w", c.providerName, err)
	}
	if err := or.failure(c.providerName, requestID); err != nil {
		return nil, err
	}

	result := &core.RelayResponse{FinishReason: "unknown", RequestID: requestID}
	if len(or.Choices) > 0 {
		ch := or.Choices[0]
		result.Content = ch.Message.Content
		result.Thinking = ch.Message.ReasoningContent
		result.FinishReason = ch.FinishReason
		result.ToolCalls = or.toolCalls()
	}
	result.Usage = or.usage()

	if err := core.ApplyGuardrails(ctx, result, c.guardrails); err != nil {
		return nil, err
	}

	return result, nil
}

// StreamChat sends a streaming request.
func (c *OpenAIClient) StreamChat(ctx context.Context, messages []core.RelayMessage, opts core.ChatOptions) (*core.StreamResult, error) {
	streamCtx, cancel := context.WithCancel(ctx)
	req, body, err := c.buildOpenAIRequest(streamCtx, messages, opts, true)
	if err != nil {
		cancel()
		return nil, err
	}

	resp, err := c.doRequestWithMimoAuthRetry(streamCtx, core.StreamClient(c.httpClient), req, body)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("relay: %s stream request failed: %w", c.providerName, err)
	}

	requestID := core.ExtractRequestID(resp.Header)

	if resp.StatusCode != 200 {
		detail, readErr := core.ParseProviderError(resp.Body)
		_ = resp.Body.Close()
		cancel()
		return nil, core.FormatAPIError(c.providerName, "stream", resp.StatusCode, requestID, detail, readErr)
	}

	if err := core.CheckStream(c.providerName, requestID, resp); err != nil {
		cancel()
		return nil, err
	}

	streamBody, cleanup := core.BindStreamBody(streamCtx, resp.Body, cancel)
	sseEvents := core.ParseSSEStream(streamCtx, streamBody, c.logger)
	events := core.ProcessOpenAIStream(streamCtx, sseEvents, c.logger)
	result := llm.NewStreamResult(events, requestID, cleanup)

	return core.CoordinateStreamResult(ctx, result), nil
}

// Ping checks connectivity.
func (c *OpenAIClient) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, "GET", c.baseURL+"/models", nil)
	if err != nil {
		return fmt.Errorf("relay: %s ping failed: %w", c.providerName, err)
	}
	c.setHeaders(req)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("relay: %s ping failed: %w", c.providerName, err)
	}
	if c.useMimoAuth && resp.StatusCode == http.StatusUnauthorized {
		_ = resp.Body.Close()
		req2, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/models", nil)
		if err != nil {
			return fmt.Errorf("relay: %s ping failed: %w", c.providerName, err)
		}
		c.setBearerHeaders(req2)
		resp, err = c.httpClient.Do(req2)
		if err != nil {
			return fmt.Errorf("relay: %s ping failed: %w", c.providerName, err)
		}
	}
	_ = resp.Body.Close()
	if resp.StatusCode == 401 {
		return fmt.Errorf("relay: %s: invalid API key", c.providerName)
	}
	return nil
}

// BuildRequestBase creates the provider-neutral OpenAI-compatible wire body.
func BuildRequestBase(messages []core.RelayMessage, opts core.ChatOptions, stream bool, compat *OpenAICompatConfig) OpenAIRequest {
	return buildRequestBase(messages, opts, stream, compat)
}

// OpenAIToolChoice converts the public tool-choice contract to wire form.
func OpenAIToolChoice(tc *core.ToolChoiceOption) interface{} {
	return openAIToolChoice(tc)
}

// BuildOpenAIRequest constructs a complete OpenAI-compatible HTTP request.
func (c *OpenAIClient) BuildOpenAIRequest(ctx context.Context, messages []core.RelayMessage, opts core.ChatOptions, stream bool) (*http.Request, []byte, error) {
	return c.buildOpenAIRequest(ctx, messages, opts, stream)
}
