//go:build uio_test

package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// TestProviderSetupDefaultModelKeyCommandAndFreshModelsCache verifies Plan 1 Items 1, 2, and 3 end to end: auto-selecting a provider from credentials with doctor matching it, authenticating a request via api_key_command without leaking failure output, and uio models serving fresh caches without network requests.
func TestProviderSetupDefaultModelKeyCommandAndFreshModelsCache(t *testing.T) {
	// 1. Default model from credentials + doctor agreement.
	fixture := setup(t)
	out, _ := fixture.runRealEnvironment(0, []string{"OPENAI_API_KEY=", "ANTHROPIC_API_KEY=sk-ant-demo", "GEMINI_API_KEY=", "OPENROUTER_API_KEY="}, "doctor")
	if !strings.Contains(out, "Model: anthropic/claude-sonnet-5-6") || !strings.Contains(out, "ANTHROPIC_API_KEY") {
		t.Fatalf("doctor did not report credential-chosen anthropic model:\n%s", out)
	}
	previewOut, _ := fixture.runRealEnvironment(0, []string{"OPENAI_API_KEY=", "ANTHROPIC_API_KEY=sk-ant-demo", "GEMINI_API_KEY=", "OPENROUTER_API_KEY="}, "--dry-run", "hello")
	if !strings.Contains(previewOut, "anthropic/claude-sonnet-5-6") {
		t.Fatalf("prompt --dry-run did not choose anthropic/claude-sonnet-5-6:\n%s", previewOut)
	}

	// 2. api_key_command authenticates a request and never leaks failing command output.
	var receivedAuth atomic.Value
	var modelListCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		receivedAuth.Store(request.Header.Get("Authorization"))
		if request.URL.Path == "/v1/models" {
			modelListCalls.Add(1)
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write([]byte(`{"data":[{"id":"demo-model","max_model_len":32768}]}`))
			return
		}
		writer.Header().Set("Content-Type", "text/event-stream")
		_, _ = writer.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}],\"usage\":{\"input_tokens\":5,\"output_tokens\":2}}}\n\n"))
	}))
	defer server.Close()

	keyFixture := setup(t)
	writeConfig(keyFixture, fmt.Sprintf(`model = "local/demo-model"
[providers.local]
protocol = "openai-responses"
base_url = %q
api_key_command = "printf 'cmd-secret-token\\n'"
[models."local/demo-model"]
context_window = 32768
max_output_tokens = 4096
`, server.URL+"/v1"))

	stdout, _ := keyFixture.runReal(0, "--no-tools", "hello")
	if strings.TrimSpace(stdout) != "ok" {
		t.Fatalf("unexpected response: %q", stdout)
	}
	if auth, _ := receivedAuth.Load().(string); auth != "Bearer cmd-secret-token" {
		t.Fatalf("expected Authorization Bearer cmd-secret-token, got %q", auth)
	}

	// 3. uio models refreshes once when cache is missing, then serves fresh cache with zero HTTP calls.
	keyFixture.runReal(0, "models", "local")
	if calls := modelListCalls.Load(); calls != 1 {
		t.Fatalf("expected 1 initial /v1/models call, got %d", calls)
	}
	keyFixture.runReal(0, "models", "local")
	if calls := modelListCalls.Load(); calls != 1 {
		t.Fatalf("expected fresh cache to make 0 extra /v1/models calls, got %d total", calls)
	}

	// Failing api_key_command exits 10 without leaking stdout/stderr.
	badKeyFixture := setup(t)
	writeConfig(badKeyFixture, fmt.Sprintf(`model = "local/demo-model"
[providers.local]
protocol = "openai-responses"
base_url = %q
api_key_command = "echo DO_NOT_LEAK_OUT; echo DO_NOT_LEAK_ERR >&2; exit 3"
[models."local/demo-model"]
context_window = 32768
max_output_tokens = 4096
`, server.URL+"/v1"))
	_, stderr := badKeyFixture.runReal(10, "--no-tools", "hello")
	if strings.Contains(stderr, "DO_NOT_LEAK_OUT") || strings.Contains(stderr, "DO_NOT_LEAK_ERR") {
		t.Fatalf("failing api_key_command leaked output: %s", stderr)
	}
}

// TestCommandOutputHidesTheResolvedKey protects a key that uio got from api_key_command: a command that prints its source must not store it or send it to the model, although the key has no known prefix and no variable holds it.
func TestCommandOutputHidesTheResolvedKey(t *testing.T) {
	fixture := setup(t)
	keyFile := filepath.Join(filepath.Dir(fixture.workingDirectory), "key")
	if err := os.WriteFile(keyFile, []byte("plain-demo-credential\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	results := make(chan string, 8)
	server := newChatServer(t, func(count int, _, last string) chatReply {
		if count == 1 {
			return chatReply{commands: []string{fmt.Sprintf("cat %q", keyFile)}}
		}
		results <- last
		return chatReply{text: "done"}
	})
	writeConfig(fixture, fmt.Sprintf(`model = "local/demo-model"
[providers.local]
protocol = "openai-chat"
base_url = %q
api_key_command = "cat '%s'"
[models."local/demo-model"]
context_window = 32768
max_output_tokens = 4096
[sandbox]
enabled = false
`, server.server.URL, keyFile))
	fixture.runReal(0, "--trust", "show the file")
	if result := <-results; strings.Contains(result, "plain-demo-credential") || !strings.Contains(result, "[redacted local API key]") {
		t.Fatal(result)
	}
	var stored int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM events WHERE payload_json LIKE '%plain-demo-credential%'`).Scan(&stored); err != nil || stored != 0 {
		t.Fatal("the key was stored:", stored, err)
	}
}

// TestOIUDiscoveryEndToEnd verifies automatic oiu discovery end to end: with ~/Library/Application Support/oiu/endpoint.json and no other credentials, uio "hello" reaches the test server on the named socket, uio models lists its models, uio doctor reports the discovery file and endpoint, cloud credentials take precedence, a missing file gives no error, and an unknown version is refused.
func TestOIUDiscoveryEndToEnd(t *testing.T) {
	// Keep the socket path short so macOS accepts it within the 103-byte sun_path limit.
	socketDir, err := os.MkdirTemp("", "uio-oiu-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	socketPath := filepath.Join(socketDir, "oiu.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}

	var chatRequests atomic.Int32
	var receivedModel atomic.Value
	var receivedCacheKey atomic.Value
	server := http.Server{Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/v1/models":
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write([]byte(`{"object":"list","data":[{"id":"qwen-local","object":"model","max_model_len":65536}]}`))
		case "/v1/chat/completions":
			body, _ := io.ReadAll(request.Body)
			var payload map[string]any
			if json.Unmarshal(body, &payload) == nil {
				if model, ok := payload["model"].(string); ok {
					receivedModel.Store(model)
				}
				if key, ok := payload["prompt_cache_key"].(string); ok {
					receivedCacheKey.Store(key)
				}
			}
			chatRequests.Add(1)
			writer.Header().Set("Content-Type", "text/event-stream")
			_, _ = writer.Write([]byte("data: {\"id\":\"cmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello from oiu\"},\"finish_reason\":null}]}\n\n"))
			_, _ = writer.Write([]byte("data: {\"id\":\"cmpl-1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":3,\"total_tokens\":13}}\n\n"))
			_, _ = writer.Write([]byte("data: [DONE]\n\n"))
		default:
			http.NotFound(writer, request)
		}
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	// Helper running the real binary without UIO_TEST_OIU_ENDPOINT so it reads HOME/Library/Application Support/oiu/endpoint.json directly.
	runWithHome := func(fixture *testFixture, home string, extraEnv []string, wantCode int, args ...string) (string, string) {
		t.Helper()
		command := fixture.real(args...)
		filtered := make([]string, 0, len(command.Env)+len(extraEnv)+5)
		for _, entry := range command.Env {
			if strings.HasPrefix(entry, "HOME=") || strings.HasPrefix(entry, "UIO_TEST_OIU_ENDPOINT=") ||
				strings.HasPrefix(entry, "OPENAI_API_KEY=") || strings.HasPrefix(entry, "ANTHROPIC_API_KEY=") ||
				strings.HasPrefix(entry, "GEMINI_API_KEY=") || strings.HasPrefix(entry, "OPENROUTER_API_KEY=") {
				continue
			}
			filtered = append(filtered, entry)
		}
		filtered = append(filtered, "HOME="+home, "OPENAI_API_KEY=", "ANTHROPIC_API_KEY=", "GEMINI_API_KEY=", "OPENROUTER_API_KEY=")
		filtered = append(filtered, extraEnv...)
		command.Env = filtered
		var stdout, stderr strings.Builder
		command.Stdout = &stdout
		command.Stderr = &stderr
		runErr := command.Run()
		got := 0
		if runErr != nil {
			if exitError, ok := runErr.(*os.PathError); ok {
				t.Fatal(exitError)
			}
			if exitErr, ok := runErr.(interface{ ExitCode() int }); ok {
				got = exitErr.ExitCode()
			} else {
				t.Fatal(runErr)
			}
		}
		if got != wantCode {
			t.Fatalf("%v exit %d want %d:\nstdout: %s\nstderr: %s", args, got, wantCode, stdout.String(), stderr.String())
		}
		return stdout.String(), stderr.String()
	}

	// 1. Missing discovery file gives no error in doctor or models.
	missingHome := t.TempDir()
	missingFixture := setup(t)
	doctorMissing, _ := runWithHome(missingFixture, missingHome, nil, 0, "doctor")
	if !strings.Contains(doctorMissing, "oiu: not found") {
		t.Fatalf("expected doctor to report missing oiu discovery file:\n%s", doctorMissing)
	}
	modelsMissing, modelsMissingErr := runWithHome(missingFixture, missingHome, nil, 0, "models")
	if strings.Contains(modelsMissing, "oiu/") || modelsMissingErr != "" {
		t.Fatalf("missing oiu file should not cause error or list oiu:\nstdout: %s\nstderr: %s", modelsMissing, modelsMissingErr)
	}

	// 2. Valid discovery file fixture: uio "hello" reaches the socket, uio models lists its models, and doctor reports the endpoint.
	home := t.TempDir()
	discoveryFile := filepath.Join(home, "Library", "Application Support", "oiu", "endpoint.json")
	if err := os.MkdirAll(filepath.Dir(discoveryFile), 0o700); err != nil {
		t.Fatal(err)
	}
	discoveryJSON, _ := json.Marshal(map[string]any{
		"version": 1,
		"socket":  socketPath,
		"apis":    []string{"openai-chat", "openai-responses", "anthropic-messages"},
		"http":    map[string]any{"url": "http://127.0.0.1:11435", "api_key_file": filepath.Join(home, "missing-key")},
	})
	if err := os.WriteFile(discoveryFile, discoveryJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	fixture := setup(t)
	doctorOut, _ := runWithHome(fixture, home, nil, 0, "doctor")
	if !strings.Contains(doctorOut, "  oiu: found\n") {
		t.Fatalf("doctor did not report discovered oiu socket:\n%s", doctorOut)
	}

	promptOut, promptErr := runWithHome(fixture, home, nil, 0, "--no-tools", "hello")
	if strings.TrimSpace(promptOut) != "hello from oiu" {
		t.Fatalf("unexpected prompt stdout: %q (stderr: %s)", promptOut, promptErr)
	}
	if !strings.Contains(promptErr, "using oiu/qwen-local (from oiu discovery)") {
		t.Fatalf("expected auto-selected oiu note on stderr, got: %s", promptErr)
	}
	if chatRequests.Load() != 1 {
		t.Fatalf("expected 1 chat request on socket, got %d", chatRequests.Load())
	}
	if gotModel, _ := receivedModel.Load().(string); gotModel != "qwen-local" {
		t.Fatalf("expected model qwen-local sent to socket, got %q", gotModel)
	}
	if gotKey, _ := receivedCacheKey.Load().(string); gotKey == "" {
		t.Fatal("expected prompt_cache_key sent to oiu socket")
	}

	modelsOut, _ := runWithHome(fixture, home, nil, 0, "models")
	if !strings.Contains(modelsOut, "oiu/qwen-local") || !strings.Contains(modelsOut, "66k") {
		t.Fatalf("uio models did not list oiu/qwen-local with context window:\n%s", modelsOut)
	}

	// Cloud credential takes precedence over oiu.
	doctorCloud, _ := runWithHome(fixture, home, []string{"ANTHROPIC_API_KEY=sk-ant-demo"}, 0, "doctor")
	if !strings.Contains(doctorCloud, "Model: anthropic/claude-sonnet-5-6") {
		t.Fatalf("expected cloud key to take precedence over oiu:\n%s", doctorCloud)
	}

	// A server that does not run gets a short line in the listing of every provider, and the reason when it is named.
	offlineJSON, _ := json.Marshal(map[string]any{"version": 1, "socket": filepath.Join(home, "gone.sock")})
	if err := os.WriteFile(discoveryFile, offlineJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	offlineFixture := setup(t)
	if _, offlineErr := runWithHome(offlineFixture, home, nil, 0, "models"); offlineErr != "oiu is offline\n" {
		t.Fatalf("unexpected note about an offline oiu: %q", offlineErr)
	}
	if _, offlineErr := runWithHome(offlineFixture, home, nil, 0, "models", "oiu"); !strings.Contains(offlineErr, "oiu has no saved model list: cannot connect to the socket ") {
		t.Fatalf("a named offline provider must give the reason: %q", offlineErr)
	}

	// 3. Unknown discovery file version is refused with a message naming the version.
	if err := os.WriteFile(discoveryFile, []byte(`{"version":99,"socket":"`+socketPath+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	badFixture := setup(t)
	_, badPromptErr := runWithHome(badFixture, home, nil, 2, "--no-tools", "hello")
	if !strings.Contains(badPromptErr, "version 99") {
		t.Fatalf("expected prompt refusal naming version 99, got: %s", badPromptErr)
	}
	_, badModelsErr := runWithHome(badFixture, home, nil, 2, "models")
	if !strings.Contains(badModelsErr, "version 99") {
		t.Fatalf("expected models refusal naming version 99, got: %s", badModelsErr)
	}
	badDoctorOut, _ := runWithHome(badFixture, home, nil, 1, "doctor")
	if !strings.Contains(badDoctorOut, "version 99") {
		t.Fatalf("expected doctor failure naming version 99, got:\n%s", badDoctorOut)
	}
}
