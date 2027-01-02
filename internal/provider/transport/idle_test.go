package transport

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/sse"
)

// TestOnlyOutputKeepsARequestAlive protects long answers and endless runs: a request whose model keeps sending output completes however long it takes in total, while one without output fails after the idle limit as a provider failure. That holds before the headers, within a silent body, and for a broken connection that still sends keepalive comments.
func TestOnlyOutputKeepsARequestAlive(t *testing.T) {
	if Client(nil).Timeout != 0 {
		t.Fatal("the provider client must have no total timeout")
	}
	const idle = 300 * time.Millisecond
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.Copy(io.Discard, request.Body)
		if request.URL.Path == "/silent-headers" {
			<-request.Context().Done()
			return
		}
		writer.WriteHeader(http.StatusOK)
		for index := 0; index < 10 || request.URL.Path != "/working"; index++ {
			line := "data: {}\n\n"
			if request.URL.Path == "/silent-body" && index == 2 {
				<-request.Context().Done()
				return
			}
			if request.URL.Path == "/keepalives" {
				line = ": keepalive\n\n"
			}
			if _, err := io.WriteString(writer, line); err != nil || request.Context().Err() != nil {
				return
			}
			writer.(http.Flusher).Flush()
			time.Sleep(idle / 3)
		}
	}))
	defer server.Close()
	options := Options{URL: server.URL, Idle: idle}
	run := func(path string) error {
		_, err := options.Run(context.Background(), Dialect{Path: path}, core.Request{}, func() ([]byte, error) { return []byte(`{}`), nil }, func(string) {}, func(body io.Reader, delta func(string)) (core.Turn, error) {
			return core.Turn{}, sse.Read(body, 1<<20, func([]byte) error {
				delta("")
				return nil
			})
		})
		return err
	}
	started := time.Now()
	if err := run("/working"); err != nil {
		t.Fatal("output must keep a slow answer alive", err)
	}
	if elapsed := time.Since(started); elapsed < 2*idle {
		t.Fatal("the stream must take longer than the idle limit for this test to mean anything", elapsed)
	}
	for _, path := range []string{"/silent-headers", "/silent-body", "/keepalives"} {
		var failure *core.ProviderError
		if err := run(path); !errors.As(err, &failure) || failure.Cause != core.CauseProviderUnavailable || !strings.Contains(err.Error(), "sent no output for 300ms") {
			t.Errorf("%s must fail as a provider failure: %v", path, err)
		}
	}
}
