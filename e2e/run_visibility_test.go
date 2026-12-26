//go:build uio_test

package e2e

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/creack/pty"
)

// TestJsonStreamCommandLabel verifies that command.started emits the redacted command label ("go", "apply_patch", and no secrets).
func TestJsonStreamCommandLabel(t *testing.T) {
	fixture := setup(t)
	if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "note.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	provider := newRecorder(t, "")
	provider.commands = []string{
		"go version",
		"apply_patch <<'EOF'\n*** Begin Patch\n*** Update File: note.txt\n@@\n-hello\n+world\n*** End Patch\nEOF",
		"API_KEY=TOP_SECRET_VALUE_999 echo TOP_SECRET_VALUE_999",
	}
	provider.configure(fixture, "[tools]\napply_patch = true\n")

	stdout, _ := fixture.runReal(0, "--trust", "--json-stream", "run commands")
	var labels []string
	scanner := bufio.NewScanner(strings.NewReader(stdout))
	for scanner.Scan() {
		line := scanner.Text()
		if strings.Contains(line, "TOP_SECRET_VALUE_999") {
			t.Fatalf("secret leaked in stream line: %s", line)
		}
		var event struct {
			Type  string `json:"type"`
			Label string `json:"label"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err, line)
		}
		if event.Type == "command.started" {
			labels = append(labels, event.Label)
		}
	}
	want := []string{"go", "apply_patch", "echo"}
	if len(labels) != len(want) {
		t.Fatalf("got labels %v, want %v\nstream=%s", labels, want, stdout)
	}
	for index := range want {
		if labels[index] != want[index] {
			t.Fatalf("label[%d] = %q, want %q (all=%v)", index, labels[index], want[index], labels)
		}
	}
}

// TestLosslessMinifyOutputInRun verifies that tools.minify_output = "lossless" compacts large JSON without shortening strings or dropping URL fields, and legacy booleans still load.
func TestLosslessMinifyOutputInRun(t *testing.T) {
	fixture := setup(t)
	longText := strings.Repeat("lossless-keep-", 35)
	var items []string
	for index := 0; index < 35; index++ {
		items = append(items, fmt.Sprintf("  {\n    \"id\": %d,\n    \"html_url\": \"https://example.com/item/%d\",\n    \"body\": \"%s\"\n  }", index, index, longText))
	}
	payloadPath := filepath.Join(fixture.workingDirectory, "items.json")
	if err := os.WriteFile(payloadPath, []byte("[\n"+strings.Join(items, ",\n")+"\n]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	provider := newRecorder(t, "python3 -c 'print(open(\"items.json\").read())' 2>/dev/null || awk '{print}' items.json")
	// Use jq or printf via a non-viewer command (sh is opaque; printf/tr is not a viewer).
	provider.command = "tr -d '\\r' < items.json"
	provider.configure(fixture, "[tools]\nminify_output = \"lossless\"\noutput_tokens = 600\n")

	fixture.runReal(0, "--trust", "inspect json")

	provider.mutex.Lock()
	requests := append([][]byte(nil), provider.requests...)
	provider.mutex.Unlock()
	if len(requests) < 2 {
		t.Fatalf("expected at least 2 provider requests, got %d", len(requests))
	}
	secondBody := string(requests[1])
	if !strings.Contains(secondBody, "minified: json;") {
		t.Fatalf("expected lossless json minification note in second request: %.400s", secondBody)
	}
	if strings.Contains(secondBody, "minified: json, strings") || strings.Contains(secondBody, "minified: json, urls") || strings.Contains(secondBody, "[URL omitted]") || strings.Contains(secondBody, ` omitted]\"`) {
		t.Fatalf("lossless mode performed lossy shortening in second request: %.400s", secondBody)
	}
	if !strings.Contains(secondBody, "https://example.com/item/0") || !strings.Contains(secondBody, longText) {
		t.Fatalf("lossless mode dropped URL or string bytes from head of excerpt")
	}

	// Verify legacy boolean true in config file loads as "auto".
	fixtureBool := setup(t)
	writeConfig(fixtureBool, "[tools]\nminify_output = true\n")
	out, _ := fixtureBool.run(0, "settings", "get", "tools.minify_output", "--json")
	if !strings.Contains(out, `"auto"`) {
		t.Fatalf("expected legacy true to normalize to auto, got: %s", out)
	}
}

// TestSubagentCurrentCommandInParentStatusLine verifies that while a child subagent runs a 3-second command, the parent's live PTY status line displays the subagent's name followed by that command.
func TestSubagentCurrentCommandInParentStatusLine(t *testing.T) {
	fixture := setup(t)

	server := httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		bodyBytes, _ := io.ReadAll(request.Body)
		body := string(bodyBytes)
		hasToolOutput := strings.Contains(body, `"type":"function_call_output"`)
		responseWriter.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := responseWriter.(http.Flusher)

		sendCall := func(callID, cmd string) {
			args, _ := json.Marshal(map[string]any{"commands": []string{cmd}})
			payload, _ := json.Marshal(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id":     "resp-" + callID,
					"status": "completed",
					"output": []map[string]any{{
						"type":      "function_call",
						"call_id":   callID,
						"name":      "bash",
						"arguments": string(args),
					}},
					"usage": map[string]any{"input_tokens": 10, "output_tokens": 5},
				},
			})
			_, _ = fmt.Fprintf(responseWriter, "data: %s\n\n", payload)
			if flusher != nil {
				flusher.Flush()
			}
		}

		if !hasToolOutput && strings.Contains(body, "CHILD_SLEEP_TASK") {
			sendCall("call_child_sleep", "sleep 3")
			return
		}
		if !hasToolOutput && strings.Contains(body, "PARENT_DELEGATE_TASK") {
			sendCall("call_parent_subagent", `uio --name helper "CHILD_SLEEP_TASK"`)
			return
		}
		payload, _ := json.Marshal(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id":     "resp-done",
				"status": "completed",
				"output": []map[string]any{{
					"type": "message",
					"role": "assistant",
					"content": []map[string]any{{
						"type": "output_text",
						"text": "all done",
					}},
				}},
				"usage": map[string]any{"input_tokens": 10, "output_tokens": 5},
			},
		})
		_, _ = fmt.Fprintf(responseWriter, "data: %s\n\n", payload)
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer server.Close()

	writeConfig(fixture, fmt.Sprintf(`model = "local/test"

[providers.local]
protocol = "openai-responses"
base_url = %q
api_key_env = "OPENAI_API_KEY"

[models."local/test"]
tool_support = "supported"
context_window = 128000
max_output_tokens = 4096
`, server.URL))

	command := fixture.real("--trust", "PARENT_DELEGATE_TASK")
	command.Env = append(command.Env, "OPENAI_API_KEY=test-key", "TERM=xterm-256color")
	terminal, err := pty.StartWithSize(command, &pty.Winsize{Cols: 100, Rows: 30})
	if err != nil {
		t.Fatal(err)
	}
	var captured strings.Builder
	done := make(chan struct{})
	go func() {
		defer close(done)
		buffer := make([]byte, 4096)
		for {
			count, readErr := terminal.Read(buffer)
			if count > 0 {
				captured.Write(buffer[:count])
			}
			if readErr != nil {
				return
			}
		}
	}()
	waitErr := command.Wait()
	_ = terminal.Close()
	<-done
	if waitErr != nil {
		t.Fatalf("parent run failed: %v\noutput=%s", waitErr, captured.String())
	}
	outputText := captured.String()
	if !strings.Contains(outputText, "helper: sleep 3") {
		t.Fatalf("expected parent status line to show subagent command %q, got:\n%q", "helper: sleep 3", outputText)
	}
}
