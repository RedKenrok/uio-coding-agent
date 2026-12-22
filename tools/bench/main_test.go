package main

import (
	"context"
	"os"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/anthropic"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/gemini"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/openaichat"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/openairesponses"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
)

// TestQuantiles protects the median and 95th percentile calculation, including empty and single-sample input and unsorted input.
func TestQuantiles(t *testing.T) {
	for _, test := range []struct {
		values      []float64
		median, p95 float64
	}{{nil, 0, 0}, {[]float64{2}, 2, 2}, {[]float64{4, 1, 3, 2}, 2.5, 4}} {
		median, p95 := quantiles(test.values)
		if median != test.median || p95 != test.p95 {
			t.Fatal(median, p95, test)
		}
	}
	values := make([]float64, 100)
	for i := range values {
		values[i] = float64(i + 1)
	}
	if median, p95 := quantiles(values); median != 50.5 || p95 != 95 {
		t.Fatal(median, p95)
	}
}

// TestRecorderTrustedTLSAndProtocol checks that the recording server speaks each provider protocol over TLS that the client trusts, so the benchmark measures the real transport path.
func TestRecorderTrustedTLSAndProtocol(t *testing.T) {
	for _, protocol := range []string{"openai-chat", "openai-responses", "anthropic", "gemini"} {
		t.Run(protocol, func(t *testing.T) {
			recorder, err := newRecorder(protocol, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer recorder.server.Close()
			options := transport.Options{Client: recorder.server.Client(), URL: recorder.server.URL, Key: "synthetic-benchmark", Model: "fixture", MaxOutput: 128}
			var provider core.Provider
			segments := []core.Segment{{Role: "system", JSON: []byte(`"synthetic system"`)}}
			switch protocol {
			case "openai-chat":
				provider = &openaichat.Provider{Options: options}
				segments = append(segments, core.Segment{Role: "user", JSON: []byte(`[{"role":"user","content":"hello"}]`)})
			case "openai-responses":
				provider = &openairesponses.Provider{Options: options}
				segments = append(segments, core.Segment{Role: "user", JSON: []byte(`[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]`)})
			case "anthropic":
				provider = &anthropic.Provider{Options: options}
				segments = append(segments, core.Segment{Role: "user", JSON: []byte(`[{"role":"user","content":[{"type":"text","text":"hello"}]}]`)})
			case "gemini":
				provider = &gemini.Provider{Options: options}
				segments = append(segments, core.Segment{Role: "user", JSON: []byte(`[{"role":"user","parts":[{"text":"hello"}]}]`)})
			}
			turn, err := provider.Next(context.Background(), core.Request{Segments: segments}, func(string) {})
			if err != nil || turn.Text != "ok" || turn.Usage.Input != 100 || turn.Usage.Output != 2 {
				t.Fatal(turn, err)
			}
			if counts := recorder.snapshot(); counts.requests != 1 || counts.connections != 1 || counts.failures != 0 {
				t.Fatal(counts)
			}
			if _, err = os.Stat(recorder.caPath); err != nil {
				t.Fatal(err)
			}
		})
	}
}
