package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCustomEndpointSettingsAndToolRefusal protects custom chat endpoint settings. A model declared without tool support makes a tool run fail before any request is sent. A text-only run sends the configured output token field and no tools, effort or cache key, and listing models does not call the endpoint when model listing is disabled.
func TestCustomEndpointSettingsAndToolRefusal(t *testing.T) {
	fixture := setup(t)
	recorder := newProtocolRecorder(t, "printf OK")
	recorder.configure(fixture, "openai-chat")
	path := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio", "config.toml")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(content), "[providers.chat]\n", "[providers.chat]\nmodel_listing = 'disabled'\n", 1)
	text += "\n[providers.chat.chat]\noutput_token_field = 'max_completion_tokens'\neffort_parameter = 'disabled'\n"
	text = strings.Replace(text, "[models.\"chat/fixture\"]\n", "[models.\"chat/fixture\"]\ntool_support = 'unsupported'\n", 1)
	text = strings.ReplaceAll(text, "efforts = [\"low\"]", "efforts = []")
	if err = os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	fixture.runReal(2, "--trust", "test tools")
	if len(recorder.snapshot()) != 0 {
		t.Fatal("tool refusal made a request")
	}
	// A text-only turn must receive a text-only response from the recorder.
	// The server reads the command under its lock, so the change must take the lock too.
	recorder.mutex.Lock()
	recorder.command = ""
	recorder.mutex.Unlock()
	fixture.runReal(0, "--tools=off", "text only")
	requests := recorder.snapshot()
	if len(requests) != 1 {
		t.Fatal(len(requests))
	}
	var request map[string]json.RawMessage
	if err = json.Unmarshal(requests[0], &request); err != nil {
		t.Fatal(err)
	}
	if request["max_completion_tokens"] == nil || request["max_tokens"] != nil || request["reasoning_effort"] != nil || request["tools"] != nil || request["prompt_cache_key"] != nil {
		t.Fatal(string(requests[0]))
	}
	output, stderr := fixture.runReal(0, "models", "chat", "--json")
	if !strings.Contains(output, "chat/fixture") || stderr != "" || len(recorder.snapshot()) != 1 {
		t.Fatal(output, stderr)
	}
}
