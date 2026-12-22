package transport

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestAdvertisedKeepAliveAmbiguousPOSTIsNotRepeated protects against billing twice: when a pooled connection fails after the request reached the server, the POST is not sent again because the failure cannot prove the request was unbilled.
func TestAdvertisedKeepAliveAmbiguousPOSTIsNotRepeated(t *testing.T) {
	var accepted atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.Copy(io.Discard, request.Body)
		accepted.Add(1)
		connection, stream, err := writer.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = connection.Close() }()
		// Complete framing makes the socket reusable before a broken server closes it.
		if _, err = fmt.Fprint(stream, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nKeep-Alive: timeout=5\r\n\r\nok"); err != nil {
			return
		}
		if err = stream.Flush(); err != nil {
			return
		}
		next, err := http.ReadRequest(stream.Reader)
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, next.Body)
		_ = next.Body.Close()
		accepted.Add(1)
		// Once the next POST reached the peer, EOF cannot prove it was unbilled.
	}))
	defer server.Close()
	client := server.Client()
	pool := http.DefaultTransport.(*http.Transport).Clone()
	client.Transport = pool
	defer pool.CloseIdleConnections()
	var traces []TraceAttempt
	options := Options{URL: server.URL, Client: client, Trace: func(trace TraceAttempt) { traces = append(traces, trace) }}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	response, err := options.Send(ctx, Dialect{Path: "/test"}, core.Request{}, []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = options.Send(ctx, Dialect{Path: "/test"}, core.Request{}, []byte(`{}`)); err == nil {
		t.Fatal("ambiguous POST succeeded")
	}
	if accepted.Load() != 2 || len(traces) != 2 || traces[1].Attempt != 1 {
		t.Fatal("POST repeated", accepted.Load(), traces)
	}
	reused := false
	for _, event := range traces[1].Events {
		if event.Stage == "got_connection" && event.Reused != nil && *event.Reused {
			reused = true
		}
	}
	if !reused {
		t.Fatal("fixture did not exercise pooled socket", traces)
	}
}

// TestCanceledStreamingResponseAllowsNextRequest protects that canceling a streaming response, over HTTP/1 and HTTP/2, leaves the client able to send the next request.
func TestCanceledStreamingResponseAllowsNextRequest(t *testing.T) {
	for _, useHTTP2 := range []bool{false, true} {
		t.Run(map[bool]string{false: "http1", true: "http2"}[useHTTP2], func(t *testing.T) {
			var requests atomic.Int32
			stopped := make(chan struct{})
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				_, _ = io.Copy(io.Discard, request.Body)
				if requests.Add(1) == 1 {
					_, _ = io.WriteString(writer, "partial")
					writer.(http.Flusher).Flush()
					<-request.Context().Done()
					close(stopped)
					// A TLS client sends close_notify before it closes the socket. Returning normally would let the server write the final HTTP/1 chunk in that gap, and a client still reading would then see a complete body. Aborting ends the response without that terminator on both protocols.
					panic(http.ErrAbortHandler)
				}
				_, _ = io.WriteString(writer, "complete")
			}))
			server.EnableHTTP2 = useHTTP2
			server.StartTLS()
			defer server.Close()
			client := server.Client()
			defer client.CloseIdleConnections()
			options := Options{URL: server.URL, Client: client}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			response, err := options.Send(ctx, Dialect{Path: "/test"}, core.Request{}, []byte(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			one := make([]byte, 1)
			if _, err = io.ReadFull(response.Body, one); err != nil {
				t.Fatal(err)
			}
			cancel()
			_, err = io.ReadAll(response.Body)
			_ = response.Body.Close()
			if err == nil {
				t.Fatal("canceled stream completed")
			}
			select {
			case <-stopped:
			case <-time.After(3 * time.Second):
				t.Fatal("server did not observe cancellation")
			}
			nextContext, nextCancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer nextCancel()
			next, err := options.Send(nextContext, Dialect{Path: "/test"}, core.Request{}, []byte(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(next.Body)
			_ = next.Body.Close()
			if err != nil || string(body) != "complete" || requests.Load() != 2 {
				t.Fatal("next request failed or repeated", string(body), err, requests.Load())
			}
		})
	}
}
