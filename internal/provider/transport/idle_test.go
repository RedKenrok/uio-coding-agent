package transport

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/sse"
)

// TestStalledStreamFailsDespiteKeepalives protects an endless run against a broken connection that still sends keepalive comments: the request fails as a provider failure once the model sent no output for the stall limit, after one retry when nothing was shown. Output of any kind keeps a slow answer alive for longer than that limit.
func TestStalledStreamFailsDespiteKeepalives(t *testing.T) {
	const stall = 300 * time.Millisecond
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.Copy(io.Discard, request.Body)
		requests.Add(1)
		line := ": keepalive\n\n"
		if request.URL.Path == "/working" {
			line = "data: {}\n\n"
		}
		for index := 0; request.URL.Path == "/stalled" || index < 20; index++ {
			if _, err := io.WriteString(writer, line); err != nil || request.Context().Err() != nil {
				return
			}
			writer.(http.Flusher).Flush()
			time.Sleep(stall / 10)
		}
	}))
	defer server.Close()
	// The idle limit is far longer than the test, so only the stall limit can end a request.
	options := Options{URL: server.URL, Idle: time.Minute, Stall: stall}
	run := func(path string) error {
		_, err := options.Run(context.Background(), Dialect{Path: path}, core.Request{}, func() ([]byte, error) { return []byte(`{}`), nil }, func(string) {}, func(body io.Reader, delta func(string)) (core.Turn, error) {
			return core.Turn{}, sse.Read(body, 1<<20, func([]byte) error {
				delta("")
				return nil
			})
		})
		return err
	}
	var failure *core.ProviderError
	if err := run("/stalled"); !errors.As(err, &failure) || failure.Cause != core.CauseProviderUnavailable || !strings.Contains(err.Error(), "sent no output for 300ms") {
		t.Fatalf("a stalled stream must fail as a provider failure: %v", err)
	}
	if count := requests.Load(); count != 2 {
		t.Fatalf("a stall without output must be retried once, sent %d requests", count)
	}
	if err := run("/working"); err != nil {
		t.Fatal("output must keep a slow answer alive", err)
	}
}

// TestSlowStreamCompletesAndSilentStreamFails protects long answers: a stream that keeps sending completes however long it takes in total, while one that stops sending fails after the idle limit as a provider failure, before the headers or within the body.
func TestSlowStreamCompletesAndSilentStreamFails(t *testing.T) {
	if Client(nil).Timeout != 0 {
		t.Fatal("the provider client must have no total timeout")
	}
	const idle = 300 * time.Millisecond
	release := make(chan struct{})
	defer close(release)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.Copy(io.Discard, request.Body)
		if request.URL.Path == "/silent-headers" {
			select {
			case <-release:
			case <-request.Context().Done():
			}
			return
		}
		writer.WriteHeader(http.StatusOK)
		for index := range 10 {
			if request.URL.Path == "/silent-body" && index == 2 {
				select {
				case <-release:
				case <-request.Context().Done():
				}
				return
			}
			_, _ = io.WriteString(writer, "data: {}\n\n")
			writer.(http.Flusher).Flush()
			time.Sleep(idle / 3)
		}
	}))
	defer server.Close()
	options := Options{URL: server.URL, Idle: idle}
	ctx := context.Background()

	started := time.Now()
	response, err := options.Send(ctx, Dialect{Path: "/slow"}, core.Request{}, []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.ReadAll(response.Body); err != nil {
		t.Fatal("a stream that keeps sending must complete", err)
	}
	_ = response.Body.Close()
	if elapsed := time.Since(started); elapsed < 2*idle {
		t.Fatal("the stream must take longer than the idle limit for this test to mean anything", elapsed)
	}

	var failure *core.ProviderError
	response, err = options.Send(ctx, Dialect{Path: "/silent-body"}, core.Request{}, []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(response.Body)
	_ = response.Body.Close()
	if !errors.As(err, &failure) || failure.Cause != core.CauseProviderUnavailable {
		t.Fatalf("a silent body must fail as a provider failure: %v", err)
	}

	_, err = options.Send(ctx, Dialect{Path: "/silent-headers"}, core.Request{}, []byte(`{}`))
	if !errors.As(err, &failure) || failure.Cause != core.CauseProviderUnavailable {
		t.Fatalf("missing headers must fail as a provider failure: %v", err)
	}
}
