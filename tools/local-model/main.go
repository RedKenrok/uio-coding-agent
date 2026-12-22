// Command local-model verifies small synthetic exchanges against a loopback Chat deployment.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/openaichat"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// capture is an HTTP transport that stores every request and response stream of the run as a fixture file, so the exact exchanges can be replayed or inspected later.
type capture struct {
	folder    string
	count     int
	fragments int
}

// capturedBody copies a response body to a fixture file while the provider reads it, and counts the reads so the report shows how the stream was fragmented.
type capturedBody struct {
	io.ReadCloser
	file      *os.File
	remaining int
	recorder  *capture
}

// Read passes bytes through to the provider and writes the same bytes to the fixture file, failing once the stream exceeds the capture limit so a runaway model cannot fill the disk.
func (body *capturedBody) Read(buffer []byte) (int, error) {
	readCount, err := body.ReadCloser.Read(buffer)
	if readCount > 0 {
		body.recorder.fragments++
		if readCount > body.remaining {
			return 0, errors.New("local fixture exceeds capture limit")
		}
		body.remaining -= readCount
		if _, writeErr := body.file.Write(buffer[:readCount]); writeErr != nil {
			return readCount, writeErr
		}
	}
	return readCount, err
}

// Close closes both the network stream and the fixture file, and reports both failures.
func (body *capturedBody) Close() error {
	return errors.Join(body.ReadCloser.Close(), body.file.Close())
}

// RoundTrip stores the request body, forwards the request over the default transport and wraps the response body so its stream is captured as it is read.
func (recorder *capture) RoundTrip(httpRequest *http.Request) (*http.Response, error) {
	requestBody, err := io.ReadAll(io.LimitReader(httpRequest.Body, (1<<20)+1))
	if err != nil || len(requestBody) > 1<<20 {
		return nil, errors.New("local fixture request exceeds limit")
	}
	httpRequest.Body = io.NopCloser(bytes.NewReader(requestBody))
	recorder.count++
	prefix := filepath.Join(recorder.folder, fmt.Sprintf("%02d", recorder.count))
	if err := os.WriteFile(prefix+".request.json", requestBody, 0600); err != nil {
		return nil, err
	}
	response, err := http.DefaultTransport.RoundTrip(httpRequest)
	if err != nil {
		return nil, err
	}
	file, err := os.OpenFile(prefix+".sse", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		_ = response.Body.Close()
		return nil, err
	}
	response.Body = &capturedBody{ReadCloser: response.Body, file: file, remaining: 8 << 20, recorder: recorder}
	return response, nil
}

// observation records the usage, tool call count and duration of one provider turn, so the report shows what the deployment reported for each step.
type observation struct {
	Name     string     `json:"name"`
	Usage    core.Usage `json:"usage"`
	Calls    int        `json:"tool_calls"`
	Duration int64      `json:"duration_ns"`
}

// main runs the protocol checks, then optionally the CLI measurement, and exits non-zero on the first failure.
func main() {
	endpoint := flag.String("endpoint", "", "loopback Chat API base URL")
	model := flag.String("model", "", "exact deployed model ID")
	out := flag.String("out", "", "private synthetic fixture folder")
	binary := flag.String("binary", "", "optional CLI binary for three matched live measurement batches")
	launcher := flag.String("memory-launcher", "", "validated tiny CLI memory launcher")
	cliOnly := flag.Bool("cli-only", false, "measure CLI only after separately verified protocol exchanges")
	flag.Parse()
	var validation error
	if *cliOnly {
		validation = validateEndpoint(*endpoint, *model, *out)
		if validation == nil && *binary == "" {
			validation = errors.New("cli-only requires a binary")
		}
	} else {
		validation = run(*endpoint, *model, *out)
	}
	if validation != nil {
		fmt.Fprintln(os.Stderr, validation)
		os.Exit(1)
	}
	if *binary != "" {
		if err := measureCLI(*endpoint, *model, *out, *binary, *launcher); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
}

// validateEndpoint refuses anything but a numeric loopback HTTP endpoint, so synthetic prompts never reach a remote service by accident.
func validateEndpoint(endpoint, model, out string) error {
	address, err := url.Parse(endpoint)
	if err != nil || address == nil || address.Scheme != "http" || address.User != nil || address.RawQuery != "" || address.Fragment != "" {
		return errors.New("local-model requires a loopback HTTP endpoint")
	}
	ip := net.ParseIP(address.Hostname())
	if ip == nil || !ip.IsLoopback() {
		return errors.New("local-model requires a numeric loopback endpoint")
	}
	if model == "" || out == "" {
		return errors.New("model and out are required")
	}
	return nil
}

// run drives the deployed model through a text turn, one and two tool calls with continuations, and a canceled stream, then writes a report next to the captured fixtures.
func run(endpoint, model, out string) error {
	if err := validateEndpoint(endpoint, model, out); err != nil {
		return err
	}
	if err := os.MkdirAll(out, 0700); err != nil {
		return err
	}
	recorder := &capture{folder: out}
	var traces []transport.TraceAttempt
	options := transport.Options{Client: &http.Client{Transport: recorder}, URL: endpoint, Model: model, MaxOutput: 512, ContextWindow: 4096, Tools: false, ResponseBytes: 8 << 20, Trace: func(trace transport.TraceAttempt) { traces = append(traces, trace) }}
	observations := []observation{}
	schema := []byte(`[{"name":"bash","description":"Return a synthetic test label. No real shell execution.","parameters":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"],"additionalProperties":false}}]`)
	tools, err := projection.For(core.ProtocolChat).Tools(schema, false)
	if err != nil {
		return err
	}
	system, _ := textutil.EncodeJSON("You are a test assistant. Follow the requested tool calls exactly. /no_think")
	makeSegments := func(prompt string, enabled bool) ([]core.Segment, error) {
		payload, _ := textutil.EncodeJSON(map[string]string{"text": prompt + " /no_think"})
		_, user, err := projection.For(core.ProtocolChat).Event(core.EventUserMessage, payload)
		segments := []core.Segment{{Role: core.SegmentSystem, JSON: system}}
		if enabled {
			segments = append(segments, core.Segment{Role: core.SegmentTools, JSON: tools})
		}
		return append(segments, core.Segment{Role: core.SegmentUser, JSON: user}), err
	}
	next := func(name string, provider *openaichat.Provider, segments []core.Segment) (core.Turn, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		start := time.Now()
		turn, err := provider.Next(ctx, core.Request{Segments: segments}, func(string) {})
		observations = append(observations, observation{Name: name, Usage: turn.Usage, Calls: len(turn.Calls), Duration: time.Since(start).Nanoseconds()})
		if err != nil {
			return turn, fmt.Errorf("%s: %w", name, err)
		}
		if !turn.Usage.Known() {
			return turn, fmt.Errorf("%s: required input/output usage absent", name)
		}
		if err := projection.For(turn.Protocol).Validate(turn); err != nil {
			return turn, err
		}
		return turn, nil
	}
	parallel := true
	provider := &openaichat.Provider{Options: options, EffortParameter: "disabled", ParallelToolCalls: &parallel}
	segments, err := makeSegments("Reply with the single word hello.", false)
	if err != nil {
		return err
	}
	text, err := next("text", provider, segments)
	if err != nil {
		return err
	}
	if !strings.Contains(strings.ToLower(text.Text), "hello") {
		return errors.New("text response did not acknowledge hello")
	}
	for _, count := range []int{1, 2} {
		provider.Tools = true
		prompt := "Call bash once with command printf hello. Do not answer before calling the tool."
		if count == 2 {
			prompt = "Call bash twice in this response: first with command printf hello, then with command printf world. Do not answer before making both calls."
		}
		segments, err = makeSegments(prompt, true)
		if err != nil {
			return err
		}
		turn, err := next(fmt.Sprintf("tools-%d", count), provider, segments)
		if err != nil {
			return err
		}
		if len(turn.Calls) != count {
			return fmt.Errorf("tools-%d: received %d completed calls", count, len(turn.Calls))
		}
		segments = append(segments, core.Segment{Role: core.SegmentAssistant, JSON: turn.Replay})
		for _, call := range turn.Calls {
			if call.Name != "bash" {
				return errors.New("unexpected tool name")
			}
			var arguments struct {
				Command string `json:"command"`
			}
			if json.Unmarshal(call.Arguments, &arguments) != nil || (arguments.Command != "printf hello" && arguments.Command != "printf world") {
				return errors.New("unexpected tool arguments")
			}
			result, _ := textutil.EncodeJSON(map[string]any{"provider_id": call.ProviderID, "result": core.Result{Status: "completed", Output: strings.TrimPrefix(arguments.Command, "printf ")}})
			_, rendered, err := projection.For(core.ProtocolChat).Event(core.EventToolResult, result)
			if err != nil {
				return err
			}
			segments = append(segments, core.Segment{Role: core.SegmentToolResults, JSON: rendered})
		}
		followup, err := makeSegments("The requested tool calls are complete. State the returned output, including hello. Do not call any tools again.", false)
		if err != nil {
			return err
		}
		segments = append(segments, followup[len(followup)-1])
		continuation, err := next(fmt.Sprintf("continuation-%d", count), provider, segments)
		if err != nil {
			return err
		}
		if len(continuation.Calls) != 0 || !strings.Contains(strings.ToLower(continuation.Text), "hello") {
			return errors.New("continuation did not consume tool results")
		}
	}
	provider.Tools = false
	segments, err = makeSegments("Write a long list of numbers starting at one.", false)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	seen := false
	_, err = provider.Next(ctx, core.Request{Segments: segments}, func(string) { seen = true; cancel() })
	cancel()
	if !seen || err == nil {
		return errors.New("stream cancellation did not interrupt generation")
	}
	report := map[string]any{"schema_version": 1, "endpoint": endpoint, "model": model, "observations": observations, "http_requests": recorder.count, "body_reads": recorder.fragments, "cancelled_stream": true, "transport_trace": traces}
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(out, "report.json"), raw, 0600); err != nil {
		return err
	}
	fmt.Printf("%s: text, one/two calls, continuation, usage and cancellation passed\n", model)
	return nil
}
