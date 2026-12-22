package transport

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestTransportTraceReuse protects the trace of each attempt over plain HTTP, TLS with HTTP/1 and TLS with HTTP/2: connection reuse, TLS and write events appear exactly when they should.
func TestTransportTraceReuse(t *testing.T) {
	for _, protocol := range []string{"http1", "tls-http1", "tls-http2"} {
		t.Run(protocol, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				_, _ = io.Copy(io.Discard, request.Body)
				_, _ = io.WriteString(writer, "ok")
			}))
			server.EnableHTTP2 = protocol == "tls-http2"
			if protocol == "http1" {
				server.Start()
			} else {
				server.StartTLS()
			}
			defer server.Close()
			var traces []TraceAttempt
			options := Options{URL: server.URL, Trace: func(trace TraceAttempt) { traces = append(traces, trace) }}
			if protocol != "http1" {
				options.Client = server.Client()
			}
			for i := 0; i < 2; i++ {
				response, err := options.Send(context.Background(), Dialect{Path: "/test"}, core.Request{}, []byte(`{}`))
				if err != nil {
					t.Fatal(err)
				}
				_, err = io.Copy(io.Discard, response.Body)
				_ = response.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			if len(traces) != 2 {
				t.Fatal(traces)
			}
			for i, trace := range traces {
				got, write, response, tlsSeen := false, false, false, false
				for _, event := range trace.Events {
					switch event.Stage {
					case "got_connection":
						got = true
						if event.Reused == nil || *event.Reused != (i == 1) {
							t.Fatal(trace)
						}
					case "request_written":
						write = true
					case "first_response_byte":
						response = true
					case "tls_done":
						tlsSeen = true
						if protocol == "tls-http2" && event.Protocol != "h2" {
							t.Fatal(event)
						}
					case "dns_start":
						t.Fatal("IP loopback unexpectedly resolved DNS")
					}
					if event.ElapsedMS < 0 {
						t.Fatal(event)
					}
				}
				// HTTP/2 receives and writes independently; response closure does not fence write callbacks.
				if !got || (!write && protocol != "tls-http2") || !response || tlsSeen != (i == 0 && protocol != "http1") {
					t.Fatal(trace)
				}
			}
		})
	}
}

// lateTraceTransport hands the trace hooks of a request back to the test, so it can fire a callback after the response headers arrived.
type lateTraceTransport struct{ trace *httptrace.ClientTrace }

// RoundTrip answers immediately and keeps the request's trace hooks.
func (transport *lateTraceTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	transport.trace = httptrace.ContextClientTrace(request.Context())
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ok"))}, nil
}

// TestTransportTraceIncludesCallbacksAfterHeaders protects that the trace is reported when the body closes, so callbacks that run after the headers are included, and only once.
func TestTransportTraceIncludesCallbacksAfterHeaders(t *testing.T) {
	transport := &lateTraceTransport{}
	var traces []TraceAttempt
	options := Options{URL: "http://fixture.invalid", Client: &http.Client{Transport: transport}, Trace: func(trace TraceAttempt) { traces = append(traces, trace) }}
	response, err := options.Send(context.Background(), Dialect{Path: "/test"}, core.Request{}, []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(traces) != 0 {
		t.Fatal("trace finalized before response cleanup")
	}
	transport.trace.WroteRequest(httptrace.WroteRequestInfo{})
	_ = response.Body.Close()
	_ = response.Body.Close()
	if len(traces) != 1 || len(traces[0].Events) != 1 || traces[0].Events[0].Stage != "request_written" {
		t.Fatal(traces)
	}
}

// TestIdleExpiryClosesBeforeNextInvocationRequest protects that an idle connection which expired is not reported as reused by the next request.
func TestIdleExpiryClosesBeforeNextInvocationRequest(t *testing.T) {
	for _, useHTTP2 := range []bool{false, true} {
		t.Run(map[bool]string{false: "tls-http1", true: "tls-http2"}[useHTTP2], func(t *testing.T) {
			closed := make(chan struct{}, 4)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				_, _ = io.Copy(io.Discard, request.Body)
				_, _ = io.WriteString(writer, "ok")
			}))
			server.EnableHTTP2 = useHTTP2
			server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateClosed {
					select {
					case closed <- struct{}{}:
					default:
					}
				}
			}
			server.StartTLS()
			defer server.Close()
			client := server.Client()
			pool := client.Transport.(*http.Transport).Clone()
			pool.IdleConnTimeout = 100 * time.Millisecond
			client.Transport = pool
			defer pool.CloseIdleConnections()
			var traces []TraceAttempt
			options := Options{URL: server.URL, Client: client, Trace: func(trace TraceAttempt) { traces = append(traces, trace) }}
			for i := 0; i < 3; i++ {
				if i == 2 {
					select {
					case <-closed:
					case <-time.After(2 * time.Second):
						t.Fatal("idle connection did not expire")
					}
				}
				response, err := options.Send(context.Background(), Dialect{Path: "/test"}, core.Request{}, []byte(`{}`))
				if err != nil {
					t.Fatal(err)
				}
				_, err = io.Copy(io.Discard, response.Body)
				_ = response.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				found := false
				for _, event := range traces[i].Events {
					if event.Stage == "got_connection" {
						found = true
						if event.Reused == nil || *event.Reused != (i == 1) {
							t.Fatal(traces[i])
						}
					}
				}
				if !found {
					t.Fatal("missing connection observation")
				}
			}
		})
	}
}

// TestTraceServerClosePolicyRequiresAnotherConnection protects that a server which closes after each response forces a new connection, with its address and network recorded.
func TestTraceServerClosePolicyRequiresAnotherConnection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Connection", "close")
		_, _ = io.Copy(io.Discard, request.Body)
		_, _ = io.WriteString(writer, "ok")
	}))
	defer server.Close()
	var traces []TraceAttempt
	options := Options{URL: server.URL, Trace: func(trace TraceAttempt) { traces = append(traces, trace) }}
	for i := 0; i < 2; i++ {
		response, err := options.Send(context.Background(), Dialect{Path: "/test"}, core.Request{}, []byte(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.Copy(io.Discard, response.Body); err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
	}
	for _, trace := range traces {
		connected := false
		for _, event := range trace.Events {
			if event.Stage == "got_connection" && (event.Reused == nil || *event.Reused) {
				t.Fatal(trace)
			}
			if event.Stage == "connect_done" {
				connected = true
				if event.Address == "" || event.Network == "" {
					t.Fatal("lost address correlation", event)
				}
			}
		}
		if !connected {
			t.Fatal("missing dial", trace)
		}
	}
}
