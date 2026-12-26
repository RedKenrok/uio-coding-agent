package e2e

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// TestRefreshRequiresValidSettingsWithoutCreatingConversationStorage protects the order of work in models refresh: a malformed settings file fails the command with a usage error that names the TOML problem, prints nothing on standard output and creates no data directory. Unknown flags and extra arguments are refused as well.
func TestRefreshRequiresValidSettingsWithoutCreatingConversationStorage(t *testing.T) {
	fixture := setup(t)
	folder := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio")
	if err := os.MkdirAll(folder, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "config.toml"), []byte("malformed [ secret"), 0600); err != nil {
		t.Fatal(err)
	}
	output, stderr := fixture.run(2, "models", "refresh", "--json")
	if !strings.Contains(output, `"run_started":false`) || !strings.Contains(output, `"cause":"usage"`) || !strings.Contains(stderr, "toml") {
		t.Fatal(output, stderr)
	}
	if _, err := os.Stat(fixture.dataDirectory); !os.IsNotExist(err) {
		t.Fatal("refresh created conversation storage", err)
	}
	fixture.run(2, "models", "refresh", "--model", "fake/echo")
	fixture.run(2, "models", "refresh", "extra")
}

// Editing a model's window or prices applies to the next run without resetting the projection epoch or rewriting stored request segments, while pointing the provider at a different service starts a new epoch because replayed bytes may not be valid there.
func TestSettingsEditsKeepEpochAndEndpointSwitchResets(t *testing.T) {
	fixture := setup(t)
	fakeProvider := delegateRecorder(t, "")
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "--trust", "--tools=off", "first")
	database := fixture.database()
	var firstEpoch int64
	if err := database.QueryRow("SELECT max(id) FROM projection_epochs").Scan(&firstEpoch); err != nil {
		t.Fatal(err)
	}
	var before string
	if err := database.QueryRow("SELECT group_concat(replay_json) FROM request_segments WHERE epoch_id=?", firstEpoch).Scan(&before); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio", "config.toml")
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	updated := strings.ReplaceAll(string(data), "context_window = 1000000", "context_window = 900000\ninput_price = 7\ncache_read_price = 1\noutput_price = 11")
	if err := os.WriteFile(file, []byte(updated), 0600); err != nil {
		t.Fatal(err)
	}
	fixture.runReal(0, "--trust", "--tools=off", "second")
	var epoch int64
	if err := database.QueryRow("SELECT max(id) FROM projection_epochs").Scan(&epoch); err != nil || epoch != firstEpoch {
		t.Fatal("price/limit edit reset epoch", epoch, firstEpoch, err)
	}
	var after string
	if err := database.QueryRow("SELECT group_concat(replay_json) FROM request_segments WHERE epoch_id=? AND ordinal<(SELECT count(*) FROM request_segments WHERE epoch_id=?)-2", firstEpoch, firstEpoch).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatal("price/limit edit rewrote old request segments")
	}
	// Each request is priced with the catalog as it is when its run starts, so the new prices show on the second request only. The recorder reports 100 input tokens of which 60 are cached: 40 uncached at 7, 60 cached at 1 and 10 output tokens at 11 per million.
	output, _ := fixture.runReal(0, "status", "--requests", "-c", fixture.status().ID, "--json")
	var requests []struct {
		Usage usageReportJSON `json:"usage"`
	}
	if err := member(output, "requests", &requests); err != nil || len(requests) != 2 {
		t.Fatal(err, output)
	}
	if requests[0].Usage.Cost != nil || requests[1].Usage.Cost == nil || math.Abs(*requests[1].Usage.Cost-450e-6) > 1e-12 {
		t.Fatal("estimated costs", output)
	}
	other := delegateRecorder(t, "")
	updated = strings.ReplaceAll(updated, fakeProvider.server.URL, other.server.URL)
	if err := os.WriteFile(file, []byte(updated), 0600); err != nil {
		t.Fatal(err)
	}
	fixture.runReal(0, "--trust", "--tools=off", "third")
	if err := database.QueryRow("SELECT max(id) FROM projection_epochs").Scan(&epoch); err != nil || epoch == firstEpoch {
		t.Fatal("service switch reused old epoch", epoch, err)
	}
	var resets int
	if err := database.QueryRow("SELECT count(*) FROM events WHERE kind='projection_reset'").Scan(&resets); err != nil || resets != 1 {
		t.Fatal(resets, err)
	}
}

// TestProviderRefreshOfflineMetadataAndFailureRetention protects model metadata handling. A refresh installs the provider listing without creating conversation storage, settings commands then read it offline, and a listing request happens only when the models command asks for it. A failed refresh reports the HTTP failure and keeps the saved listing, with a warning that the list may be out of date.
func TestProviderRefreshOfflineMetadataAndFailureRetention(t *testing.T) {
	fixture := setup(t)
	// The server runs on its own goroutine, and the uio child process gives the race detector no ordering between it and the test.
	var requests atomic.Int32
	var unavailable atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		if request.URL.Path != "/models" || request.Header.Get("x-api-key") != "" {
			t.Error("unexpected model request", request.URL.Path)
		}
		if unavailable.Load() {
			responseWriter.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = responseWriter.Write([]byte(`{"data":[{"id":"new-model","max_input_tokens":16000,"max_tokens":2048,"capabilities":{"effort":{"supported":false}}},{"id":"list-only"}],"has_more":false}`))
	}))
	defer server.Close()
	folder := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio")
	if err := os.MkdirAll(folder, 0700); err != nil {
		t.Fatal(err)
	}
	text := fmt.Sprintf("[providers.openai]\nmodel_listing='disabled'\n[providers.openrouter]\nmodel_listing='disabled'\n[providers.gemini]\nmodel_listing='disabled'\n[providers.anthropic]\nbase_url=%q\napi_key_env=''\n", server.URL)
	if err := os.WriteFile(filepath.Join(folder, "config.toml"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	output, stderr := fixture.run(0, "models", "refresh", "--json")
	if !strings.Contains(output, `"status":"installed"`) || stderr != "" || requests.Load() != 1 {
		t.Fatal(output, stderr, requests.Load())
	}
	if _, err := os.Stat(fixture.dataDirectory); !os.IsNotExist(err) {
		t.Fatal("refresh created conversation storage", err)
	}
	output, _ = fixture.run(0, "settings", "get", `models."anthropic/new-model".context_window`, "--json")
	if !strings.Contains(output, "16000") || requests.Load() != 1 {
		t.Fatal("offline settings fetched or lost metadata", output, requests.Load())
	}
	// uio models reads a fresh cached listing from disk without hitting the server again.
	output, stderr = fixture.run(0, "models", "anthropic", "--json")
	if !strings.Contains(output, "anthropic/list-only") || !strings.Contains(output, `"source":"provider"`) || requests.Load() != 1 || stderr != "" {
		t.Fatal(output, stderr, requests.Load())
	}
	unavailable.Store(true)
	output, _ = fixture.run(1, "models", "refresh", "--json")
	if !strings.Contains(output, `"status":"failed"`) || !strings.Contains(output, "HTTP 503") || requests.Load() != 2 {
		t.Fatal(output, requests.Load())
	}
	output, stderr = fixture.run(0, "models", "anthropic", "--json")
	if !strings.Contains(output, "anthropic/new-model") || stderr != "" {
		t.Fatal("failed refresh lost saved listing", output, stderr)
	}
}
