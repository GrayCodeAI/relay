package httpapi

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/credentials"
	"github.com/GrayCodeAI/relay/engine"
)

type sseEvent struct {
	name string
	data string
}

type streamChunk struct {
	Model   string `json:"model"`
	Choices []struct {
		Delta struct {
			Role      string `json:"role"`
			Content   string `json:"content"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *usageObject `json:"usage"`
}

func post(t *testing.T, h http.Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	return rec
}

func readSSE(t *testing.T, body io.Reader) []sseEvent {
	t.Helper()
	var out []sseEvent
	var cur sseEvent
	scanner := bufio.NewScanner(body)
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			cur.name = line[len("event: "):]
		case strings.HasPrefix(line, "data: "):
			cur.data = line[len("data: "):]
		case line == "" && cur != (sseEvent{}):
			out, cur = append(out, cur), sseEvent{}
		}
	}
	return out
}

// chunksOf decodes every chat chunk and reports whether [DONE] ended the
// stream.
func chunksOf(t *testing.T, events []sseEvent) (chunks []streamChunk, done bool) {
	t.Helper()
	for _, ev := range events {
		if ev.data == "[DONE]" {
			done = true
			continue
		}
		if ev.name == "error" {
			continue
		}
		var c streamChunk
		if err := json.Unmarshal([]byte(ev.data), &c); err != nil {
			t.Fatalf("chunk %q: %v", ev.data, err)
		}
		chunks = append(chunks, c)
	}
	return chunks, done
}

func streamBody(extra string) string {
	return `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]` + extra + `}`
}

func tool(id, name string, args map[string]any) *engine.ToolCall {
	return &engine.ToolCall{ID: id, Name: name, Arguments: args}
}

func assertFailedStream(t *testing.T, rec *httptest.ResponseRecorder, wantMessage string) {
	t.Helper()
	events := readSSE(t, rec.Body)
	if len(events) == 0 {
		t.Fatalf("no events; status = %d: %s", rec.Code, rec.Body)
	}
	chunks, done := chunksOf(t, events)
	if done {
		t.Error("a failed stream sent [DONE]")
	}
	for _, c := range chunks {
		for _, choice := range c.Choices {
			if choice.FinishReason != nil {
				t.Errorf("a failed stream sent finish_reason %q", *choice.FinishReason)
			}
		}
	}
	last := events[len(events)-1]
	var payload struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if last.name != "error" || json.Unmarshal([]byte(last.data), &payload) != nil {
		t.Fatalf("last event = %+v, want an error event", last)
	}
	if !strings.Contains(payload.Error.Message, wantMessage) || payload.Error.Type == "" {
		t.Fatalf("error = %+v", payload.Error)
	}
}

func TestStreamErrorAfterPartialOutputIsNotACompletion(t *testing.T) {
	f := &fakeGen{
		stream:    []engine.Event{{Type: engine.EventContentDelta, Content: "partial"}},
		streamErr: &engine.Error{Code: engine.ErrorProviderUnavailable, Message: "upstream reset"},
	}
	rec := post(t, New(f), "/v1/chat/completions", streamBody(""))
	assertFailedStream(t, rec, "upstream reset")
}

func TestStreamErrorBeforeOutputUsesTheHTTPStatus(t *testing.T) {
	f := &fakeGen{
		stream:    []engine.Event{{Type: engine.EventRouteSelected, Route: &engine.Route{Model: "m"}}},
		streamErr: &engine.Error{Code: engine.ErrorRateLimited, Message: "slow down"},
	}
	rec := post(t, New(f), "/v1/chat/completions", streamBody(""))
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "rate_limit_exceeded") {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
}

func TestStreamWithoutTerminalEventIsAnError(t *testing.T) {
	f := &fakeGen{stream: []engine.Event{{Type: engine.EventContentDelta, Content: "partial"}}}
	assertFailedStream(t, post(t, New(f), "/v1/chat/completions", streamBody("")), "before completion")
}

// An engine-side deadline ends the stream with a cancelled event while the
// client is still waiting. That is a failure, not a stop.
func TestStreamEngineTimeoutIsAnError(t *testing.T) {
	f := &fakeGen{
		stream: []engine.Event{
			{Type: engine.EventContentDelta, Content: "partial"}, {Type: engine.EventCancelled, Error: "deadline"},
		},
		streamErr: &engine.Error{Code: engine.ErrorCancelled, Message: "deadline", Cause: context.DeadlineExceeded},
	}
	assertFailedStream(t, post(t, New(f), "/v1/chat/completions", streamBody("")), "deadline")
}

func TestStreamToolCallsHaveStableIndexesAndNoDuplicates(t *testing.T) {
	f := &fakeGen{stream: []engine.Event{
		{Type: engine.EventToolCallStart, ToolCall: tool("a", "read", nil)},
		{Type: engine.EventToolCallStart, ToolCall: tool("b", "grep", nil)},
		{Type: engine.EventToolCallDelta, ToolCall: tool("b", "", nil), Content: `{"q":`},
		{Type: engine.EventToolCallDelta, ToolCall: tool("b", "", nil), Content: `1}`},
		{Type: engine.EventToolCallDone, ToolCall: tool("a", "read", map[string]any{"path": "x"})},
		{Type: engine.EventToolCallDone, ToolCall: tool("b", "grep", map[string]any{"q": 1})},
		{Type: engine.EventToolCallDone, ToolCall: tool("b", "grep", map[string]any{"q": 1})},
		// Gemini: parallel calls to one function without IDs or arguments.
		{Type: engine.EventToolCallDone, ToolCall: tool("", "now", nil)},
		{Type: engine.EventToolCallDone, ToolCall: tool("", "now", nil)},
		{Type: engine.EventDone, StopReason: "end_turn"},
	}}
	chunks, done := chunksOf(t, readSSE(t, post(t, New(f), "/v1/chat/completions", streamBody("")).Body))
	if !done {
		t.Fatal("no [DONE]")
	}
	type call struct{ id, name, args string }
	calls := map[int]*call{}
	var finish string
	for _, c := range chunks {
		for _, choice := range c.Choices {
			if choice.FinishReason != nil {
				finish = *choice.FinishReason
			}
			for _, d := range choice.Delta.ToolCalls {
				got := calls[d.Index]
				if got == nil {
					got = &call{id: d.ID, name: d.Function.Name}
					calls[d.Index] = got
				} else if d.ID != "" {
					t.Errorf("index %d announced twice", d.Index)
				}
				got.args += d.Function.Arguments
			}
		}
	}
	if len(calls) != 4 {
		t.Fatalf("calls = %d, want 4", len(calls))
	}
	if *calls[0] != (call{"a", "read", `{"path":"x"}`}) || *calls[1] != (call{"b", "grep", `{"q":1}`}) {
		t.Fatalf("calls = %+v %+v", calls[0], calls[1])
	}
	for _, i := range []int{2, 3} {
		if calls[i].name != "now" || calls[i].id == "" || calls[i].args != "{}" {
			t.Fatalf("call %d = %+v", i, calls[i])
		}
	}
	if calls[2].id == calls[3].id {
		t.Fatal("parallel calls share an ID")
	}
	if finish != "tool_calls" {
		t.Fatalf("finish_reason = %q", finish)
	}
}

func TestStreamUsageFollowsIncludeUsage(t *testing.T) {
	events := []engine.Event{
		{Type: engine.EventUsage, Usage: &engine.Usage{PromptTokens: 7, CacheReadTokens: 4}},
		{Type: engine.EventContentDelta, Content: "x"},
		{Type: engine.EventUsage, Usage: &engine.Usage{CompletionTokens: 3}},
		{Type: engine.EventDone, StopReason: "stop"},
	}
	rec := post(t, New(&fakeGen{stream: events}), "/v1/chat/completions", streamBody(`,"stream_options":{"include_usage":true}`))
	chunks, _ := chunksOf(t, readSSE(t, rec.Body))
	last := chunks[len(chunks)-1]
	if len(last.Choices) != 0 || last.Usage == nil || last.Usage.PromptTokens != 7 ||
		last.Usage.CompletionTokens != 3 || last.Usage.TotalTokens != 10 || last.Usage.PromptDetails["cached_tokens"] != 4 {
		t.Fatalf("usage chunk = %+v, usage = %+v", last, last.Usage)
	}
	for _, c := range chunks[:len(chunks)-1] {
		if c.Usage != nil {
			t.Fatalf("usage before the last chunk: %+v", c)
		}
	}

	rec = post(t, New(&fakeGen{stream: events}), "/v1/chat/completions", streamBody(""))
	if strings.Contains(rec.Body.String(), "usage") {
		t.Fatal("usage sent without include_usage")
	}

	// A provider that reports nothing must not look free.
	silent := []engine.Event{{Type: engine.EventContentDelta, Content: "x"}, {Type: engine.EventDone}}
	rec = post(t, New(&fakeGen{stream: silent}), "/v1/chat/completions", streamBody(`,"stream_options":{"include_usage":true}`))
	chunks, _ = chunksOf(t, readSSE(t, rec.Body))
	for _, c := range chunks {
		if c.Usage != nil {
			t.Fatalf("invented usage: %+v", c.Usage)
		}
	}
}

func TestFinishReasonMapping(t *testing.T) {
	for _, tc := range []struct {
		reason string
		tools  bool
		want   string
	}{
		{"stop", false, "stop"},
		{"end_turn", false, "stop"},
		{"", false, "stop"},
		{"max_tokens", false, "length"},
		{"length", true, "length"},
		{"repeat", false, "length"},
		{"tool_use", true, "tool_calls"},
		{"end_turn", true, "tool_calls"},
		{"refusal", false, "content_filter"},
		{"content_filter", false, "content_filter"},
	} {
		if got := finishReason(tc.reason, tc.tools); got != tc.want {
			t.Errorf("finishReason(%q, %v) = %q, want %q", tc.reason, tc.tools, got, tc.want)
		}
	}
}

// The official clients send content null with tool calls and arguments as a
// JSON string.
func TestToolHistoryReachesTheEngine(t *testing.T) {
	f := &fakeGen{chatResp: &engine.GenerateResponse{Content: "ok"}}
	rec := post(t, New(f), "/v1/chat/completions", `{"model":"m","messages":[
		{"role":"developer","content":"be brief"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"search","arguments":"{\"q\":\"go\"}"}}]},
		{"role":"tool","tool_call_id":"c1","content":[{"type":"text","text":"found"}]}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	m := f.gotReq.Messages
	if m[0].Role != "system" || m[1].Content != "" || m[1].ToolUse[0].Arguments["q"] != "go" || m[2].ToolResults[0].Content != "found" {
		t.Fatalf("messages = %+v", m)
	}
}

func TestToolChoiceVocabulary(t *testing.T) {
	for raw, want := range map[string]engine.ToolChoice{
		`"auto"`:     {Type: "auto"},
		`"none"`:     {Type: "none"},
		`"required"`: {Type: "any"},
		`{"type":"function","function":{"name":"f"}}`: {Type: "tool", Name: "f"},
	} {
		got, err := parseToolChoice(json.RawMessage(raw), nil)
		if err != nil || got == nil || *got != want {
			t.Errorf("tool_choice %s = %+v, %v", raw, got, err)
		}
	}
	serial := false
	if got, err := parseToolChoice(nil, &serial); err != nil || got == nil || !got.DisableParallelToolUse {
		t.Errorf("parallel_tool_calls false = %+v, %v", got, err)
	}
}

func TestUnsupportedAndMalformedRequestsAreRejected(t *testing.T) {
	f := &fakeGen{chatResp: &engine.GenerateResponse{}}
	message := `"model":"m","messages":[{"role":"user","content":"hi"}]`
	for _, body := range []string{
		`{` + message + `,"n":2}`,
		`{` + message + `,"logprobs":true}`,
		`{` + message + `,"functions":[{"name":"f"}]}`,
		`{` + message + `,"modalities":["text","audio"]}`,
		`{` + message + `,"tool_choice":"sometimes"}`,
		`{` + message + `,"response_format":{"type":"json_schema"}}`,
		`{` + message + `,"tools":[{"type":"function","function":{"name":"f","parameters":"nope"}}]}`,
		`{"model":"m","messages":[{"role":"user","content":[{"type":"video","video":{}}]}]}`,
		`{"model":"m","messages":[{"role":"assistant","tool_calls":[{"id":"c","function":{"name":"f","arguments":"{oops"}}]}]}`,
	} {
		rec := post(t, New(f), "/v1/chat/completions", body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_request_error") {
			t.Errorf("%s\n  status = %d: %s", body, rec.Code, rec.Body)
		}
	}
}

func TestRequestLimitsAndMethods(t *testing.T) {
	s := NewWithOptions(&fakeGen{}, Options{MaxBodyBytes: 64})
	if rec := post(t, s, "/v1/chat/completions", streamBody(strings.Repeat(" ", 100))); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: status = %d", rec.Code)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil))
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodPost {
		t.Errorf("GET chat: status = %d, Allow = %q", rec.Code, rec.Header().Get("Allow"))
	}
}

func TestEngineErrorsKeepTheirMeaning(t *testing.T) {
	for code, want := range map[engine.ErrorCode]int{
		engine.ErrorInvalidRequest: 400, engine.ErrorContextExceeded: 400, engine.ErrorModelUnavailable: 404,
		engine.ErrorRateLimited: 429, engine.ErrorBudgetExceeded: 429, engine.ErrorProviderUnavailable: 502,
		engine.ErrorAuthentication: 502, engine.ErrorCredentialMissing: 503, engine.ErrorInternal: 500,
	} {
		f := &fakeGen{chatErr: &engine.Error{Code: code, Message: "m"}}
		if rec := post(t, New(f), "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"x"}]}`); rec.Code != want {
			t.Errorf("%s: status = %d, want %d", code, rec.Code, want)
		}
	}
}

func TestToolOnlyResponseHasNullContent(t *testing.T) {
	f := &fakeGen{chatResp: &engine.GenerateResponse{
		FinishReason: "tool_use", ToolCalls: []engine.ToolCall{*tool("", "now", nil)},
		Route: &engine.Route{Provider: "p", Model: "m2", Attempts: 2},
	}}
	rec := post(t, New(f), "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"x"}]}`)
	body := rec.Body.String()
	if !strings.Contains(body, `"content":null`) || !strings.Contains(body, `"arguments":"{}"`) || !strings.Contains(body, `"finish_reason":"tool_calls"`) {
		t.Fatalf("body = %s", body)
	}
	if rec.Header().Get("X-Relay-Provider") != "p" || rec.Header().Get("X-Relay-Attempts") != "2" {
		t.Fatalf("headers = %v", rec.Header())
	}
}

func TestEmbeddingsBase64(t *testing.T) {
	rec := post(t, New(&fakeGen{}), "/v1/embeddings", `{"model":"e","input":["a","b"],"encoding_format":"base64"}`)
	var out struct {
		Data []struct{ Embedding string }
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(out.Data[0].Embedding)
	if err != nil || len(raw) != 8 || raw[3] != 0x3d { // float32(0.1) is 0x3dcccccd
		t.Fatalf("embedding = %x, %v", raw, err)
	}
}

// upstream serves one scripted OpenAI-compatible stream.
func upstream(t *testing.T, script func(w http.ResponseWriter, r *http.Request)) http.Handler {
	t.Helper()
	provider := httptest.NewServer(http.HandlerFunc(script))
	t.Cleanup(provider.Close)
	eng, err := engine.New(engine.Options{StateDir: t.TempDir(), SecretStore: &credentials.MapStore{}, CustomGateways: []engine.CustomGateway{{
		ID: "fake", BaseURL: provider.URL, DefaultModel: "fake-model",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.SetSelection(t.Context(), "fake", "fake-model"); err != nil {
		t.Fatal(err)
	}
	return New(eng)
}

// builtInUpstream is a gateway to a built-in provider that the handler plays.
func builtInUpstream(t *testing.T, provider, keyEnv, model string, handler http.HandlerFunc) http.Handler {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	secrets := &credentials.MapStore{}
	if err := secrets.Set(t.Context(), credentials.AccountForEnv(keyEnv), "synthetic-key-1234567890"); err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(engine.Options{StateDir: t.TempDir(), SecretStore: secrets})
	if err != nil {
		t.Fatal(err)
	}
	models := catalog.SeedCatalog()
	if err := catalog.WriteCatalogCache(eng.StatePaths().Catalog, &models); err != nil {
		t.Fatal(err)
	}
	state := fmt.Sprintf(`{"active_provider":%[1]q,"active_model":%[2]q,"deployments":{"%[1]s-direct":{"base_url":%[3]q}}}`, provider, model, server.URL)
	if err := os.WriteFile(eng.StatePaths().ProviderConfig, []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	return New(eng)
}

// These run the whole path: HTTP request, engine, OpenAI adapter, SSE parser
// and back to OpenAI chunks.
func TestGatewayStreamsThroughTheEngine(t *testing.T) {
	send := func(w http.ResponseWriter, events ...string) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, ev := range events {
			_, _ = io.WriteString(w, "data: "+ev+"\n\n")
			w.(http.Flusher).Flush()
		}
	}
	body := `{"model":"fake-model","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`

	t.Run("tools and usage", func(t *testing.T) {
		h := upstream(t, func(w http.ResponseWriter, _ *http.Request) {
			send(w,
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"read","arguments":"{\"p\":"}},{"index":1,"id":"b","function":{"name":"list","arguments":""}}]}}]}`,
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"é\"}"}}]}}]}`,
				`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
				`{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}}`,
				`[DONE]`)
		})
		rec := post(t, h, "/v1/chat/completions", body)
		chunks, done := chunksOf(t, readSSE(t, rec.Body))
		if !done {
			t.Fatalf("status %d, no [DONE]: %s", rec.Code, rec.Body)
		}
		args := map[string]string{}
		for _, c := range chunks {
			for _, choice := range c.Choices {
				for _, d := range choice.Delta.ToolCalls {
					args[d.Function.Name] = d.Function.Arguments
				}
			}
		}
		if args["read"] != `{"p":"é"}` || args["list"] != "{}" {
			t.Fatalf("arguments = %v", args)
		}
		if u := chunks[len(chunks)-1].Usage; u == nil || u.TotalTokens != 9 {
			t.Fatalf("usage = %+v", u)
		}
	})
	t.Run("error after partial output", func(t *testing.T) {
		h := upstream(t, func(w http.ResponseWriter, _ *http.Request) {
			send(w, `{"choices":[{"delta":{"content":"par"}}]}`, `{"error":{"message":"engine crashed"}}`, `[DONE]`)
		})
		assertFailedStream(t, post(t, h, "/v1/chat/completions", body), "engine crashed")
	})
	t.Run("premature close", func(t *testing.T) {
		h := upstream(t, func(w http.ResponseWriter, _ *http.Request) {
			send(w, `{"choices":[{"delta":{"content":"par"}}]}`)
		})
		assertFailedStream(t, post(t, h, "/v1/chat/completions", body), "")
	})
	t.Run("client disconnect cancels the provider", func(t *testing.T) {
		cancelled := make(chan struct{})
		h := upstream(t, func(w http.ResponseWriter, r *http.Request) {
			send(w, `{"choices":[{"delta":{"content":"par"}}]}`)
			<-r.Context().Done()
			close(cancelled)
		})
		gateway := httptest.NewServer(h)
		defer gateway.Close()
		resp, err := http.Post(gateway.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = resp.Body.Read(make([]byte, 16))
		_ = resp.Body.Close()
		select {
		case <-cancelled:
		case <-time.After(10 * time.Second):
			t.Fatal("the provider request outlived the client")
		}
	})
}

// A tool loop: the provider must get each result once, tied to its call.
func TestToolResultsReachTheProviderOnce(t *testing.T) {
	var sent struct {
		Messages []struct {
			Role       string `json:"role"`
			Content    string `json:"content"`
			ToolCallID string `json:"tool_call_id"`
		} `json:"messages"`
	}
	h := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Error(err)
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"done"},"finish_reason":"stop"}]}`)
	})
	rec := post(t, h, "/v1/chat/completions", `{"model":"fake-model","messages":[
		{"role":"user","content":"look both up"},
		{"role":"assistant","content":null,"tool_calls":[
			{"id":"c1","type":"function","function":{"name":"a","arguments":"{}"}},
			{"id":"c2","type":"function","function":{"name":"b","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"first result"},
		{"role":"tool","tool_call_id":"c2","content":"second result"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	var results []string
	for _, m := range sent.Messages[2:] {
		results = append(results, m.Role+" "+m.ToolCallID+" "+m.Content)
	}
	if want := []string{"tool c1 first result", "tool c2 second result"}; !slices.Equal(results, want) {
		t.Fatalf("the provider got %q, want %q", results, want)
	}
}

// Gemini 3 refuses a tool loop unless the signature it put on a call comes
// back. A client that returns the message it received must be enough.
func TestThoughtSignaturesSurviveTheGateway(t *testing.T) {
	const signature = `{"google":{"thought_signature":"c2lnbmF0dXJl"}}`
	var received []string
	gateway := builtInUpstream(t, "gemini", "GEMINI_API_KEY", "google/gemini-2.0-flash", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		received = append(received, string(body))
		call := `[{"index":0,"id":"call-1","type":"function","function":{"name":"list","arguments":"{}"},"extra_content":` + signature + `}]`
		if strings.Contains(string(body), `"stream":true`) {
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":`+call+`},"finish_reason":"tool_calls"}],"usage":{}}`+"\n\ndata: [DONE]\n\n")
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"tool_calls":`+call+`},"finish_reason":"tool_calls"}]}`)
	})

	const question = `{"role":"user","content":"what is here?"}`
	complete := post(t, gateway, "/v1/chat/completions", `{"model":"google/gemini-2.0-flash","messages":[`+question+`]}`)
	var reply struct {
		Choices []struct {
			Message json.RawMessage `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(complete.Body.Bytes(), &reply); err != nil || len(reply.Choices) != 1 {
		t.Fatalf("response = %d %s", complete.Code, complete.Body)
	}
	post(t, gateway, "/v1/chat/completions", `{"model":"google/gemini-2.0-flash","messages":[`+question+`,`+
		string(reply.Choices[0].Message)+`,{"role":"tool","tool_call_id":"call-1","content":"README"}]}`)
	if len(received) != 2 || !strings.Contains(received[1], `"extra_content":`+signature) {
		t.Errorf("the signature did not come back: %q", received)
	}

	stream := post(t, gateway, "/v1/chat/completions", `{"model":"google/gemini-2.0-flash","stream":true,"messages":[`+question+`]}`)
	if !strings.Contains(stream.Body.String(), `"extra_content":`+signature) {
		t.Errorf("the stream lost the signature: %s", stream.Body)
	}
}

// max_tokens limits the whole answer. The engine continues a cut-off answer on
// its own, which must not happen behind a client that asked for a limit.
func TestStreamKeepsToTheRequestedLimit(t *testing.T) {
	for name, usage := range map[string]string{
		"with usage":    `,"usage":{"prompt_tokens":3,"completion_tokens":5,"total_tokens":8}`,
		"without usage": ``,
	} {
		t.Run(name, func(t *testing.T) {
			requests := 0
			gateway := upstream(t, func(w http.ResponseWriter, _ *http.Request) {
				requests++
				_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"part"},"finish_reason":"length"}]`+usage+"}\n\ndata: [DONE]\n\n")
			})
			for _, limit := range []string{"max_tokens", "max_completion_tokens"} {
				requests = 0
				rec := post(t, gateway, "/v1/chat/completions", `{"model":"fake-model","stream":true,"`+limit+`":5,"messages":[{"role":"user","content":"hi"}]}`)
				chunks, done := chunksOf(t, readSSE(t, rec.Body))
				text, finish := "", ""
				for _, chunk := range chunks {
					for _, choice := range chunk.Choices {
						text += choice.Delta.Content
						if choice.FinishReason != nil {
							finish = *choice.FinishReason
						}
					}
				}
				if requests != 1 || text != "part" || finish != "length" || !done {
					t.Errorf("%s: %d requests, text %q, finish reason %q, done %v; want one request, cut off", limit, requests, text, finish, done)
				}
			}
		})
	}
}

// Without a limit from the client the engine continues a cut-off answer. The
// client pays for every request behind it and must see their sum.
func TestStreamUsageCoversEveryContinuation(t *testing.T) {
	requests := 0
	gateway := upstream(t, func(w http.ResponseWriter, _ *http.Request) {
		requests++
		reason := "length"
		if requests == 3 {
			reason = "stop"
		}
		_, _ = fmt.Fprintf(w, `data: {"choices":[{"delta":{"content":"part"},"finish_reason":"%s"}],"usage":{"prompt_tokens":%d,"completion_tokens":5,"total_tokens":%d,"prompt_tokens_details":{"cached_tokens":2}}}`+"\n\ndata: [DONE]\n\n",
			reason, 10*requests, 10*requests+5)
	})
	rec := post(t, gateway, "/v1/chat/completions", `{"model":"fake-model","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`)
	const want = `"usage":{"prompt_tokens":60,"completion_tokens":15,"total_tokens":75,"prompt_tokens_details":{"cached_tokens":6}}`
	if requests != 3 || !strings.Contains(rec.Body.String(), want) {
		t.Errorf("%d requests, want 3 and %s in\n%s", requests, want, rec.Body)
	}
}

// Overload and rate limits are retried first. The client must still learn what
// the provider said, and whether waiting or paying helps.
func TestProviderFailuresKeepTheirMeaning(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   int
		code   string
		text   string
	}{
		{429, `{"error":{"message":"Rate limit reached for requests"}}`, 429, "rate_limit_exceeded", "Rate limit reached for requests"},
		{429, `{"error":{"message":"You exceeded your current quota, please check your plan.","code":"insufficient_quota"}}`, 429, "insufficient_quota", "please check your plan"},
		// Google uses the same words for its limits per minute.
		{429, `{"error":{"message":"You exceeded your current quota. Please retry in 1ms."}}`, 429, "rate_limit_exceeded", "Please retry in 1ms"},
		{500, `{"error":{"message":"The server had an error"}}`, 502, "provider_unavailable", "The server had an error"},
		{503, `{"error":{"message":"The model is overloaded"}}`, 502, "provider_unavailable", "The model is overloaded"},
		{529, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`, 502, "provider_unavailable", "overloaded_error"},
	} {
		requests := 0
		gateway := upstream(t, func(w http.ResponseWriter, _ *http.Request) {
			requests++
			w.Header().Set("Retry-After", "0")
			w.Header().Set("X-Request-Id", "req_123")
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		})
		for _, stream := range []string{"false", "true"} {
			requests = 0
			rec := post(t, gateway, "/v1/chat/completions", `{"model":"fake-model","stream":`+stream+`,"messages":[{"role":"user","content":"hi"}]}`)
			var reply struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
				t.Fatalf("%s: %v", rec.Body, err)
			}
			if requests != 4 || rec.Code != tc.want || reply.Error.Code != tc.code ||
				!strings.Contains(reply.Error.Message, tc.text) || !strings.Contains(reply.Error.Message, "req_123") {
				t.Errorf("HTTP %d %s, stream %s: %d requests, then %d %s; want %d %s with the provider's message",
					tc.status, tc.body, stream, requests, rec.Code, rec.Body, tc.want, tc.code)
			}
		}
	}
}

// Relay reads local pictures for the program it is embedded in. A gateway
// client must not get at the files of the machine that Relay runs on.
func TestImagePathsAreNotReadFromTheServer(t *testing.T) {
	const secret = "picture on the server"
	path := filepath.Join(t.TempDir(), "secret.png")
	if err := os.WriteFile(path, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	var received string
	gateway := builtInUpstream(t, "anthropic", "ANTHROPIC_API_KEY", "anthropic/claude-opus-4-6", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		received = string(body)
		_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`)
	})
	ask := func(url string) *httptest.ResponseRecorder {
		received = ""
		return post(t, gateway, "/v1/chat/completions", `{"model":"anthropic/claude-opus-4-6","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"`+url+`"}}]}]}`)
	}
	for _, url := range []string{path, "file://" + path, "missing.png", ""} {
		rec := ask(url)
		if rec.Code != http.StatusBadRequest || received != "" {
			t.Errorf("%q: status %d %s, sent to the provider: %s", url, rec.Code, rec.Body, received)
		}
		if strings.Contains(received, base64.StdEncoding.EncodeToString([]byte(secret))) {
			t.Errorf("%q: the file was sent to the provider", url)
		}
	}
	for _, url := range []string{"https://example.test/a.png", "data:image/png;base64,UElDVFVSRQ=="} {
		if rec := ask(url); rec.Code != http.StatusOK || !strings.Contains(received, url[strings.LastIndexAny(url, ",/")+1:]) {
			t.Errorf("%q: status %d %s, sent to the provider: %s", url, rec.Code, rec.Body, received)
		}
	}
}

// OpenAI clients retry HTTP 500. A mistyped model name is not worth that.
func TestUnknownModelIsReportedAsSuch(t *testing.T) {
	gateway := builtInUpstream(t, "openai", "OPENAI_API_KEY", "openai/gpt-4o", func(http.ResponseWriter, *http.Request) {
		t.Error("the provider was asked for a model that is not in the catalog")
	})
	for _, stream := range []string{"false", "true"} {
		rec := post(t, gateway, "/v1/chat/completions", `{"model":"gpt-4oo","stream":`+stream+`,"messages":[{"role":"user","content":"hi"}]}`)
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"code":"model_not_found"`) || !strings.Contains(rec.Body.String(), "gpt-4oo") {
			t.Errorf("stream %s: %d %s, want 404 model_not_found", stream, rec.Code, rec.Body)
		}
	}
}
