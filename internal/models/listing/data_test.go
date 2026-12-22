package listing

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestProviderMetadataNormalization protects the translation of each provider family's listing into cached record fields: units, price conversion, effort levels, the unknown-price sentinel and the fields that must stay absent.
func TestProviderMetadataNormalization(t *testing.T) {
	for _, testCase := range []struct {
		name, provider, protocol, profile, body string
		fields                                  map[string]string
	}{
		{"list", "openai", "openai-responses", "api", `{"data":[{"id":"namespace/new:tag"}]}`, map[string]string{}},
		{"router-lifetimes", "openrouter", "openai-chat", "routed", `{"data":[{"id":"anthropic/claude-sonnet-5.5","pricing":{"input_cache_write":"0.0000025","input_cache_write_1h":"0.000004"}}]}`, map[string]string{"cache_write_price": "2.5", "cache_write_1h_price": "4"}},
		{"router-variable-price", "openrouter", "openai-chat", "routed", `{"data":[{"id":"router","context_length":16000,"pricing":{"prompt":"-1","completion":"0"}}]}`, map[string]string{"context_window": "16000", "output_price": "0"}},
		{"router", "openrouter", "openai-chat", "routed", `{"data":[{"id":"vendor/new:free","context_length":16000,"top_provider":{"context_length":12000,"max_completion_tokens":2048},"pricing":{"prompt":"0","completion":"0.000002","input_cache_read":"0"},"supported_parameters":["tools","reasoning"]}]}`, map[string]string{"context_window": "12000", "max_output_tokens": "2048", "input_price": "0", "output_price": "2", "cache_read_price": "0", "tool_support": `"supported"`}},
		{"anthropic", "anthropic", "anthropic", "api", `{"data":[{"id":"new","max_input_tokens":32000,"max_tokens":4096,"capabilities":{"effort":{"supported":true,"low":{"supported":true},"high":{"supported":true}},"thinking":{"supported":true,"types":{"adaptive":{"supported":true}}}}}]}`, map[string]string{"context_window": "32000", "max_output_tokens": "4096", "efforts": `["low","high"]`, "effort_map": "{}", "thinking": `"adaptive"`, "pdf_input": `"supported"`}},
		{"anthropic-images", "anthropic", "anthropic", "api", `{"data":[{"id":"new","capabilities":{"image_input":{"supported":true}}}]}`, map[string]string{"image_input": `"supported"`, "pdf_input": `"supported"`}},
		{"router-images", "openrouter", "openai-chat", "routed", `{"data":[{"id":"vendor/seeing:free","architecture":{"input_modalities":["text","image","file"]}}]}`, map[string]string{"image_input": `"supported"`, "pdf_input": `"supported"`}},
		{"router-text", "openrouter", "openai-chat", "routed", `{"data":[{"id":"vendor/reading:free","architecture":{"input_modalities":["text"]}}]}`, map[string]string{"image_input": `"unsupported"`, "pdf_input": `"unsupported"`}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path != "/models" {
					t.Error(request.URL.Path)
				}
				if _, err := writer.Write([]byte(testCase.body)); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			generation, err := Fetch(context.Background(), Source{Provider: testCase.provider, URL: server.URL, Protocol: testCase.protocol, Profile: testCase.profile, Listing: testCase.provider}, "", nil)
			if err != nil || len(generation.Models) != 1 {
				t.Fatal(generation, err)
			}
			if len(generation.Models[0].Fields) != len(testCase.fields) {
				t.Fatal(generation.Models[0].Fields)
			}
			for field, want := range testCase.fields {
				if string(generation.Models[0].Fields[field]) != want {
					t.Fatal(field, string(generation.Models[0].Fields[field]), want)
				}
			}
		})
	}
}

// TestDeployedLimitsFromSelfHostedListings protects which fields of a self-hosted server's listing become limits: max_model_len, the window vLLM and oMLX were started with, sets both limits on either protocol, while a trained window such as llama.cpp's n_ctx_train and listings without a window leave the limits unknown.
func TestDeployedLimitsFromSelfHostedListings(t *testing.T) {
	for _, testCase := range []struct {
		file, protocol string
		models         int
		window         string
	}{
		{"omlx-openai.json", "openai-chat", 4, "262144"},
		{"omlx-anthropic.json", "anthropic", 4, "262144"},
		{"vllm.json", "openai-chat", 1, "32768"},
		{"llamacpp.json", "openai-chat", 1, ""},
		{"ollama.json", "openai-chat", 1, ""},
		{"lmstudio.json", "openai-chat", 1, ""},
	} {
		t.Run(testCase.file, func(t *testing.T) {
			body, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "model-listings", testCase.file))
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) { _, _ = writer.Write(body) }))
			defer server.Close()
			generation, err := Fetch(context.Background(), Source{Provider: "local", URL: server.URL, Protocol: testCase.protocol, Profile: "custom"}, "", nil)
			if err != nil || len(generation.Models) != testCase.models {
				t.Fatal(generation, err)
			}
			for _, model := range generation.Models {
				if testCase.window == "" {
					if len(model.Fields) != 0 {
						t.Fatal(model.ID, model.Fields)
					}
					continue
				}
				if len(model.Fields) != 2 || string(model.Fields["context_window"]) != testCase.window || string(model.Fields["max_output_tokens"]) != testCase.window {
					t.Fatal(model.ID, model.Fields)
				}
			}
		})
	}
	// The same field from a shipped endpoint is not read: only a custom endpoint describes its own deployment.
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = writer.Write([]byte(`{"data":[{"id":"model","max_model_len":1000}]}`))
	}))
	defer server.Close()
	generation, err := Fetch(context.Background(), Source{Provider: "openai", URL: server.URL, Protocol: "openai-responses", Profile: "api"}, "", nil)
	if err != nil || len(generation.Models[0].Fields) != 0 {
		t.Fatal(generation, err)
	}
}

// TestGeminiNativeListing protects the Gemini listing: it is read from the native listing beside the compatible base URL, with the key in Google's header and the page token followed, and it keeps only models that answer generateContent, named by their bare ID. A speech model that lists more output than input gets its output bounded by the window.
func TestGeminiNativeListing(t *testing.T) {
	first, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "model-listings", "gemini.json"))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/v1beta/models" || request.Header.Get("x-goog-api-key") != "key" || request.Header.Get("Authorization") != "" {
			t.Error(request.URL.Path, request.Header)
		}
		if request.URL.Query().Get("pageToken") == "second-page" {
			_, _ = writer.Write([]byte(`{"models":[{"name":"models/gemini-4-neon","inputTokenLimit":1048576,"outputTokenLimit":65536,"supportedGenerationMethods":["generateContent"]}]}`))
			return
		}
		_, _ = writer.Write(first)
	}))
	defer server.Close()
	generation, err := Fetch(context.Background(), Source{Provider: "gemini", URL: server.URL + "/v1beta/openai", Protocol: "openai-chat", Profile: "api", Listing: "gemini"}, "key", nil)
	if err != nil || len(generation.Models) != 3 {
		t.Fatal(generation, err)
	}
	want := map[string][2]string{"gemini-2.5-flash-preview-tts": {"8192", "8192"}, "gemini-3.1-flash-lite": {"1048576", "65536"}, "gemini-4-neon": {"1048576", "65536"}}
	for _, model := range generation.Models {
		limits, ok := want[model.ID]
		if !ok || string(model.Fields["context_window"]) != limits[0] || string(model.Fields["max_output_tokens"]) != limits[1] {
			t.Fatal(model.ID, model.Fields)
		}
	}
}

// TestRejectedMetadataAndCredentialRedirect protects the refusal of malformed, ambiguous or oversized provider metadata, and checks that a redirect never carries the account key to another host.
func TestRejectedMetadataAndCredentialRedirect(t *testing.T) {
	for _, body := range []string{`{}`, `{"data":null}`, `{"data":[{"id":""}]}`, `{"data":[],"has_more":true}`, `{"data":[],"data":[{"id":"x"}]}`, `{"data":[],"ignored":` + strings.Repeat("[", 25) + "0" + strings.Repeat("]", 25) + "}"} {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) { _, _ = writer.Write([]byte(body)) }))
		_, err := Fetch(context.Background(), Source{Provider: "openrouter", URL: server.URL, Protocol: "openai-chat", Profile: "routed", Listing: "openrouter"}, "", nil)
		server.Close()
		if err == nil {
			t.Fatal("accepted", body)
		}
	}
	called := false
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer destination.Close()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, destination.URL, http.StatusFound)
	}))
	defer server.Close()
	_, err := Fetch(context.Background(), Source{Provider: "test", URL: server.URL, Protocol: "openai-chat", Profile: "custom"}, "secret", nil)
	if err == nil || called || strings.Contains(err.Error(), "secret") {
		t.Fatal(err, called)
	}
}

// TestCachePublicationIsolationAndOfflineRead protects the cache rules: reading never creates storage, a cache is only visible to its own source, an older observation never replaces a newer one, and a symlinked cache file is neither followed nor replaced.
func TestCachePublicationIsolationAndOfflineRead(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "private")
	source := Source{Provider: "test", URL: "https://example.invalid/v1", Protocol: "openai-chat", Profile: "custom"}
	if cached, err := Read(folder, source); err != nil || cached != nil {
		t.Fatal(cached, err)
	}
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Fatal("read created folder", err)
	}
	generation := Generation{Version: 1, Source: source, Observed: time.Now().UTC(), Models: []Model{{ID: "new", Fields: map[string]json.RawMessage{"context_window": json.RawMessage(`8192`)}}}}
	if err := Write(context.Background(), folder, generation, ""); err != nil {
		t.Fatal(err)
	}
	loaded, err := Read(folder, source)
	if err != nil || len(loaded.Models) != 1 {
		t.Fatal(loaded, err)
	}
	other := source
	other.URL = "https://other.invalid/v1"
	if cached, err := Read(folder, other); err != nil || cached != nil {
		t.Fatal("crossed endpoint", cached, err)
	}
	old := generation
	old.Observed = old.Observed.Add(-time.Hour)
	if err := Write(context.Background(), folder, old, ""); err == nil {
		t.Fatal("overwrote newer observation")
	}
	if err := os.Remove(Path(folder, source)); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, []byte("private secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, Path(folder, source)); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(folder, source); err == nil {
		t.Fatal("followed symlink")
	}
	if err := Write(context.Background(), folder, generation, ""); err == nil {
		t.Fatal("replaced symlink")
	}
	content, err := os.ReadFile(target)
	if err != nil || string(content) != "private secret" {
		t.Fatal(string(content), err)
	}
}

// TestBadEntriesAreSkipped protects a listing with one bad entry: a repeated ID, a limit of zero or below and an unreadable price each skip their own entry with a reason, the other entries still refresh, and an output limit above the window is lowered to the window.
func TestBadEntriesAreSkipped(t *testing.T) {
	body := `{"data":[{"id":"good","context_length":8192,"top_provider":{"max_completion_tokens":16384}},{"id":"good"},{"id":"zero","context_length":0},{"id":"negative","context_length":-1},{"id":"price","pricing":{"prompt":"NaN"}}]}`
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) { _, _ = writer.Write([]byte(body)) }))
	defer server.Close()
	generation, err := Fetch(context.Background(), Source{Provider: "openrouter", URL: server.URL, Protocol: "openai-chat", Profile: "routed", Listing: "openrouter"}, "", nil)
	if err != nil || len(generation.Models) != 1 || generation.Models[0].ID != "good" || len(generation.Skipped) != 4 {
		t.Fatal(generation, err)
	}
	if output := string(generation.Models[0].Fields["max_output_tokens"]); output != "8192" {
		t.Fatal("output limit above the window:", output)
	}
}

// TestSameOriginRedirectAndTransportCause protects how a listing download reaches its server: a permanent redirect to another path on the same server is followed, and a failure names its cause, such as a refused certificate, without the key.
func TestSameOriginRedirectAndTransportCause(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/old/models" {
			http.Redirect(writer, request, "/new/models", http.StatusPermanentRedirect)
			return
		}
		if request.Header.Get("Authorization") != "Bearer secret-key" {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = writer.Write([]byte(`{"data":[{"id":"moved","max_model_len":4096}]}`))
	}))
	defer server.Close()
	generation, err := Fetch(context.Background(), Source{Provider: "test", URL: server.URL + "/old", Protocol: "openai-chat", Profile: "custom"}, "secret-key", nil)
	if err != nil || len(generation.Models) != 1 || string(generation.Models[0].Fields["context_window"]) != "4096" {
		t.Fatal(generation, err)
	}
	secure := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer secure.Close()
	_, err = Fetch(context.Background(), Source{Provider: "test", URL: secure.URL, Protocol: "openai-chat", Profile: "custom"}, "secret-key", nil)
	if err == nil || !strings.Contains(err.Error(), "certificate") || strings.Contains(err.Error(), "secret-key") {
		t.Fatal(err)
	}
}
