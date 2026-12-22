package core

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// reportedInput returns the largest input a provider reported anywhere in a captured stream: the input with cache reads and writes for Messages, prompt_tokens for Chat and input_tokens for Responses.
func reportedInput(t *testing.T, path string) int64 {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// The file is only read.
	defer func() { _ = file.Close() }()
	var largest int64
	var visit func(value any)
	visit = func(value any) {
		switch typed := value.(type) {
		case map[string]any:
			if usage, ok := typed["usage"].(map[string]any); ok {
				var total int64
				for _, key := range []string{"input_tokens", "cache_read_input_tokens", "cache_creation_input_tokens", "prompt_tokens"} {
					if number, ok := usage[key].(float64); ok {
						total += int64(number)
					}
				}
				largest = max(largest, total)
			}
			for _, child := range typed {
				visit(child)
			}
		case []any:
			for _, child := range typed {
				visit(child)
			}
		}
	}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1<<20), 16<<20)
	for scanner.Scan() {
		var value any
		if json.Unmarshal([]byte(strings.TrimPrefix(scanner.Text(), "data: ")), &value) == nil {
			visit(value)
		}
	}
	return largest
}

// TestDensityCoversCapturedRequests protects the context check against estimates that are too low: for every captured request with a reported usage, the estimate the transport makes from the request body is at or above the input the provider reported. The Chat captures come from models whose tokenizer uio does not know.
func TestDensityCoversCapturedRequests(t *testing.T) {
	tokenizers := map[string]string{"anthropic": "claude", "openai-chat": "generic", "openai-responses": "o200k"}
	checked := 0
	for folder, tokenizer := range tokenizers {
		root := filepath.Join("..", "..", "testdata", folder)
		err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
			if err != nil || !strings.HasSuffix(path, ".request.json") {
				return err
			}
			stream := strings.TrimSuffix(path, ".request.json") + ".sse"
			if _, err := os.Stat(stream); err != nil {
				return nil //nolint:nilerr // a request without a recorded stream has no reported input to compare
			}
			reported := reportedInput(t, stream)
			if reported == 0 {
				return nil
			}
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			checked++
			if estimate := ContextEstimate(ContextBase{}, []Segment{{JSON: body}}, DensityFor(tokenizer)); estimate < reported {
				t.Errorf("%s: estimate %d is below the reported %d", path, estimate, reported)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if checked < 40 {
		t.Fatalf("only %d captured requests were checked", checked)
	}
}
