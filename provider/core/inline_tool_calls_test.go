package core

import "testing"

// Hosts and SanitizeMessages match results to calls by id across the whole
// conversation, so the same call made again needs another id.
func TestInlineToolCallsGetANewIDEveryTurn(t *testing.T) {
	for format, text := range map[string]string{
		"hermes":   `<tool_call>{"name":"test","arguments":{"package":"core"}}</tool_call>`,
		"moonshot": `<|tool_calls_section_begin|><|tool_call_begin|>functions.test:0<|tool_call_argument_begin|>{"package":"core"}<|tool_call_end|><|tool_calls_section_end|>`,
		"bare":     `{"name":"test","arguments":{"package":"core"}}`,
	} {
		t.Run(format, func(t *testing.T) {
			_, first := ParseInlineToolCalls(text)
			_, second := ParseInlineToolCalls(text)
			if len(first) != 1 || len(second) != 1 {
				t.Fatalf("calls = %+v and %+v", first, second)
			}
			// The second call was interrupted, so it has no result yet.
			sent := SanitizeMessages([]RelayMessage{
				{Role: "assistant", ToolUse: first},
				{Role: "user", ToolResults: []ToolResult{{ToolUseID: first[0].ID, Content: "ok"}}},
				{Role: "assistant", ToolUse: second},
				{Role: "user", Content: "go on"},
			})
			if len(sent) != 5 || len(sent[3].ToolResults) != 1 || sent[3].ToolResults[0].ToolUseID != second[0].ID {
				t.Fatalf("the interrupted call %q was left without a result: %+v", second[0].ID, sent)
			}
		})
	}
}
