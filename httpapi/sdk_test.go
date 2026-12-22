package httpapi

import (
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"

	"github.com/GrayCodeAI/relay/engine"
)

// The SDK suites check the clients against scripted bytes. This checks them
// against what this gateway really sends.
//
// CI sets RELAY_REQUIRE_SDK_TESTS so a missing interpreter fails there.
func TestSDKsAgainstTheGateway(t *testing.T) {
	complete := &fakeGen{stream: []engine.Event{
		{Type: engine.EventRouteSelected, Route: &engine.Route{Provider: "p", Model: "served"}},
		{Type: engine.EventContentDelta, Content: "héllo"},
		{Type: engine.EventToolCallDone, ToolCall: tool("a", "read", map[string]any{"path": "x"})},
		{Type: engine.EventToolCallDone, ToolCall: tool("", "now", nil)},
		{Type: engine.EventUsage, Usage: &engine.Usage{PromptTokens: 7, CompletionTokens: 2}},
		{Type: engine.EventDone, StopReason: "tool_use"},
	}}
	failing := &fakeGen{
		stream:    []engine.Event{{Type: engine.EventContentDelta, Content: "par"}},
		streamErr: &engine.Error{Code: engine.ErrorProviderUnavailable, Message: "upstream reset"},
	}
	good := httptest.NewServer(NewWithOptions(complete, Options{APIKey: "k-1"}))
	defer good.Close()
	bad := httptest.NewServer(New(failing))
	defer bad.Close()

	for _, tc := range []struct{ name, interpreter, script string }{
		{"python", "python3", "../sdk/python/tests/gateway_contract.py"},
		{"typescript", "node", "../sdk/typescript/gateway-contract.mjs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			interpreter, err := exec.LookPath(tc.interpreter)
			if err != nil {
				if os.Getenv("RELAY_REQUIRE_SDK_TESTS") != "" {
					t.Fatal(err)
				}
				t.Skip(err)
			}
			out, err := exec.CommandContext(t.Context(), interpreter, tc.script, good.URL, bad.URL).CombinedOutput()
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
		})
	}
}
