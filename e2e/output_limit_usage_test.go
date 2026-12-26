package e2e

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestOutputLimitKeepsUsage protects the accounting of an answer that stopped at the output limit: the provider bills it, so its token counts are recorded for every protocol, and an answer without counts stays unknown.
func TestOutputLimitKeepsUsage(t *testing.T) {
	for _, test := range []struct{ name, protocol, stream string }{
		{"responses", "openai-responses", `data: {"type":"response.incomplete","response":{"incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":10,"output_tokens":50}}}`},
		{"chat", "openai-chat", "data: {\"id\":\"a\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"cut\"},\"finish_reason\":\"length\"}]}\n\ndata: {\"id\":\"a\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":50}}\n\ndata: [DONE]"},
		{"anthropic", "anthropic", "data: {\"type\":\"message_start\",\"message\":{\"id\":\"a\",\"usage\":{\"input_tokens\":4,\"cache_read_input_tokens\":6,\"cache_creation_input_tokens\":0,\"output_tokens\":1}}}\n\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\"},\"usage\":{\"output_tokens\":50}}\n\ndata: {\"type\":\"message_stop\"}"},
		{"gemini", "gemini", `data: {"candidates":[{"content":{"parts":[{"text":"cut"}]},"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":50}}`},
		{"unknown", "gemini", `data: {"candidates":[{"content":{"parts":[{"text":"cut"}]},"finishReason":"MAX_TOKENS"}]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := setup(t)
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				writer.Header().Set("Content-Type", "text/event-stream")
				_, _ = writer.Write([]byte(test.stream + "\n\n"))
			}))
			defer server.Close()
			writeConfig(fixture, fmt.Sprintf("model = \"local/model\"\n[providers.local]\nprotocol = %q\nbase_url = %q\napi_key_env = \"UIO_RECORDER_KEY\"\n[models.\"local/model\"]\ncontext_window = 32768\nmax_output_tokens = 1024\nefforts = []\n", test.protocol, server.URL+"/v1"))
			fixture.runReal(4, "--tools=off", "hello")
			var input, output *int64
			if err := fixture.database().QueryRow(`SELECT input_tokens,output_tokens FROM provider_attempts ORDER BY rowid DESC LIMIT 1`).Scan(&input, &output); err != nil {
				t.Fatal(err)
			}
			if test.name == "unknown" {
				if input != nil || output != nil {
					t.Fatal("missing counts were guessed:", input, output)
				}
				return
			}
			if input == nil || output == nil || *input != 10 || *output != 50 {
				t.Fatal("the counts of the stopped answer are lost:", input, output)
			}
		})
	}
}
