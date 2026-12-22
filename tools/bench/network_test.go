package main

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// TestRecorderNetworkModes checks that each simulated network condition (hostname, HTTP/2, delay, TLS failure, proxy failure) behaves as documented, because the benchmark cases rely on those conditions being exact.
func TestRecorderNetworkModes(t *testing.T) {
	for _, mode := range []string{"hostname", "h2", "delay", "tls-failure", "proxy-failure"} {
		t.Run(mode, func(t *testing.T) {
			recorder, err := newRecorderWithMode("openai-chat", t.TempDir(), mode)
			if err != nil {
				t.Fatal(err)
			}
			defer recorder.close()
			client := recorder.server.Client()
			pool := client.Transport.(*http.Transport).Clone()
			defer pool.CloseIdleConnections()
			if mode == "tls-failure" {
				pool.TLSClientConfig = nil
			}
			if recorder.proxy != nil {
				address, err := url.Parse(recorder.proxy.URL)
				if err != nil {
					t.Fatal(err)
				}
				pool.Proxy = http.ProxyURL(address)
			}
			client.Transport = pool
			request, err := http.NewRequestWithContext(context.Background(), http.MethodPost, recorder.endpoint()+"/chat/completions", strings.NewReader(`{"model":"fixture","stream":true,"messages":[{"role":"user","content":"hello"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Authorization", "Bearer synthetic-benchmark")
			response, err := client.Do(request)
			if mode == "tls-failure" || mode == "proxy-failure" {
				if err == nil {
					_ = response.Body.Close()
					t.Fatal("expected trust/proxy refusal")
				}
				counts := recorder.snapshot()
				if counts.requests != 0 || mode == "proxy-failure" && counts.proxyRequests != 1 {
					t.Fatal(counts)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			_, err = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
			if err != nil || response.StatusCode != http.StatusOK || mode == "h2" && response.ProtoMajor != 2 {
				t.Fatal(response.Status, response.Proto, err)
			}
			counts := recorder.snapshot()
			if counts.requests != 1 || counts.requestHash == "" || counts.failures != 0 {
				t.Fatal(counts)
			}
		})
	}
}
