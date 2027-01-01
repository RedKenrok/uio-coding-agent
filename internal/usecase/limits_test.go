package usecase

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/models/listing"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// limitsServer is a local server that answers a request for its model list with status and body, and counts those requests.
func limitsServer(t *testing.T, status int, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	calls := &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(status)
		_, _ = writer.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server, calls
}

// limitsDependencies configures the server at address as provider "local" with a private settings folder, and chooses its model "chosen".
func limitsDependencies(t *testing.T, address string) (Dependencies, store.Conversation) {
	t.Helper()
	dependencies, conversation := testDependencies(t)
	path := filepath.Join(t.TempDir(), "uio", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, fmt.Appendf(nil, "model = 'local/chosen'\n[providers.local]\nprotocol = 'openai-chat'\nbase_url = %q\n", address+"/v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.LoadPaths(path, "")
	if err != nil {
		t.Fatal(err)
	}
	if dependencies.Catalog, err = models.Load(loaded); err != nil {
		t.Fatal(err)
	}
	return dependencies, conversation
}

// TestChosenLocalModelGetsItsRealLimits protects the first prompt to a local model that the user names: uio asks the server once, uses the window it states, and reads the saved list afterwards, also for a subagent.
func TestChosenLocalModelGetsItsRealLimits(t *testing.T) {
	server, calls := limitsServer(t, http.StatusOK, `{"data":[{"id":"chosen","max_model_len":131072}]}`)
	dependencies, conversation := limitsDependencies(t, server.URL)
	check := func(step string, wantCalls int32) {
		t.Helper()
		prepared, err := prepareRun(context.Background(), dependencies, config.Overrides{}, conversation, core.Run{})
		if err != nil {
			t.Fatal(step, err)
		}
		if plan := prepared.plan; plan.Capability.Context != 131072 || plan.MaxOutput != 32768 || plan.WindowAssumed || prepared.limitsNote != "" || calls.Load() != wantCalls {
			t.Fatalf("%s: window %d, output %d, note %q, calls %d", step, plan.Capability.Context, plan.MaxOutput, prepared.limitsNote, calls.Load())
		}
	}
	preview, err := prepareRunWithLookup(context.Background(), dependencies, config.Overrides{}, conversation, core.Run{}, false)
	if err != nil || !preview.plan.WindowAssumed || calls.Load() != 0 {
		t.Fatal("a preview contacts the server", err, calls.Load())
	}
	check("no list", 1)
	// The next invocation loads its catalog from the settings folder.
	if dependencies.Catalog, err = models.Load(dependencies.Catalog.Loaded); err != nil {
		t.Fatal(err)
	}
	check("fresh list", 1)
	dependencies.Parent = &store.Parent{Run: "root", Model: "local/chosen"}
	check("subagent", 1)
}

// TestUnknownLimitsAreNamedOnce protects the fallback: the run continues with the assumed limits, a note names them, and the next prompt asks again only after a failure that can be temporary.
func TestUnknownLimitsAreNamedOnce(t *testing.T) {
	for _, testCase := range []struct {
		name, body string
		status     int
		// again says that the next prompt asks again, because the failure can be gone by then.
		again bool
		off   bool
	}{
		{name: "no limits", status: http.StatusOK, body: `{"data":[{"id":"chosen"}]}`},
		{name: "another model", status: http.StatusOK, body: `{"data":[{"id":"other","max_model_len":131072}]}`},
		{name: "empty list", status: http.StatusOK, body: `{"data":[]}`},
		{name: "no listing", status: http.StatusNotFound, body: `{}`},
		{name: "wrong key", status: http.StatusUnauthorized, body: `{}`, again: true},
		{name: "busy", status: http.StatusServiceUnavailable, body: `{}`, again: true},
		{name: "off", off: true, again: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			server, calls := limitsServer(t, testCase.status, testCase.body)
			if testCase.off {
				server.Close()
			}
			dependencies, conversation := limitsDependencies(t, server.URL)
			prepare := func() preparedRun {
				t.Helper()
				catalog, err := models.Load(dependencies.Catalog.Loaded)
				if err != nil {
					t.Fatal(err)
				}
				dependencies.Catalog = catalog
				prepared, err := prepareRun(context.Background(), dependencies, config.Overrides{}, conversation, core.Run{})
				if err != nil || prepared.plan.Capability.Context != 65536 || !prepared.plan.WindowAssumed {
					t.Fatal(err, prepared.plan.Capability.Context)
				}
				return prepared
			}
			if note := prepare().limitsNote; !strings.Contains(note, "65536") || !strings.Contains(note, "4096") || !strings.Contains(note, `[models."local/chosen"]`) {
				t.Fatal(note)
			}
			if second := prepare().limitsNote; (second != "") != testCase.again {
				t.Fatalf("second prompt: %q", second)
			}
			if want := map[bool]int32{false: 1, true: 2}[testCase.again]; !testCase.off && calls.Load() != want {
				t.Fatal("asked", calls.Load(), "times")
			}
		})
	}
}

// TestLookupSharesTheKey protects users of a password manager: api_key_command runs once for the lookup and the request of the run together, and its key is removed from command output.
func TestLookupSharesTheKey(t *testing.T) {
	server, _ := limitsServer(t, http.StatusOK, `{"data":[{"id":"chosen","max_model_len":131072}]}`)
	dependencies, conversation := limitsDependencies(t, server.URL)
	runs := filepath.Join(t.TempDir(), "runs")
	endpoint := dependencies.Catalog.Providers["local"]
	endpoint.KeyCommand = fmt.Sprintf("echo run >> %q; echo command-secret-value", runs)
	dependencies.Catalog.Providers["local"] = endpoint
	prepared, err := prepareRun(context.Background(), dependencies, config.Overrides{}, conversation, core.Run{})
	if err != nil {
		t.Fatal(err)
	}
	if key, err := prepared.keys.resolve(context.Background(), "local", endpoint); err != nil || key != "command-secret-value" {
		t.Fatal(key, err)
	}
	if content, err := os.ReadFile(runs); err != nil || string(content) != "run\n" {
		t.Fatalf("%q %v", content, err)
	}
	if secrets := prepared.keys.with(nil); len(secrets) != 1 || secrets[0].Value != "command-secret-value" {
		t.Fatal(secrets)
	}
}

// TestUnsavedListingIsExplained protects a settings folder that other users can read, where uio saves no list: the note gives that reason, and a window that the user caps is not called assumed.
func TestUnsavedListingIsExplained(t *testing.T) {
	server, _ := limitsServer(t, http.StatusOK, `{"data":[{"id":"chosen","max_model_len":131072}]}`)
	dependencies, conversation := limitsDependencies(t, server.URL)
	if err := os.Chmod(filepath.Dir(dependencies.Catalog.Path), 0o755); err != nil {
		t.Fatal(err)
	}
	dependencies.Catalog.Limits.MaxContext = 32768
	prepared, err := prepareRun(context.Background(), dependencies, config.Overrides{}, conversation, core.Run{})
	if err != nil {
		t.Fatal(err)
	}
	if note := prepared.limitsNote; !strings.Contains(note, "chmod 700") || strings.Contains(note, "window of") || !strings.Contains(note, "4096") {
		t.Fatal(note)
	}
}

// TestOldListingIsReplaced protects a server that changed: a list without the model, or a refusal, counts for a day and then the server is asked again.
func TestOldListingIsReplaced(t *testing.T) {
	server, calls := limitsServer(t, http.StatusOK, `{"data":[{"id":"chosen","max_model_len":131072}]}`)
	dependencies, conversation := limitsDependencies(t, server.URL)
	folder := filepath.Dir(dependencies.Catalog.Path)
	source := models.ProviderSource("local", dependencies.Catalog.Providers["local"])
	old := time.Now().Add(-listing.FreshFor - time.Hour)
	if err := listing.Write(context.Background(), folder, listing.Generation{Version: 1, Source: source, Observed: old.UTC(), Models: []listing.Model{{ID: "other"}}}, models.CatalogValidation()); err != nil {
		t.Fatal(err)
	}
	if err := listing.RememberRefusal(folder, source); err != nil {
		t.Fatal(err)
	}
	window := func() int64 {
		t.Helper()
		catalog, err := models.Load(dependencies.Catalog.Loaded)
		if err != nil {
			t.Fatal(err)
		}
		dependencies.Catalog = catalog
		prepared, err := prepareRun(context.Background(), dependencies, config.Overrides{}, conversation, core.Run{})
		if err != nil {
			t.Fatal(err)
		}
		return prepared.plan.Capability.Context
	}
	if got := window(); got != 65536 || calls.Load() != 0 {
		t.Fatal("a recent refusal does not count", got, calls.Load())
	}
	if err := os.Chtimes(listing.Path(folder, source)+".refused", old, old); err != nil {
		t.Fatal(err)
	}
	if got := window(); got != 131072 || calls.Load() != 1 {
		t.Fatal(got, calls.Load())
	}
}
