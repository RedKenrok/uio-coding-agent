package openaichat

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/schema"
)

// TestCapturedStructuredOutput protects native structured output against recorded Chat Completions exchanges: the recorded request sends the schema in response_format, and the recorded answer parses, validates and matches that schema without a correction.
func TestCapturedStructuredOutput(t *testing.T) {
	for _, name := range []string{"nemotron"} {
		request, err := os.ReadFile("../../../testdata/openai-chat/structured-output/" + name + ".request.json")
		if err != nil {
			t.Fatal(err)
		}
		document, err := requestSchema(request)
		if err != nil {
			t.Fatal(name, err)
		}
		parsed, err := schema.Parse(document)
		if err != nil {
			t.Fatal(name, err)
		}
		content, err := os.ReadFile("../../../testdata/openai-chat/structured-output/" + name + ".sse")
		if err != nil {
			t.Fatal(err)
		}
		provider := Provider{}
		turn, err := provider.Stream(bytes.NewReader(content), func(string) {})
		if err != nil {
			t.Fatal(name, err)
		}
		if err = projection.For(turn.Protocol).Validate(turn); err != nil {
			t.Fatal(name, err)
		}
		if _, err = parsed.Answer(turn.Text); err != nil {
			t.Fatal(name, "the recorded answer does not match its schema", err)
		}
	}
}

// requestSchema returns the JSON Schema a recorded Chat Completions request sends in response_format.
func requestSchema(request []byte) ([]byte, error) {
	var body struct {
		ResponseFormat struct {
			Type       string
			JSONSchema struct {
				Schema json.RawMessage
			} `json:"json_schema"`
		} `json:"response_format"`
	}
	if err := json.Unmarshal(request, &body); err != nil {
		return nil, err
	}
	if body.ResponseFormat.Type != "json_schema" || len(body.ResponseFormat.JSONSchema.Schema) == 0 {
		return nil, errors.New("request has no json_schema response_format")
	}
	return body.ResponseFormat.JSONSchema.Schema, nil
}
