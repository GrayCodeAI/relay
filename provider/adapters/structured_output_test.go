package adapters

import (
	"encoding/json"
	"testing"

	"github.com/GrayCodeAI/relay/provider/core"
)

// Hosts give a plain schema or OpenAI's envelope. OpenAI rejects a schema
// without a name; Anthropic rejects one inside an envelope.
func TestStructuredOutputSchemaFormsReachEachProvider(t *testing.T) {
	const plain = `{"type":"object","properties":{"a":{"type":"string"}}}`
	for name, raw := range map[string]string{
		"plain":    plain,
		"envelope": `{"name":"answer","strict":true,"schema":` + plain + `}`,
	} {
		t.Run(name, func(t *testing.T) {
			opts := core.ChatOptions{
				Model: "m", OutputSchema: raw,
				ResponseFormat: &core.ResponseFormat{Type: "json_schema", Schema: raw},
			}
			wire, err := json.Marshal(BuildRequestBase([]core.RelayMessage{{Role: "user", Content: "x"}}, opts, false, nil))
			if err != nil {
				t.Fatal(err)
			}
			var openai struct {
				ResponseFormat struct {
					JSONSchema struct {
						Name   string         `json:"name"`
						Strict bool           `json:"strict"`
						Schema map[string]any `json:"schema"`
					} `json:"json_schema"`
				} `json:"response_format"`
			}
			if err := json.Unmarshal(wire, &openai); err != nil {
				t.Fatal(err)
			}
			got := openai.ResponseFormat.JSONSchema
			if got.Name == "" || got.Strict != (name == "envelope") || got.Schema["type"] != "object" {
				t.Errorf("openai json_schema = %+v", got)
			}
			if cfg := resolveOutputConfig(opts); cfg == nil || cfg.Format == nil || cfg.Format.Schema["type"] != "object" {
				t.Errorf("anthropic output config = %+v", cfg)
			}
		})
	}
}
