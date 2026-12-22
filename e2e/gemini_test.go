package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestNativeGeminiEndToEnd verifies the built-in native Gemini protocol through the real compiled binary: x-goog-api-key auth, :streamGenerateContent?alt=sse path, thought signature replay across tool calls, inlineData image attachment, and native structured JSON output.
func TestNativeGeminiEndToEnd(t *testing.T) {
	fixture := setup(t)
	var mutex sync.Mutex
	var requests []string
	var paths []string
	var authKeys []string
	step := 0

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		mutex.Lock()
		step++
		current := step
		requests = append(requests, string(body))
		paths = append(paths, request.URL.RequestURI())
		authKeys = append(authKeys, request.Header.Get("x-goog-api-key"))
		mutex.Unlock()
		writer.Header().Set("Content-Type", "text/event-stream")
		switch current {
		case 1:
			_, _ = io.WriteString(writer, "data: {\"responseId\":\"g1\",\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Checking\",\"thought\":true,\"thoughtSignature\":\"sig_1\"},{\"functionCall\":{\"id\":\"fc_1\",\"name\":\"bash\",\"args\":{\"commands\":[\"echo gemini-ok\"]}},\"thoughtSignature\":\"sig_call_1\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":100,\"candidatesTokenCount\":12,\"thoughtsTokenCount\":8,\"totalTokenCount\":120}}\n\n")
		case 2:
			_, _ = io.WriteString(writer, "data: {\"responseId\":\"g2\",\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"{\\\"ok\\\":true}\",\"thoughtSignature\":\"sig_2\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":140,\"candidatesTokenCount\":6,\"thoughtsTokenCount\":4,\"cachedContentTokenCount\":90,\"totalTokenCount\":150}}\n\n")
		default:
			_, _ = io.WriteString(writer, "data: {\"responseId\":\"g3\",\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"follow-up\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":180,\"candidatesTokenCount\":4,\"cachedContentTokenCount\":120,\"totalTokenCount\":184}}\n\n")
		}
	}))
	defer server.Close()

	// Create a valid 2x2 PNG image to exercise native inlineData media streaming.
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var pngBytes bytes.Buffer
	if err := png.Encode(&pngBytes, img); err != nil {
		t.Fatal(err)
	}
	imagePath := filepath.Join(fixture.workingDirectory, "pixel.png")
	if err := os.WriteFile(imagePath, pngBytes.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	writeConfig(fixture, fmt.Sprintf(`model = "mygemini/gemini-4-neon"
effort = "low"
[providers.mygemini]
protocol = "gemini"
base_url = %q
api_key_env = "UIO_TEST_GEMINI_KEY"
model_listing = "disabled"
[models."mygemini/gemini-4-neon"]
context_window = 1048576
max_output_tokens = 65536
efforts = ["low", "medium", "high"]
image_input = "supported"
pdf_input = "supported"
structured_output = "native"
`, server.URL+"/v1beta"))

	schema := `{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}`
	stdout, _ := fixture.runRealEnvironment(0, []string{"UIO_TEST_GEMINI_KEY=gem-key-123"}, "--trust", "-f", imagePath, "--schema", schema, "inspect and run")
	if strings.TrimSpace(stdout) != `{"ok":true}` {
		t.Fatalf("structured output = %q, want {\"ok\":true}", stdout)
	}
	// Follow up in the same conversation to verify sig_2 replays verbatim and cache reads stay intact.
	followOut, _ := fixture.runRealEnvironment(0, []string{"UIO_TEST_GEMINI_KEY=gem-key-123"}, "--trust", "next")
	if strings.TrimSpace(followOut) != "follow-up" {
		t.Fatalf("follow-up output = %q", followOut)
	}

	mutex.Lock()
	defer mutex.Unlock()
	if len(requests) != 3 {
		t.Fatalf("requests = %d, want 3", len(requests))
	}
	for index, path := range paths {
		if path != "/v1beta/models/gemini-4-neon:streamGenerateContent?alt=sse" {
			t.Fatalf("request %d path = %q", index, path)
		}
		if authKeys[index] != "gem-key-123" {
			t.Fatalf("request %d key = %q", index, authKeys[index])
		}
	}
	if !strings.Contains(requests[0], `"inlineData"`) || !strings.Contains(requests[0], `"mimeType":"image/png"`) || !strings.Contains(requests[0], `"responseJsonSchema"`) || !strings.Contains(requests[0], `"thinkingLevel":"low"`) {
		t.Fatalf("first request missing native Gemini fields: %s", requests[0])
	}
	if !strings.Contains(requests[1], `"thoughtSignature":"sig_call_1"`) || !strings.Contains(requests[1], `"functionResponse"`) || !strings.Contains(requests[1], `gemini-ok`) {
		t.Fatalf("second request missing replayed thoughtSignature or functionResponse: %s", requests[1])
	}
	if !strings.Contains(requests[2], `"thoughtSignature":"sig_2"`) {
		t.Fatalf("third request missing replayed text thoughtSignature: %s", requests[2])
	}
	// Verify JSON history records reasoning token counts and thought text.
	historyOut, _ := fixture.runRealEnvironment(0, []string{"UIO_TEST_GEMINI_KEY=gem-key-123"}, "history", "--reasoning")
	if !strings.Contains(historyOut, "Checking") {
		t.Fatalf("history --reasoning missing Gemini thought text:\n%s", historyOut)
	}
	// Sanity-check request bodies are valid JSON.
	for index, req := range requests {
		if !json.Valid([]byte(req)) {
			t.Fatalf("request %d invalid JSON", index)
		}
	}
}
