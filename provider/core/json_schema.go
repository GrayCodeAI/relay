package core

import (
	"encoding/json"
	"fmt"
)

// defaultJSONSchemaName names a schema supplied without an envelope; the
// OpenAI wire format requires a name.
const defaultJSONSchemaName = "response"

// JSONSchemaFormat is a structured-output schema with the settings OpenAI
// carries beside it. Name is empty when the host supplied a plain schema.
type JSONSchemaFormat struct {
	Name   string
	Strict *bool
	Schema map[string]interface{}
}

// ParseJSONSchemaFormat reads a structured-output schema given either as a
// plain JSON Schema or in OpenAI's {"name", "strict", "schema"} envelope.
// Hosts supply either form; each adapter renders the one its provider wants.
func ParseJSONSchemaFormat(raw string) (JSONSchemaFormat, error) {
	var document map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &document); err != nil {
		return JSONSchemaFormat{}, fmt.Errorf("invalid JSON schema: %w", err)
	}
	if document == nil {
		return JSONSchemaFormat{}, fmt.Errorf("invalid JSON schema: expected an object")
	}
	name, named := document["name"].(string)
	inner, enveloped := document["schema"].(map[string]interface{})
	if !named || !enveloped {
		return JSONSchemaFormat{Schema: document}, nil
	}
	format := JSONSchemaFormat{Name: name, Schema: inner}
	if strict, ok := document["strict"].(bool); ok {
		format.Strict = &strict
	}
	return format, nil
}

// OpenAI renders the schema as the json_schema member of response_format.
func (f JSONSchemaFormat) OpenAI() map[string]interface{} {
	name := f.Name
	if name == "" {
		name = defaultJSONSchemaName
	}
	out := map[string]interface{}{"name": name, "schema": f.Schema}
	if f.Strict != nil {
		out["strict"] = *f.Strict
	}
	return out
}
