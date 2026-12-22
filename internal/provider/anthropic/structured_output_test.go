package anthropic

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/schema"
)

// TestCapturedStructuredOutput protects native structured output against recorded Anthropic Messages exchanges: the recorded request sends the schema in output_config.format, and the recorded answer parses, validates and matches that schema without a correction.
func TestCapturedStructuredOutput(t *testing.T) {
	for _, name := range []string{"sonnet"} {
		request, err := os.ReadFile("../../../testdata/anthropic/structured-output/" + name + ".request.json")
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
		content, err := os.ReadFile("../../../testdata/anthropic/structured-output/" + name + ".sse")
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

// requestSchema returns the JSON Schema a recorded Anthropic request sends in output_config.format.
func requestSchema(request []byte) ([]byte, error) {
	var body struct {
		OutputConfig struct {
			Format struct {
				Type   string
				Schema json.RawMessage
			}
		} `json:"output_config"`
	}
	if err := json.Unmarshal(request, &body); err != nil {
		return nil, err
	}
	if body.OutputConfig.Format.Type != "json_schema" || len(body.OutputConfig.Format.Schema) == 0 {
		return nil, errors.New("request has no json_schema output_config.format")
	}
	return body.OutputConfig.Format.Schema, nil
}
