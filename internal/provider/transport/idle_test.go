package transport

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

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
