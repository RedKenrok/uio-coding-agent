package openairesponses

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
	"github.com/RedKenrok/uio-coding-agent/internal/schema"
)

// TestCapturedStructuredOutput protects native structured output against recorded Responses exchanges: the recorded request sends the schema in text.format, and the recorded answer parses, validates and matches that schema without a correction.
func TestCapturedStructuredOutput(t *testing.T) {
	for _, name := range []string{"api", "subscription"} {
		request, err := os.ReadFile("../../../testdata/openai-responses/structured-output/" + name + ".request.json")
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
		content, err := os.ReadFile("../../../testdata/openai-responses/structured-output/" + name + ".sse")
		if err != nil {
			t.Fatal(err)
		}
		provider := Provider{Options: transport.Options{Model: "gpt-6-sol", ResponseBytes: 8 << 20}}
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

// requestSchema returns the JSON Schema a recorded Responses request sends in text.format.
func requestSchema(request []byte) ([]byte, error) {
	var body struct {
		Text struct {
			Format struct {
				Type   string
				Schema json.RawMessage
			}
		}
	}
	if err := json.Unmarshal(request, &body); err != nil {
		return nil, err
	}
	if body.Text.Format.Type != "json_schema" || len(body.Text.Format.Schema) == 0 {
		return nil, errors.New("request has no json_schema text.format")
	}
	return body.Text.Format.Schema, nil
}
