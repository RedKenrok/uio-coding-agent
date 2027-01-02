// Package transport keeps retry and credential handling identical across stateless adapters.
package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/RedKenrok/uio-coding-agent/internal/baseurl"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/measure"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// Options is everything an adapter needs to talk to one provider endpoint: where to send, which credential to use, the model and limits of the request, and optional hooks for tracing and tests.
type Options struct {
	Trace         func(TraceAttempt)
	Client        *http.Client
	URL           string
	Key           string
	KeyEnv        string
	KeyCommand    bool
	KeyFunc       func(context.Context) (string, error)
	Model         string
	ProviderName  string
	Effort        string
	WireEffort    string
	MaxOutput     int
	ResponseBytes int64
	ContextWindow int64
	// Density estimates the tokens of request bytes for the model's tokenizer.
	Density core.Density
	// Idle is how long a request may go without a byte from the provider before the attempt fails; zero uses IdleTimeout.
	Idle time.Duration
	// Stall is how long a request may go without output from the model while the connection stays alive; zero uses StallTimeout.
	Stall time.Duration
	// Tools is the run's tool access. It only reserves context headroom for tool output; whether a request declares tools follows from its projection segments.
	Tools bool
	// Schema is the canonical JSON Schema of a run whose final answer must match it, when the model accepts the protocol's structured output field. Every request of the run carries it, because any request can produce the final answer. Empty sends no field.
	Schema     json.RawMessage
	Ready      func()
	Connection func(time.Duration)
	// Retrying is told about each attempt that failed and is about to be repeated: why, how long uio waits first, and the number of the next attempt out of all of them. Nil tells no one.
	Retrying func(reason string, delay time.Duration, next, total int)
	// Pause holds a successful response before its body is read, for kill tests.
	Pause core.PauseFunc
	// Media reads a stored image or PDF by its hash, for a model that reads either; nil for one that reads neither. MediaMeta and MediaStream allow streaming blobs with exact Content-Length without buffering whole files in memory. ReadsImages and ReadsDocuments say which kinds the model accepts.
	Media          func(context.Context, string) (core.Media, error)
	MediaMeta      func(context.Context, string) (core.Media, error)
	MediaStream    func(context.Context, string) (io.ReadCloser, error)
	ReadsImages    bool
	ReadsDocuments bool
}

// SchemaName is the name OpenAI's structured output fields require. The schema has no name of its own, and the model sees this one, so it says what the schema describes.
const SchemaName = "final_answer"

// EffortValue is the effort as the provider's wire format spells it, falling back to the normalized effort when the model record maps none.
func (options Options) EffortValue() string {
	if options.WireEffort != "" {
		return options.WireEffort
	}
	return options.Effort
}

// IdleTimeout is how long a provider may stay silent, before the response headers or between two reads of the body, before the attempt counts as broken. A total timeout would cut off long answers that stream steadily, so only silence is limited. A run deadline, if one is set, bounds the whole request. It is longer than the slowest first byte seen from a provider, 389 seconds from Gemini with high effort.
const IdleTimeout = 7 * time.Minute

// StallTimeout is how long an attempt may go without output from the model while the provider still sends keepalive messages, which restart IdleTimeout. A model can think for long without showing it, so the limit is far above the slowest first output measured, and a request without any output for this long has most likely lost its model.
const StallTimeout = 30 * time.Minute

// Client returns the HTTP client for provider requests. A service redirect is not an authorized destination for credentials or conversation contents, so redirects are never followed. The client has no total timeout, because an answer may stream for longer than any fixed limit; Send limits silence instead.
func Client(supplied *http.Client) *http.Client {
	client := http.Client{}
	if supplied != nil {
		client = *supplied
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client
}

// Dialect carries what differs between provider protocols at the HTTP level. Each adapter supplies its own, so retries, attempt accounting and credential checks stay shared.
type Dialect struct {
	Path string
	// Authorize sets the credential headers. Without it the key is sent as a bearer token, and an empty key sends no credential, which local endpoints accept.
	Authorize func(header http.Header, key string)
	Usage     UsageFields
	// RequireKey refuses to send without a credential even when no environment variable names one, for endpoints that never accept anonymous requests.
	RequireKey bool
	// MissingKey replaces the generic error when no credential is available.
	MissingKey error
	// Reject turns a failed response into the error the request stops with, without the retries a rate limit or server error otherwise gets, or returns nil to keep the shared handling. It receives the status, the provider's error code and message, and the request ID from the response headers.
	Reject func(status int, code, requestID, message string) error
}

// credentialError reports a missing credential before any request work starts. An endpoint without a key variable is allowed to run anonymously unless its dialect requires a key.
func (options Options) credentialError(dialect Dialect) error {
	if options.Key != "" || options.KeyEnv == "" && !dialect.RequireKey {
		return nil
	}
	err := errors.New("provider credentials unavailable")
	if dialect.MissingKey != nil {
		err = dialect.MissingKey
	} else if options.KeyEnv != "" {
		err = fmt.Errorf("provider credentials unavailable; set %s", options.KeyEnv)
	}
	return &core.ProviderError{Cause: core.CauseProviderAuth, Err: err}
}

// Run renders, sends and streams one request. Every adapter shares this skeleton; only the rendering and the stream parser are protocol specific. request supplies the estimate and the attempt journal; its segments are what render renders. stream receives the response body and the delta function to call with each piece of output.
func (options Options) Run(ctx context.Context, dialect Dialect, request core.Request, render func() ([]byte, error), delta func(string), stream func(io.Reader, func(string)) (core.Turn, error)) (core.Turn, error) {
	if options.Key == "" && options.KeyFunc != nil {
		resolvedKey, err := options.KeyFunc(ctx)
		if err != nil {
			return core.Turn{}, &core.ProviderError{Cause: core.CauseProviderAuth, Err: err}
		}
		options.Key = resolvedKey
	}
	// A missing credential is reported before rendering, which can be costly for long histories.
	if err := options.credentialError(dialect); err != nil {
		return core.Turn{}, err
	}
	rendered := measure.Begin(ctx, "request_rendering")
	body, err := render()
	var prepared preparedBody
	if err == nil {
		// The window check must see the estimate of the stored request, in which an image or PDF counts by the tokens its reference carries; its base64 bytes would count as hundreds of thousands of tokens.
		if request.Estimate == 0 {
			request.Estimate = core.ContextEstimate(core.ContextBase{}, []core.Segment{{JSON: body}}, options.Density)
		}
		prepared, err = options.prepareMediaBody(ctx, body)
	}
	rendered()
	if err != nil {
		return core.Turn{}, err
	}
	first := 0
	var streamFailure error
	for {
		sent, err := options.sendPrepared(ctx, dialect, request, prepared, first)
		if err != nil {
			// A run with a token limit refuses a retry after an attempt whose usage is unknown; the stream's own failure then says more about what went wrong than the refusal.
			if streamFailure != nil && !typed(err) {
				return core.Turn{}, streamFailure
			}
			return core.Turn{}, err
		}
		output := false
		turn, err := stream(sent.response.Body, func(text string) {
			output = true
			sent.watch.progress()
			delta(text)
		})
		// The operation's result is already determined; closing this handle is cleanup only.
		_ = sent.response.Body.Close()
		if err == nil {
			return turn, nil
		}
		err = streamError(ctx, err, output)
		// Only the response headers hold the request ID that provider support asks for, so a failure inside the stream gets it here.
		var identified RequestIdentified
		if errors.As(err, &identified) {
			identified.SetRequestID(requestID(sent.response.Header))
		}
		// A stream that failed before any output, such as an overloaded provider that answers with an error event, is retried once without delay: nothing was shown or run, so the retry cannot repeat output. A memory_pressure event from a local server discards the partial answer and retries within core.PhysicalAttempts with backoff, so a cut tool call never runs. Any other failure after output is not retried, because the user already saw part of an answer that a retry would replace.
		memoryPressure := errors.Is(err, ErrMemoryPressure)
		var failure *core.ProviderError
		canRetry := ctx.Err() == nil && sent.attempt+1 < core.PhysicalAttempts && errors.As(err, &failure) && failure.Retryable() && (memoryPressure || streamFailure == nil && !output)
		streamErrMessage := options.shownMessage(err.Error())
		if failure != nil && failure.ProviderMessage != "" {
			streamErrMessage = failure.ProviderMessage
		}
		usage := core.ReportedUsage(nil, nil)
		var limit *core.LimitError
		if errors.As(err, &limit) && limit.Usage != nil {
			usage = *limit.Usage
		}
		if recordErr := request.Attempts.Ended(ctx, sent.id, core.AttemptResult{Status: "failed", HTTPStatus: sent.response.StatusCode, ProviderRequestID: requestID(sent.response.Header), ErrorMessage: streamErrMessage, Usage: usage}); recordErr != nil {
			return core.Turn{}, recordErr
		}
		if !canRetry {
			return core.Turn{}, err
		}
		delay := time.Duration(0)
		reason := "the provider's answer failed before any output"
		if memoryPressure {
			delay = retryBackoff(sent.attempt)
			reason = "the local server stopped the answer due to memory pressure"
		}
		options.retrying(reason, delay, sent.attempt+1)
		if delay > 0 {
			if waitErr := wait(ctx, delay); waitErr != nil {
				return core.Turn{}, waitErr
			}
		}
		first, streamFailure = sent.attempt+1, err
	}
}

// streamError gives a stream failure the cause that tells a script whether to retry. Errors the adapters already typed keep their cause. A broken connection or an incomplete stream is typed where it is found (idleBody and Incomplete). Any other error means the provider sent something the protocol does not allow. Before any output that is most often a server that failed while it began the answer, such as a proxy that cut the stream, so it counts as an unavailable provider, which a retry may get past. After output, a retry of the same request would meet the same answer, so it counts as a rejection.
func streamError(ctx context.Context, err error, output bool) error {
	if ctx.Err() != nil || typed(err) {
		return err
	}
	if !output {
		return &core.ProviderError{Cause: core.CauseProviderUnavailable, Err: err}
	}
	return &core.ProviderError{Cause: core.CauseProviderRejected, Err: err}
}

// typed reports whether err already carries the cause a run ends with.
func typed(err error) bool {
	var provider *core.ProviderError
	var limit *core.LimitError
	var reasoning *core.ReasoningError
	var schema *core.SchemaError
	return errors.As(err, &provider) || errors.As(err, &limit) || errors.As(err, &reasoning) || errors.As(err, &schema)
}

// Incomplete is the error of a stream that ended before the provider finished its response. The connection was closed early, which is a provider or network failure that the same request can survive later.
func Incomplete(label string) error {
	return &core.ProviderError{Cause: core.CauseProviderUnavailable, Err: errors.New("incomplete " + label + " stream")}
}

// RequestIdentified is a stream error that names the provider's request ID once Run supplies it from the response headers.
type RequestIdentified interface {
	SetRequestID(id string)
}

// Send posts a rendered request body and returns the successful streaming response. It retries rate limits and server errors with a bounded delay, records every physical attempt with its usage in the request's journal, and maps context and reasoning rejections to typed errors that the run loop handles.
func (options Options) Send(ctx context.Context, dialect Dialect, request core.Request, body []byte) (*http.Response, error) {
	sent, err := options.sendPrepared(ctx, dialect, request, plainPreparedBody(body), 0)
	return sent.response, err
}

// sentRequest is a successful response together with the attempt that got it: its index, counted from 0, its journal ID and the watch that output restarts.
type sentRequest struct {
	response *http.Response
	attempt  int
	id       int64
	watch    *idleWatch
}

// sendPrepared posts a prepared streaming request body starting at the attempt with index first, so a retry after a failed stream continues the numbering and stays within core.PhysicalAttempts, which budgets reserve up front.
func (options Options) sendPrepared(ctx context.Context, dialect Dialect, request core.Request, body preparedBody, first int) (sentRequest, error) {
	measure.Mark(ctx, "request_rendered")
	if err := options.credentialError(dialect); err != nil {
		return sentRequest{}, err
	}
	if options.Ready != nil {
		options.Ready()
	}
	checkOptions := options
	if request.MaxOutput > 0 {
		checkOptions.MaxOutput = request.MaxOutput
	}
	if err := checkOptions.CheckContext(request.Estimate, body.unexpandedLen); err != nil {
		return sentRequest{}, err
	}
	address, err := baseurl.Parse(options.URL)
	if err != nil {
		return sentRequest{}, fmt.Errorf("invalid provider endpoint: %w", err)
	}
	client := address.Client(Client(options.Client))
	idle := options.Idle
	if idle <= 0 {
		idle = IdleTimeout
	}
	stall := options.Stall
	if stall <= 0 {
		stall = StallTimeout
	}
	journal := request.Attempts
	// failedResponse ends the loop with an error once the last of core.PhysicalAttempts failed, so it needs no condition of its own.
	for attempt := first; ; attempt++ {
		// Each attempt has its own context, which the idle watch cancels when the provider stays silent or stalls.
		attemptContext, cancelAttempt := context.WithCancelCause(ctx)
		watch := watchIdle(attemptContext, cancelAttempt, idle, stall)
		bodyReader := body.open(attemptContext)
		httpRequest, err := http.NewRequestWithContext(attemptContext, http.MethodPost, address.Base+dialect.Path, bodyReader)
		if err != nil {
			_ = bodyReader.Close()
			watch.stop()
			return sentRequest{}, fmt.Errorf("invalid provider endpoint: %w", options.sanitizedCause(err))
		}
		httpRequest.ContentLength = body.length
		httpRequest.GetBody = func() (io.ReadCloser, error) {
			return body.open(attemptContext), nil
		}
		httpRequest.Header.Set("Content-Type", "application/json")
		httpRequest.Header.Set("Accept", "text/event-stream")
		if dialect.Authorize != nil {
			dialect.Authorize(httpRequest.Header, options.Key)
		} else if options.Key != "" {
			httpRequest.Header.Set("Authorization", "Bearer "+options.Key)
		}
		start := time.Now()
		if options.Connection != nil {
			httpRequest = httpRequest.WithContext(httptrace.WithClientTrace(httpRequest.Context(), &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { options.Connection(time.Since(start)) }}))
		}
		var traceResult func() TraceAttempt
		if options.Trace != nil {
			trace, finish := attemptTrace(start, attempt+1)
			httpRequest = httpRequest.WithContext(httptrace.WithClientTrace(httpRequest.Context(), trace))
			traceResult = finish
		}
		attemptID, err := journal.Started(ctx, attempt+1)
		if err != nil {
			_ = bodyReader.Close()
			watch.stop()
			return sentRequest{}, err
		}
		response, err := client.Do(httpRequest)
		if err != nil {
			watch.stop()
			if traceResult != nil {
				options.Trace(traceResult())
			}
			if recordErr := journal.Ended(ctx, attemptID, core.AttemptResult{Status: "failed", Usage: core.ReportedUsage(nil, nil)}); recordErr != nil {
				return sentRequest{}, recordErr
			}
			if ctx.Err() != nil {
				return sentRequest{}, ctx.Err()
			}
			if watch.fired() {
				return sentRequest{}, watch.err()
			}
			cause := options.sanitizedCause(address.Explain(err))
			// The request never reached a response, so the provider did not start an answer and another attempt cannot repeat one.
			if transientNetwork(err) && attempt+1 < core.PhysicalAttempts {
				delay := backoff(attempt)
				options.retrying("the connection to the provider failed ("+cause.Error()+")", delay, attempt+1)
				if waitErr := wait(ctx, delay); waitErr != nil {
					return sentRequest{}, waitErr
				}
				continue
			}
			return sentRequest{}, &core.ProviderError{Cause: core.CauseProviderUnavailable, Err: fmt.Errorf("provider transport failed: %w", cause)}
		}
		response.Body = &idleBody{ReadCloser: response.Body, watch: watch}
		if traceResult != nil {
			response.Body = &tracedBody{ReadCloser: response.Body, finish: func() { options.Trace(traceResult()) }}
		}
		if response.StatusCode == http.StatusOK {
			if recordErr := journal.Ended(ctx, attemptID, core.AttemptResult{Status: "awaiting_usage", HTTPStatus: response.StatusCode, ProviderRequestID: requestID(response.Header), Usage: core.ReportedUsage(nil, nil)}); recordErr != nil {
				_ = response.Body.Close()
				return sentRequest{}, recordErr
			}
			if err := core.PauseOr(options.Pause)(ctx, "provider_after_headers"); err != nil {
				_ = response.Body.Close()
				return sentRequest{}, err
			}
			return sentRequest{response: response, attempt: attempt, id: attemptID, watch: watch}, nil
		}
		errorBody, _ := io.ReadAll(io.LimitReader(response.Body, 65536))
		// The operation's result is already determined; closing this handle is cleanup only.
		_ = response.Body.Close()
		problem := parseProblem(errorBody)
		redactedMessage := options.shownMessage(problem.Error.Message)
		if recordErr := journal.Ended(ctx, attemptID, core.AttemptResult{Status: "failed", HTTPStatus: response.StatusCode, ProviderRequestID: requestID(response.Header), ErrorMessage: redactedMessage, Usage: errorUsage(errorBody, dialect.Usage)}); recordErr != nil {
			return sentRequest{}, recordErr
		}
		delay, err := options.failedResponse(dialect, response, problem, redactedMessage, attempt)
		if err != nil {
			return sentRequest{}, err
		}
		reason := "the provider answered HTTP " + strconv.Itoa(response.StatusCode)
		if response.StatusCode == http.StatusTooManyRequests {
			reason = "rate limited by the provider"
		}
		options.retrying(reason, delay, attempt+1)
		if err := wait(ctx, delay); err != nil {
			return sentRequest{}, err
		}
	}
}

// retrying tells Options.Retrying, when set, that the attempt with index next is about to start.
func (options Options) retrying(reason string, delay time.Duration, next int) {
	if options.Retrying != nil {
		options.Retrying(reason, delay, next+1, core.PhysicalAttempts)
	}
}

// wait sleeps for delay, or returns the context's error when the run ends first.
func wait(ctx context.Context, delay time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(delay):
		return nil
	}
}

// transientNetwork reports whether a request failed on the way to the provider in a way that the next attempt may not meet: a keep-alive connection the server closed, a reset, a timeout or an HTTP/2 stream the server reset. An invalid address, a refused connection, a failed name lookup and a refused certificate stay final, because they fail the same way again.
func transientNetwork(err error) bool {
	var certificate *tls.CertificateVerificationError
	var unknownAuthority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var record tls.RecordHeaderError
	var lookup *net.DNSError
	if errors.As(err, &certificate) || errors.As(err, &unknownAuthority) || errors.As(err, &hostname) || errors.As(err, &record) || errors.As(err, &lookup) || errors.Is(err, syscall.ECONNREFUSED) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return true
	}
	message := err.Error()
	return strings.Contains(message, "http2: server sent GOAWAY") || strings.Contains(message, "stream error") || strings.Contains(message, "server closed idle connection")
}

// maxRetryAfter is the longest wait a provider may ask for before the next attempt that uio still waits out.
const maxRetryAfter = 30 * time.Second

// retryAfter reads a Retry-After header, in seconds or as a date, and reports whether the provider asked for a wait at all.
func retryAfter(header string) (time.Duration, bool) {
	if seconds, err := strconv.Atoi(header); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second, true
	}
	if retryTime, err := http.ParseTime(header); err == nil {
		return max(time.Until(retryTime), 0), true
	}
	return 0, false
}

// retryBackoff computes the wait before the next retry; it is a package variable so tests can exercise retry loops without sleeping for seconds.
var retryBackoff = backoff

// backoff is the wait before the next attempt when the provider asked for none: 4 seconds after the first failure and 12 after the second, each up to a quarter shorter or longer at random. An overload such as Anthropic's 529 often lasts longer than a few seconds, and the random part keeps many runs that failed together from retrying at the same moment.
func backoff(attempt int) time.Duration {
	base := 4 * time.Second
	for range attempt {
		base *= 3
	}
	return base*3/4 + rand.N(base/2)
}

// failedResponse maps a failed response to the error the request stops with, or returns how long to wait before the next attempt when the failure is a rate limit or a server error that another attempt may survive. attempt is the index of the attempt that failed, counted from 0.
func (options Options) failedResponse(dialect Dialect, response *http.Response, problem problem, redactedMessage string, attempt int) (time.Duration, error) {
	providerRequestID := requestID(response.Header)
	attachMetadata := func(err error) error {
		var identified RequestIdentified
		if providerRequestID != "" && errors.As(err, &identified) {
			identified.SetRequestID(providerRequestID)
		}
		var providerError *core.ProviderError
		if redactedMessage != "" && errors.As(err, &providerError) && providerError.ProviderMessage == "" {
			providerError.ProviderMessage = redactedMessage
		}
		return err
	}
	if problem.contextOverflow() {
		return 0, &core.LimitError{Kind: core.LimitContext, Message: "provider context limit reached"}
	}
	// A signature rejection is retried only by the run loop after a durable epoch reset.
	message := strings.ToLower(problem.Error.Message)
	thinkingSignature := strings.Contains(message, "signature") && (strings.Contains(message, "thinking") || strings.Contains(message, "thought") || strings.Contains(message, "reasoning")) && (strings.Contains(message, "invalid") || strings.Contains(message, "verification failed") || strings.Contains(message, "missing"))
	if response.StatusCode == http.StatusBadRequest && (problem.Error.Code == "invalid_reasoning" || problem.Error.Code == "invalid_encrypted_content" || thinkingSignature) {
		return 0, &core.ReasoningError{}
	}
	// These codes mean the replayed compaction block was changed or placed where the provider does not accept it, which only a rebuild without the block resolves.
	if response.StatusCode == http.StatusBadRequest && slices.Contains([]string{"compaction_block_misplaced", "compaction_signature_invalid", "compaction_content_mismatch"}, problem.Error.Code) {
		return 0, &core.ReasoningError{Checkpoint: true}
	}
	if dialect.Reject != nil {
		if rejection := dialect.Reject(response.StatusCode, problem.Error.Code, providerRequestID, problem.Error.Message); rejection != nil {
			return 0, attachMetadata(rejection)
		}
	}
	if (response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500) && attempt+1 < core.PhysicalAttempts {
		delay, asked := retryAfter(response.Header.Get("Retry-After"))
		if !asked {
			// A 503 insufficient_memory without Retry-After means the local GPU ran out of memory during the request; repeating the same prompt immediately fails the same way.
			if response.StatusCode == http.StatusServiceUnavailable && problem.Error.Code == "insufficient_memory" {
				return 0, attachMetadata(core.ProviderFailure(response.StatusCode, problem.Error.Code, errors.New("provider HTTP 503 insufficient_memory: prompt did not fit in GPU memory; use a shorter prompt or compact the conversation")))
			}
			return retryBackoff(attempt), nil
		}
		if delay <= maxRetryAfter {
			return delay, nil
		}
		// Waiting longer would hold the run while the provider refuses it, and a script can schedule its own retry better, so the request fails at once with the rate limit's exit code.
		return 0, attachMetadata(&core.ProviderError{Cause: core.CauseProviderRateLimit, HTTPStatus: response.StatusCode, Err: fmt.Errorf("provider HTTP %d asks to wait %s before the next request", response.StatusCode, delay.Round(time.Second))})
	}
	code := problem.Error.Code
	if code == "" {
		code = problem.Error.Type
	}
	text := "provider HTTP " + strconv.Itoa(response.StatusCode) + problem.label()
	switch response.StatusCode {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity:
		// These say what was wrong with the request, such as an unknown model or parameter, which the status alone does not. The message can repeat the prompt or a credential, so it is redacted and cut short.
		if redactedMessage != "" {
			text += ": " + redactedMessage
		}
	case http.StatusUnauthorized:
		if options.KeyCommand && options.ProviderName != "" {
			text += fmt.Sprintf("; the key comes from providers.%s.api_key_command", options.ProviderName)
		} else if options.KeyEnv != "" && options.ProviderName != "" {
			text += fmt.Sprintf("; the key comes from %s, which providers.%s.api_key_env names", options.KeyEnv, options.ProviderName)
		}
	}
	return 0, attachMetadata(core.ProviderFailure(response.StatusCode, code, errors.New(text)))
}

// maxShownMessage is the most bytes of a provider's error message that an error shows.
const maxShownMessage = 240

// shownMessage is a provider's error message as an error may show it: on one line, without credentials and at most maxShownMessage bytes.
func (options Options) shownMessage(message string) string {
	// The key is replaced whatever its length, because Redact leaves short values alone and an error body that echoes the key must never show it.
	if options.Key != "" {
		message = strings.ReplaceAll(message, options.Key, "[redacted]")
	}
	message = strings.Join(strings.Fields(textutil.Redact(message)), " ")
	if len(message) <= maxShownMessage {
		return message
	}
	cut := maxShownMessage
	for cut > 0 && !utf8.RuneStart(message[cut]) {
		cut--
	}
	return strings.TrimSpace(message[:cut]) + "..."
}

// overflowPhrases are how servers say that a request does not fit the model's context window: OpenAI and Ollama, Anthropic, vLLM and OpenRouter, llama.cpp, Gemini, and OpenAI's Responses API.
var overflowPhrases = []string{"exceeds the context length", "prompt too long", "prompt is too long", "maximum context length", "exceeds the available context size", "exceeds the maximum number of tokens", "exceeds the context window"}

// contextOverflow reports whether the error says that the request is larger than the model's context window, which compaction can fix.
func (problem problem) contextOverflow() bool {
	if problem.Error.Code == "context_length_exceeded" || problem.Error.Type == "exceed_context_size_error" {
		return true
	}
	message := strings.ToLower(problem.Error.Message)
	for _, phrase := range overflowPhrases {
		if strings.Contains(message, phrase) {
			return true
		}
	}
	return false
}

// requestIDPattern accepts the short identifiers providers return in their request-ID headers. Anything else is ignored, because only an identifier is safe to store and print.
var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

// requestID returns the identifier a provider gives each request, which its support asks for. OpenAI and oiu send x-request-id, Anthropic sends request-id, and OpenAI's subscription route sends x-oai-request-id.
func requestID(header http.Header) string {
	for _, name := range []string{"X-Request-Id", "Request-Id", "X-Oai-Request-Id"} {
		if value := strings.TrimSpace(header.Get(name)); requestIDPattern.MatchString(value) {
			return value
		}
	}
	return ""
}

// problem is the part of a provider's JSON error body that uio reads. OpenAI-compatible servers and Anthropic both nest it under "error".
type problem struct {
	Error struct {
		Code    string
		Type    string
		Message string
	}
}

// parseProblem reads each field of an error body on its own, because servers disagree on types: vLLM, for example, sends a numeric code, which would make decoding the whole object fail and lose the type too. Non-JSON bodies give an empty problem, and the HTTP status alone then drives retries and diagnostics.
func parseProblem(body []byte) problem {
	var result problem
	var envelope struct {
		Error map[string]json.RawMessage `json:"error"`
	}
	// Gemini's OpenAI-compatible endpoint wraps the error object in a list of one.
	var list []json.RawMessage
	if json.Unmarshal(body, &list) == nil && len(list) == 1 {
		body = list[0]
	}
	if json.Unmarshal(body, &envelope) != nil {
		return result
	}
	// vLLM puts the fields of its error at the top level, beside "object": "error".
	if envelope.Error == nil {
		_ = json.Unmarshal(body, &envelope.Error)
	}
	_ = json.Unmarshal(envelope.Error["code"], &result.Error.Code)
	_ = json.Unmarshal(envelope.Error["type"], &result.Error.Type)
	_ = json.Unmarshal(envelope.Error["message"], &result.Error.Message)
	// Google APIs name the kind of error in status, such as RESOURCE_EXHAUSTED, and give only the HTTP status as the code.
	if result.Error.Type == "" {
		_ = json.Unmarshal(envelope.Error["status"], &result.Error.Type)
	}
	// Anthropic names compaction errors in a nested details object rather than in a code field.
	if result.Error.Code == "" {
		var details struct {
			Code string `json:"error_code"`
		}
		_ = json.Unmarshal(envelope.Error["details"], &details)
		result.Error.Code = details.Code
	}
	return result
}

// identifierPattern accepts the short machine names providers use for error types and codes. Anything else could be free text that repeats the prompt or repository content, so it is left out.
var identifierPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// label is the " (type, code)" suffix of a failed request's error, holding only the parts that are identifiers, or "" when neither is.
func (problem problem) label() string {
	var parts []string
	for _, part := range []string{problem.Error.Type, problem.Error.Code} {
		if identifierPattern.MatchString(part) && !slices.Contains(parts, part) {
			parts = append(parts, part)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

// tracedBody delays the trace result until the body is closed. HTTP/2 write callbacks can follow response headers, so observations are retained until stream cleanup. Closing is an observation boundary, not a guarantee that every optional HTTP trace hook ran.
type tracedBody struct {
	io.ReadCloser
	finish func()
	once   sync.Once
}

// Close closes the body and then reports the trace exactly once, however often Close is called.
func (body *tracedBody) Close() error {
	err := body.ReadCloser.Close()
	body.once.Do(body.finish)
	return err
}

// Limit is the largest provider response the adapter reads, which defaults to 8 MiB when the settings give no value.
func (options Options) Limit() int64 {
	if options.ResponseBytes > 0 {
		return options.ResponseBytes
	}
	return 8 << 20
}

// CheckContext refuses a request whose estimated input and core.StepReserve exceed the context window, before anything is sent. The estimate is the request's, which the agent loop starts from the input tokens the provider reported for the previous request; zero means unknown, and the input is then estimated from the request's size in bytes. Comparing bytes with the window directly would refuse requests at about a third of their real size.
func (options Options) CheckContext(estimate int64, size int) error {
	if options.ContextWindow <= 0 {
		return nil
	}
	if estimate == 0 {
		estimate = options.Density.RequestTokens(int64(size))
	}
	if estimate+core.StepReserve(options.ContextWindow, int64(options.MaxOutput), options.Tools) > options.ContextWindow {
		return &core.LimitError{Kind: core.LimitContext, Message: fmt.Sprintf("estimated context of %d tokens plus the room for the next step exceeds the %d-token window", estimate, options.ContextWindow)}
	}
	return nil
}
