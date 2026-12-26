package e2e

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// writeModelContextConfig writes the fixture's user config.toml with private permissions.
func writeModelContextConfig(t *testing.T, fixture *testFixture, content string) {
	t.Helper()
	configDir := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio")
	if err := os.MkdirAll(configDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

// writeFixtureFile writes content to path with private permissions, creating parent folders as needed.
func writeFixtureFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

// runInDir runs uio in directory with or without UIO_TEST_MODEL stripped and asserts the exit code.
func runInDir(t *testing.T, fixture *testFixture, directory string, code int, realModel bool, arguments ...string) (string, string) {
	t.Helper()
	command := fixture.command(arguments...)
	command.Dir = directory
	if realModel {
		filtered := make([]string, 0, len(command.Env)+1)
		for _, variable := range command.Env {
			if !strings.HasPrefix(variable, "UIO_TEST_MODEL=") {
				filtered = append(filtered, variable)
			}
		}
		command.Env = append(filtered, "UIO_RECORDER_KEY=test-key")
	}
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	got := 0
	if err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			got = exitError.ExitCode()
		} else {
			t.Fatal(err)
		}
	}
	if got != code {
		t.Fatalf("%q in %s exit %d want %d: %s / %s", arguments, directory, got, code, &stdout, &stderr)
	}
	return stdout.String(), stderr.String()
}

// TestSystemRoleAndGlobalMonorepoAgents protects Plan 3 items 1, 2 and 3: fixed harness guidance sits in the system role, global AGENTS.md loads before Git-root and nearest project AGENTS.md in order, root is loaded once when working at the root, and a missing global file changes nothing.
func TestSystemRoleAndGlobalMonorepoAgents(t *testing.T) {
	fixture := setup(t)
	var mutex sync.Mutex
	var captured []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(request.Body).Decode(&body)
		mutex.Lock()
		captured = append(captured, body)
		mutex.Unlock()
		writer.Header().Set("Content-Type", "text/event-stream")
		_, _ = writer.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n"))
	}))
	defer server.Close()

	writeModelContextConfig(t, fixture, fmtConfigChat(server.URL))
	gitInit := exec.Command("git", "init")
	gitInit.Dir = fixture.workingDirectory
	if out, err := gitInit.CombinedOutput(); err != nil {
		t.Fatalf("git init failed: %v %s", err, out)
	}
	writeFixtureFile(t, filepath.Join(fixture.workingDirectory, "AGENTS.md"), "ROOT_MARKER\n")
	serviceDir := filepath.Join(fixture.workingDirectory, "services", "api")
	writeFixtureFile(t, filepath.Join(serviceDir, "AGENTS.md"), "API_MARKER\n")

	// First run without global AGENTS.md at Git root: root file appears once and fixed guidance lives in system role.
	fixture.runReal(0, "--trust", "at root without global")
	mutex.Lock()
	firstRequest := captured[len(captured)-1]
	mutex.Unlock()
	messages, _ := firstRequest["messages"].([]any)
	if len(messages) < 2 {
		t.Fatalf("expected system and user messages, got %v", messages)
	}
	systemText, _ := messages[0].(map[string]any)["content"].(string)
	userText, _ := messages[1].(map[string]any)["content"].(string)
	if !strings.Contains(systemText, "Follow project instructions.") || !strings.Contains(systemText, "Each command starts fresh") || !strings.Contains(systemText, "git apply --recount") {
		t.Fatalf("expected fixed guidance in system message, got %q", systemText)
	}
	if strings.Contains(userText, "Follow project instructions.") || strings.Contains(userText, "Each command starts fresh") {
		t.Fatalf("fixed guidance should not repeat in user message: %q", userText)
	}
	if strings.Count(userText, "ROOT_MARKER") != 1 {
		t.Fatalf("expected ROOT_MARKER once at Git root, got %d in %q", strings.Count(userText, "ROOT_MARKER"), userText)
	}

	// Add global AGENTS.md and run from services/api: global -> root -> services/api in order.
	fixture.run(0, "clear")
	globalAgents := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio", "AGENTS.md")
	writeFixtureFile(t, globalAgents, "GLOBAL_MARKER\n")
	runInDir(t, fixture, serviceDir, 0, true, "--trust", "in api service")
	mutex.Lock()
	apiRequest := captured[len(captured)-1]
	mutex.Unlock()
	apiMessages, _ := apiRequest["messages"].([]any)
	apiUser, _ := apiMessages[1].(map[string]any)["content"].(string)
	globalPos := strings.Index(apiUser, "GLOBAL_MARKER")
	rootPos := strings.Index(apiUser, "ROOT_MARKER")
	apiPos := strings.Index(apiUser, "API_MARKER")
	if globalPos < 0 || rootPos < 0 || apiPos < 0 || globalPos >= rootPos || rootPos >= apiPos {
		t.Fatalf("expected GLOBAL_MARKER < ROOT_MARKER < API_MARKER, got positions %d, %d, %d in %q", globalPos, rootPos, apiPos, apiUser)
	}

	// Status --instructions lists all three sources in order.
	statusOut, _ := runInDir(t, fixture, serviceDir, 0, false, "status", "--instructions", "--json")
	var conv struct {
		Context struct {
			Instructions []string `json:"instructions"`
		} `json:"context"`
	}
	if err := member(statusOut, "conversation", &conv); err != nil {
		t.Fatal(err)
	}
	if len(conv.Context.Instructions) != 3 || !strings.HasSuffix(conv.Context.Instructions[0], "AGENTS.md") || conv.Context.Instructions[1] != "AGENTS.md" || conv.Context.Instructions[2] != "services/api/AGENTS.md" {
		t.Fatalf("unexpected status --instructions list: %v", conv.Context.Instructions)
	}
}

// TestPlainTextToolResultsAllProtocols protects Plan 3 item 5: tool results reach the model as plain text ($ COMMAND ...) on Chat Completions, Responses and Anthropic, while history --events --json preserves the structured result fields.
func TestPlainTextToolResultsAllProtocols(t *testing.T) {
	protocols := []struct {
		name     string
		protocol string
		reply    func(step int) string
		extract  func(body map[string]any) string
	}{
		{
			name:     "openai-chat",
			protocol: "openai-chat",
			reply: func(step int) string {
				if step == 1 {
					return "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"bash\",\"arguments\":\"{\\\"commands\\\":[\\\"printf hi\\\"],\\\"timeout_seconds\\\":null,\\\"verbatim\\\":null}\"}}]},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n"
				}
				return "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n"
			},
			extract: func(body map[string]any) string {
				for _, item := range body["messages"].([]any) {
					msg := item.(map[string]any)
					if msg["role"] == "tool" {
						text, _ := msg["content"].(string)
						return text
					}
				}
				return ""
			},
		},
		{
			name:     "openai-responses",
			protocol: "openai-responses",
			reply: func(step int) string {
				if step == 1 {
					return "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"output\":[{\"type\":\"function_call\",\"id\":\"fc_1\",\"call_id\":\"call_1\",\"name\":\"bash\",\"arguments\":\"{\\\"commands\\\":[\\\"printf hi\\\"],\\\"timeout_seconds\\\":null,\\\"verbatim\\\":null}\"}],\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\n"
				}
				return "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_2\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"id\":\"msg_1\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"done\"}]}],\"usage\":{\"input_tokens\":20,\"output_tokens\":2}}}\n\n"
			},
			extract: func(body map[string]any) string {
				for _, item := range body["input"].([]any) {
					entry := item.(map[string]any)
					if entry["type"] == "function_call_output" {
						text, _ := entry["output"].(string)
						return text
					}
				}
				return ""
			},
		},
		{
			name:     "anthropic",
			protocol: "anthropic",
			reply: func(step int) string {
				if step == 1 {
					return "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"usage\":{\"input_tokens\":10}}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"bash\",\"input\":{}}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"commands\\\":[\\\"printf hi\\\"],\\\"timeout_seconds\\\":null,\\\"verbatim\\\":null}\"}}\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":5}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
				}
				return "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_2\",\"usage\":{\"input_tokens\":20}}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"done\"}}\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
			},
			extract: func(body map[string]any) string {
				for _, item := range body["messages"].([]any) {
					msg := item.(map[string]any)
					blocks, ok := msg["content"].([]any)
					if !ok {
						continue
					}
					for _, raw := range blocks {
						block := raw.(map[string]any)
						if block["type"] == "tool_result" {
							text, _ := block["content"].(string)
							return text
						}
					}
				}
				return ""
			},
		},
	}

	for _, proto := range protocols {
		t.Run(proto.name, func(t *testing.T) {
			fixture := setup(t)
			var mutex sync.Mutex
			step := 0
			var secondBody map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				var body map[string]any
				_ = json.NewDecoder(request.Body).Decode(&body)
				mutex.Lock()
				step++
				current := step
				if current == 2 {
					secondBody = body
				}
				mutex.Unlock()
				writer.Header().Set("Content-Type", "text/event-stream")
				_, _ = writer.Write([]byte(proto.reply(current)))
			}))
			defer server.Close()

			writeModelContextConfig(t, fixture, "model = \"stub/m\"\n[providers.stub]\nprotocol = \""+proto.protocol+"\"\nbase_url = \""+server.URL+"/v1\"\napi_key_env = \"UIO_RECORDER_KEY\"\n[models.\"stub/m\"]\ncontext_window = 64000\nmax_output_tokens = 4096\n")
			fixture.runReal(0, "--trust", "run printf hi")
			if secondBody == nil {
				t.Fatal("expected second request with tool result")
			}
			wireResult := proto.extract(secondBody)
			if strings.HasPrefix(strings.TrimSpace(wireResult), "{") {
				t.Fatalf("expected plain text tool result, got JSON: %q", wireResult)
			}
			if !strings.HasPrefix(wireResult, "$ printf hi (exit 0,") || !strings.Contains(wireResult, "\nhi") {
				t.Fatalf("unexpected plain text tool result: %q", wireResult)
			}

			// Structured fields remain in history --events --json.
			historyOut, _ := fixture.run(0, "history", "--events", "--json")
			var events []struct {
				Kind    string `json:"kind"`
				Payload struct {
					Result struct {
						Status     string `json:"status"`
						ExitCode   *int   `json:"exit_code"`
						Bytes      int    `json:"bytes"`
						DurationMS int64  `json:"duration_ms"`
					} `json:"result"`
				} `json:"payload"`
			}
			if err := member(historyOut, "events", &events); err != nil {
				t.Fatal(err)
			}
			foundResult := false
			for _, event := range events {
				if event.Kind == "tool_result" {
					foundResult = true
					if event.Payload.Result.Status != "completed" || event.Payload.Result.ExitCode == nil || *event.Payload.Result.ExitCode != 0 || event.Payload.Result.Bytes == 0 {
						t.Fatalf("structured fields missing from tool_result event: %+v", event.Payload.Result)
					}
				}
			}
			if !foundResult {
				t.Fatal("missing tool_result event in history")
			}
		})
	}
}

// TestSkillsGrantedAfterNoToolsFirstTurn protects Plan 3 item 7: a conversation started with --no-tools omits skills on turn 1, then adds the skill catalog and command hints to the "Tool access has been granted." notice on turn 2 while keeping turn 1 unchanged.
func TestSkillsGrantedAfterNoToolsFirstTurn(t *testing.T) {
	fixture := setup(t)
	var mutex sync.Mutex
	var requests []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(request.Body).Decode(&body)
		mutex.Lock()
		requests = append(requests, body)
		mutex.Unlock()
		writer.Header().Set("Content-Type", "text/event-stream")
		_, _ = writer.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n"))
	}))
	defer server.Close()

	writeModelContextConfig(t, fixture, fmtConfigChat(server.URL))
	installSkill(t, fixture.workingDirectory, "folded", "folded")

	// Turn 1 without tools: no skill catalog in message 1.
	fixture.runReal(0, "--no-tools", "just answer")
	mutex.Lock()
	firstMessages := requests[0]["messages"].([]any)
	mutex.Unlock()
	turn1User, _ := firstMessages[1].(map[string]any)["content"].(string)
	if strings.Contains(turn1User, "[folded]") {
		t.Fatalf("turn 1 with --no-tools should omit skills: %q", turn1User)
	}

	// Turn 2 with tools enabled: turn 1 prefix stays identical, turn 2 grants tools and includes the skill catalog, and /skill:folded works.
	fixture.runReal(0, "--trust", "/skill:folded now use tools")
	mutex.Lock()
	secondMessages := requests[1]["messages"].([]any)
	mutex.Unlock()
	turn1Replayed, _ := secondMessages[1].(map[string]any)["content"].(string)
	if turn1Replayed != turn1User {
		t.Fatalf("cached prefix changed between turns:\nwas: %q\nnow: %q", turn1User, turn1Replayed)
	}
	turn2User, _ := secondMessages[len(secondMessages)-1].(map[string]any)["content"].(string)
	if !strings.Contains(turn2User, "Tool access has been granted.") || !strings.Contains(turn2User, "[folded](.agents/skills/folded/SKILL.md)") || !strings.Contains(turn2User, "Non-exhaustive list of available Bash commands:") {
		t.Fatalf("expected granted tools notice with skills and hints, got %q", turn2User)
	}
}

// TestChangedAgentsStatusAndRefresh protects Plan 3 item 9: uio status reports AGENTS.md as unchanged, changed and missing without printing its text, and uio status --refresh appends the new text after history on the next prompt while keeping the earlier prefix unchanged.
func TestChangedAgentsStatusAndRefresh(t *testing.T) {
	fixture := setup(t)
	var mutex sync.Mutex
	var requests []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(request.Body).Decode(&body)
		mutex.Lock()
		requests = append(requests, body)
		mutex.Unlock()
		writer.Header().Set("Content-Type", "text/event-stream")
		_, _ = writer.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n"))
	}))
	defer server.Close()

	writeModelContextConfig(t, fixture, fmtConfigChat(server.URL))
	agentsPath := filepath.Join(fixture.workingDirectory, "AGENTS.md")
	writeFixtureFile(t, agentsPath, "ORIGINAL_SECRET_RULE\n")

	fixture.runReal(0, "--trust", "first turn")

	// Unchanged right after capture, and text is never shown.
	statusOut, _ := fixture.run(0, "status")
	if !strings.Contains(statusOut, "Instructions: AGENTS.md (unchanged)") || strings.Contains(statusOut, "ORIGINAL_SECRET_RULE") {
		t.Fatalf("unexpected unchanged status output: %q", statusOut)
	}

	// Edit AGENTS.md: status reports changed without printing the file's text.
	writeFixtureFile(t, agentsPath, "UPDATED_SECRET_RULE\n")
	statusChanged, _ := fixture.run(0, "status")
	if !strings.Contains(statusChanged, "Instructions: AGENTS.md (changed)") || strings.Contains(statusChanged, "UPDATED_SECRET_RULE") {
		t.Fatalf("unexpected changed status output: %q", statusChanged)
	}

	// Refresh queues the updated text without changing the prefix.
	refreshOut, _ := fixture.run(0, "status", "--refresh")
	if !strings.Contains(refreshOut, "Refreshed instructions") || strings.Contains(refreshOut, "UPDATED_SECRET_RULE") {
		t.Fatalf("unexpected refresh output: %q", refreshOut)
	}
	statusAfterRefresh, _ := fixture.run(0, "status")
	if !strings.Contains(statusAfterRefresh, "Instructions: AGENTS.md (unchanged)") {
		t.Fatalf("expected unchanged after refresh, got %q", statusAfterRefresh)
	}

	// Next prompt keeps the earlier messages identical and appends the refreshed instructions before the new prompt.
	fixture.runReal(0, "--trust", "second turn")
	mutex.Lock()
	req1 := requests[0]["messages"].([]any)
	req2 := requests[1]["messages"].([]any)
	mutex.Unlock()
	if req1[0].(map[string]any)["content"] != req2[0].(map[string]any)["content"] || req1[1].(map[string]any)["content"] != req2[1].(map[string]any)["content"] {
		t.Fatalf("prefix changed after refresh:\nreq1=%v\nreq2=%v", req1[:2], req2[:2])
	}
	var tail strings.Builder
	for _, item := range req2[2:] {
		if text, ok := item.(map[string]any)["content"].(string); ok {
			tail.WriteString(text)
			tail.WriteString("\n")
		}
	}
	if !strings.Contains(tail.String(), "UPDATED_SECRET_RULE") || !strings.Contains(tail.String(), "replace") {
		t.Fatalf("expected refreshed instructions notice in tail, got %q", tail.String())
	}

	// Removing AGENTS.md reports missing.
	if err := os.Remove(agentsPath); err != nil {
		t.Fatal(err)
	}
	statusMissing, _ := fixture.run(0, "status")
	if !strings.Contains(statusMissing, "Instructions: AGENTS.md (missing)") {
		t.Fatalf("expected missing status, got %q", statusMissing)
	}
}

// fmtConfigChat returns a minimal user config pointing to a local OpenAI Chat Completions test server.
func fmtConfigChat(serverURL string) string {
	return "model = \"stub/m\"\n[providers.stub]\nprotocol = \"openai-chat\"\nbase_url = \"" + serverURL + "/v1\"\napi_key_env = \"UIO_RECORDER_KEY\"\n[models.\"stub/m\"]\ncontext_window = 64000\nmax_output_tokens = 4096\n"
}
