package e2e

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// listingServer answers /models with body, the way a self-hosted server lists its models, and refuses every other path so a test notices an unexpected request.
func listingServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/v1/models" {
			t.Error("unexpected request", request.URL.Path)
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = writer.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

// TestCustomProviderFromOneSettingsWrite protects setting up a custom endpoint from the CLI alone: a partial record is refused with the fields it still needs, one multi-pair write creates it, its fields are explained before and after it exists, and the model list shows the window the server states without a model record.
func TestCustomProviderFromOneSettingsWrite(t *testing.T) {
	fixture := setup(t)
	server := listingServer(t, `{"object":"list","data":[{"id":"served","object":"model","owned_by":"vllm","max_model_len":32768},{"id":"plain","object":"model"}]}`)
	_, stderr := fixture.run(2, "settings", "set", "providers.local.protocol", "openai-chat")
	if !strings.Contains(stderr, "provider local is missing base_url") || !strings.Contains(stderr, "uio settings set providers.local.base_url") {
		t.Fatal(stderr)
	}
	output, _ := fixture.run(0, "settings", "get", "providers.local.base_url")
	if !strings.Contains(output, "appends /chat/completions") || !strings.Contains(output, "providers.local does not exist yet") || !strings.Contains(output, "example: uio settings set providers.local.base_url http://localhost:8000/v1") {
		t.Fatal(output)
	}
	output, _ = fixture.run(0, "settings", "set", "providers.local.protocol", "openai-chat", "providers.local.base_url", server.URL+"/v1", "providers.local.api_key_env", "")
	if !strings.Contains(output, "providers.local.protocol = openai-chat") || !strings.Contains(output, "providers.local.base_url = "+server.URL+"/v1") {
		t.Fatal(output)
	}
	output, _ = fixture.run(0, "settings", "get", "providers.local.base_url")
	if strings.Contains(output, "does not exist yet") {
		t.Fatal(output)
	}
	output, _ = fixture.run(0, "models", "local", "--json")
	var listed []struct {
		Model   string `json:"model"`
		Context int64  `json:"context_window"`
	}
	if err := member(output, "models", &listed); err != nil || len(listed) != 2 || listed[1].Model != "local/served" || listed[1].Context != 32768 || listed[0].Context != 0 {
		t.Fatal(output, err)
	}
	output, _ = fixture.run(0, "models", "local")
	if !strings.Contains(output, "provider list") || !strings.Contains(output, `uio settings set 'models."local/plain".context_window' TOKENS`) {
		t.Fatal(output)
	}
	output, _ = fixture.run(0, "models", "refresh", "local")
	if strings.TrimSpace(output) != "local: installed" {
		t.Fatal(output)
	}
}

// TestModelListProblemsSayWhatToDo protects the messages of a provider whose list cannot be fetched: listing names the reason and the refresh command, refresh of an unknown provider suggests the nearest name, and a cache folder other users could write to names the folder and the chmod that fixes it.
func TestModelListProblemsSayWhatToDo(t *testing.T) {
	fixture := setup(t)
	down := httptest.NewServer(http.NotFoundHandler())
	address := down.URL
	down.Close()
	fixture.run(0, "settings", "set", "providers.down.protocol", "openai-chat", "providers.down.base_url", address+"/v1")
	_, stderr := fixture.run(0, "models", "down")
	if !strings.Contains(stderr, "down has no saved model list: model metadata transport failed") || !strings.Contains(stderr, `uio models refresh down`) {
		t.Fatal(stderr)
	}
	_, stderr = fixture.run(2, "models", "refresh", "dwon")
	if !strings.Contains(stderr, "did you mean down?") {
		t.Fatal(stderr)
	}
	server := listingServer(t, `{"data":[{"id":"served","max_model_len":4096}]}`)
	fixture.run(0, "settings", "set", "providers.down.base_url", server.URL+"/v1")
	folder := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio")
	if err := os.Chmod(folder, 0755); err != nil {
		t.Fatal(err)
	}
	output, _ := fixture.run(1, "models", "refresh", "down")
	if !strings.Contains(output, "model cache folder "+folder+" must be private; run: chmod 700 "+folder) {
		t.Fatal(output)
	}
}

// TestSettingsDescribeAndSuggestions protects finding a setting without knowing its name: the described list groups keys with their purpose, --all adds the record fields, a misspelled key or command names the nearest one, and get ends with an example write.
func TestSettingsDescribeAndSuggestions(t *testing.T) {
	fixture := setup(t)
	output, _ := fixture.run(0, "settings", "describe")
	for _, want := range []string{"Top level:", "limits:", "max_steps = 0", "Most provider requests one prompt may make; 0 means no limit.", "retention.inactive_days = 30"} {
		if !strings.Contains(output, want) {
			t.Fatal(want, output)
		}
	}
	if strings.Contains(output, "providers.NAME") {
		t.Fatal(output)
	}
	output, _ = fixture.run(0, "settings", "describe", "--all")
	if !strings.Contains(output, "providers.NAME.base_url") || !strings.Contains(output, "models.NAME.context_window") {
		t.Fatal(output)
	}
	_, stderr := fixture.run(2, "settings", "get", "limits.max_step")
	if !strings.Contains(stderr, `unknown setting "limits.max_step"; did you mean limits.max_steps?`) {
		t.Fatal(stderr)
	}
	_, stderr = fixture.run(2, "settings", "set", "output.theme", "blue")
	if !strings.Contains(stderr, "dark, light or plain") {
		t.Fatal(stderr)
	}
	output, _ = fixture.run(0, "settings", "get", "tools.executable_hints")
	if !strings.Contains(output, "example: uio settings set tools.executable_hints git,gh") {
		t.Fatal(output)
	}
	_, stderr = fixture.run(2, "help", "stauts")
	if !strings.Contains(stderr, "did you mean status?") {
		t.Fatal(stderr)
	}
	output, _ = fixture.run(0, "help")
	if !strings.Contains(output, "Topics (uio help TOPIC):") || !strings.Contains(output, "exit-codes") {
		t.Fatal(output)
	}
	output, _ = fixture.run(0, "help", "exit-codes")
	if !strings.Contains(output, "130") {
		t.Fatal(output)
	}
}
