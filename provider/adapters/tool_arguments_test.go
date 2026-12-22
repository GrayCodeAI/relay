package adapters

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/GrayCodeAI/relay/provider/core"
)

// Models sometimes write broken JSON, or run out of tokens in the middle of a
// call. A host that is told "no arguments" would run the tool without them.
func TestBrokenToolArgumentsAreNotReportedAsEmpty(t *testing.T) {
	const (
		chat = `{"choices":[{"message":{"tool_calls":[{"id":"1","function":{"name":"remove","arguments":%s}}]},"finish_reason":"tool_calls"}]}`
		resp = `{"id":"r","status":"completed","output":[{"type":"function_call","call_id":"1","name":"remove","arguments":%s}]}`
		sse  = `data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"1","name":"remove"}}` + "\n\n" +
			`data: {"type":"response.function_call_arguments.done","output_index":0,"arguments":%s}` + "\n\n" +
			`data: {"type":"response.completed","response":{}}` + "\n\n"
	)
	send := func(client core.Provider) ([]core.ToolCall, error) {
		reply, err := client.Chat(context.Background(), []core.RelayMessage{{Role: "user", Content: "go"}}, core.ChatOptions{Model: "model"})
		if err != nil {
			return nil, err
		}
		return reply.ToolCalls, nil
	}
	for format, tc := range map[string]struct {
		body string
		call func(*http.Client) ([]core.ToolCall, error)
	}{
		"openai": {chat, func(h *http.Client) ([]core.ToolCall, error) {
			c := NewOpenAIClient("key", "https://provider.test/v1", &OpenAICompat)
			c.SetHTTPClient(h)
			return send(c)
		}},
		"azure": {chat, func(h *http.Client) ([]core.ToolCall, error) {
			c := NewAzureClient("key", "https://provider.test", "")
			c.SetHTTPClient(h)
			return send(c)
		}},
		"concentrate": {resp, func(h *http.Client) ([]core.ToolCall, error) {
			c := NewConcentrateResponsesClient("key", "https://provider.test/v1")
			c.SetHTTPClient(h)
			return send(c)
		}},
		"concentrate stream": {sse, func(h *http.Client) ([]core.ToolCall, error) {
			c := NewConcentrateResponsesClient("key", "https://provider.test/v1")
			c.SetHTTPClient(h)
			stream, err := c.StreamChat(context.Background(), []core.RelayMessage{{Role: "user", Content: "go"}}, core.ChatOptions{Model: "model"})
			if err != nil {
				return nil, err
			}
			defer stream.Close()
			var calls []core.ToolCall
			for ev := range stream.Events {
				if ev.Type == "tool_call" {
					calls = append(calls, *ev.ToolCall)
				}
			}
			return calls, nil
		}},
	} {
		for arguments, want := range map[string]map[string]any{
			`{"path": "/tmp/x"}`: {"path": "/tmp/x"},
			`{"path": "/tmp/x`:   {"_raw": `{"path": "/tmp/x`},
			"":                   {},
			"null":               {},
		} {
			t.Run(format+" "+arguments, func(t *testing.T) {
				calls, err := tc.call(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					body := fmt.Sprintf(tc.body, strconv.Quote(arguments))
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
				})})
				if err != nil || len(calls) != 1 {
					t.Fatalf("calls = %+v, error = %v", calls, err)
				}
				if !reflect.DeepEqual(calls[0].Arguments, want) {
					t.Fatalf("arguments = %#v, want %#v", calls[0].Arguments, want)
				}
			})
		}
	}
}

// Sessions saved by older versions, and hosts that build messages themselves,
// have calls with nil arguments. Providers accept only an object.
func TestEveryFormatSendsAnObjectForMissingArguments(t *testing.T) {
	messages := []core.RelayMessage{
		{Role: "assistant", ToolUse: []core.ToolCall{{ID: "call-1", Name: "list"}}},
		{Role: "user", ToolResults: []core.ToolResult{{ToolUseID: "call-1", Content: "done"}}},
	}
	for format, body := range requestBodies(t, messages, core.ChatOptions{}) {
		want := `"input":{}`
		switch format {
		case "openai", "azure", "concentrate":
			want = `"arguments":"{}"`
		case "gemini":
			want = `"functionCall":{`
		}
		if !strings.Contains(body, want) || strings.Contains(body, "null") {
			t.Errorf("%s: the call without arguments was sent as %s", format, body)
		}
	}
}
