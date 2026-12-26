package e2e

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// brokenStreams is a fake Messages server whose answers follow a script: each request takes the next way to answer, and a finished script answers normally.
type brokenStreams struct {
	mutex  sync.Mutex
	script []string
	server *httptest.Server
}

// newBrokenStreams starts the server and points the fixture at it. The ways to answer are "overloaded" (an error event before any content), "reset" (the connection closes after content started) and "incomplete" (the stream ends after content without its stop event).
func newBrokenStreams(t *testing.T, fixture *testFixture) *brokenStreams {
	streams := &brokenStreams{}
	streams.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.Copy(io.Discard, request.Body)
		streams.mutex.Lock()
		way := "complete"
		if len(streams.script) > 0 {
			way, streams.script = streams.script[0], streams.script[1:]
		}
		streams.mutex.Unlock()
		write := func(event string) {
			_, _ = fmt.Fprintf(writer, "data: %s\n\n", event)
			writer.(http.Flusher).Flush()
		}
		write(`{"type":"message_start","message":{"id":"message-fixture","usage":{"input_tokens":50}}}`)
		if way == "overloaded" {
			write(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
			return
		}
		write(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
		write(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"answer"}}`)
		switch way {
		case "reset":
			connection, _, err := writer.(http.Hijacker).Hijack()
			if err == nil {
				_ = connection.Close()
			}
			return
		case "incomplete":
			return
		}
		write(`{"type":"content_block_stop","index":0}`)
		write(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":10}}`)
		write(`{"type":"message_stop"}`)
	}))
	t.Cleanup(streams.server.Close)
	base := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio")
	if err := os.MkdirAll(base, 0700); err != nil {
		t.Fatal(err)
	}
	configuration := fmt.Sprintf("model = \"native/fixture\"\neffort = \"\"\n[providers.native]\nprotocol = \"anthropic\"\nbase_url = %q\napi_key_env = \"UIO_RECORDER_KEY\"\n[models.\"native/fixture\"]\ncontext_window = 1000000\nmax_output_tokens = 4096\nefforts = [\"low\"]\n", streams.server.URL)
	if err := os.WriteFile(filepath.Join(base, "config.toml"), []byte(configuration), 0600); err != nil {
		t.Fatal(err)
	}
	return streams
}

// answer sets the ways the next requests are answered.
func (streams *brokenStreams) answer(ways ...string) {
	streams.mutex.Lock()
	defer streams.mutex.Unlock()
	streams.script = ways
}

// TestBrokenStreamsAreProviderFailures protects scripts that retry on the provider exit code: a stream the connection or the provider broke ends with that code, not as a fault in uio. A failure before any output is retried once, and the journal keeps both attempts.
func TestBrokenStreamsAreProviderFailures(t *testing.T) {
	fixture := setup(t)
	streams := newBrokenStreams(t, fixture)
	attempts := func() (failed, completed int) {
		t.Helper()
		failed = rowsOf(fixture, `SELECT count(*) FROM provider_attempts WHERE status='failed' AND request_id=(SELECT max(id) FROM provider_requests)`)
		completed = rowsOf(fixture, `SELECT count(*) FROM provider_attempts WHERE status='completed' AND request_id=(SELECT max(id) FROM provider_requests)`)
		return
	}

	streams.answer("overloaded")
	fixture.runReal(0, "--trust", "--tools=off", "first")
	if failed, completed := attempts(); failed != 1 || completed != 1 {
		t.Fatalf("an early failure must be retried once: %d failed, %d completed", failed, completed)
	}

	streams.answer("overloaded", "overloaded")
	fixture.runReal(core.ExitProviderRetry, "--tools=off", "second")
	if failed, completed := attempts(); failed != 2 || completed != 0 {
		t.Fatalf("the retry must happen once: %d failed, %d completed", failed, completed)
	}

	for _, way := range []string{"reset", "incomplete"} {
		streams.answer(way, way)
		fixture.runReal(core.ExitProviderRetry, "--tools=off", way)
		if failed, completed := attempts(); failed+completed > 1 {
			t.Fatalf("%s: a stream that failed after output must not be retried: %d failed, %d completed", way, failed, completed)
		}
	}
}
