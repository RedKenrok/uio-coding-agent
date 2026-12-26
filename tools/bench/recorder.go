package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// recorderCounts are the observations the recording provider makes while one workload runs: request and connection counts, bytes and the hashes that show whether the requests stayed semantically identical between samples.
type recorderCounts struct {
	requests         int
	connections      int
	bytes            int64
	failures         int
	requestHash      string
	semanticHash     string
	cacheKeyHash     string
	normalizedHash   string
	proxyRequests    int
	proxyConnections int
	// postBytes lists each POST body size of the current workload in arrival order.
	postBytes []int64
	// prefix compares each POST of the current workload with the POST before it.
	prefix []prefixStep
}

// recorder is a local TLS server that stands in for a real provider. It replays scripted responses, counts what the binary under test sends and checks each request against the previous one, so the benchmark never depends on a real network or a real model.
type recorder struct {
	mutex  sync.Mutex
	counts recorderCounts
	server *httptest.Server
	caPath string
	proxy  *httptest.Server
	mode   string
	root   string
	// latency is the scripted delay each task command sleeps before its real work.
	latency time.Duration
	// task selects the first step of the task workload.
	task taskVariant
	// lists records whether the measured binary declares the Bash command list schema, read from each request, so one recorder serves binaries from before and after lists.
	lists bool
	// pending lists output markers of commands that were still running when the previous task request was sent; the next request must deliver them.
	pending  []string
	workload string
	step     int
	previous []json.RawMessage
	// lastPrompt and lastKey describe the latest POST in prompt order. The seed values are the final POST of the seeded conversation: every sample restores that conversation, so each sample's first POST is compared with them rather than with the sample before.
	lastPrompt, seedPrompt []byte
	lastKey, seedKey       string
	seeded                 bool
}

// begin resets the per-workload counters before an invocation. The prompt and cache key of the first workload are kept as the seed reference, so later workloads on a restored conversation are compared against the same starting point.
func (recorder *recorder) begin(operation string) {
	recorder.mutex.Lock()
	defer recorder.mutex.Unlock()
	recorder.workload, recorder.step, recorder.previous, recorder.pending = operation, 0, nil, nil
	recorder.counts.semanticHash, recorder.counts.cacheKeyHash, recorder.counts.normalizedHash = "", "", ""
	recorder.counts.postBytes, recorder.counts.prefix = nil, nil
	if !recorder.seeded {
		recorder.seedPrompt, recorder.seedKey, recorder.seeded = recorder.lastPrompt, recorder.lastKey, true
	}
	recorder.lastPrompt, recorder.lastKey = recorder.seedPrompt, recorder.seedKey
}

// snapshot returns a copy of the counters that is safe to read while the server keeps handling requests. A nil recorder (fake provider cases) yields zero counts.
func (recorder *recorder) snapshot() recorderCounts {
	if recorder == nil {
		return recorderCounts{}
	}
	recorder.mutex.Lock()
	defer recorder.mutex.Unlock()
	counts := recorder.counts
	counts.postBytes = append([]int64(nil), recorder.counts.postBytes...)
	counts.prefix = append([]prefixStep(nil), recorder.counts.prefix...)
	return counts
}

// newRecorder starts a recorder in the default loopback network mode.
func newRecorder(protocol, root string) (*recorder, error) {
	return newRecorderWithMode(protocol, root, "loopback")
}

// newRecorderWithMode starts a recorder with a throwaway certificate authority and serves the given protocol. The mode selects the network condition to simulate (hostname, HTTP/2, delay, TLS failure or proxy failure), so each condition can be measured against the same server code.
func newRecorderWithMode(protocol, root, mode string) (*recorder, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "uio synthetic benchmark"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}, DNSNames: []string{"localhost"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	encodedKey, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	recorder := &recorder{caPath: filepath.Join(root, "benchmark-ca.pem"), mode: mode, root: root}
	if err = os.WriteFile(recorder.caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: encodedKey}), 0600); err != nil {
		return nil, err
	}
	if err = os.Mkdir(filepath.Join(root, "certs-empty"), 0700); err != nil {
		return nil, err
	}
	recorder.server = httptest.NewUnstartedServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		content, readErr := io.ReadAll(io.LimitReader(request.Body, (16<<20)+1))
		var body struct {
			Model    string
			Stream   bool
			Messages []json.RawMessage
			Input    json.RawMessage
			Contents []json.RawMessage
		}
		parseErr := json.Unmarshal(content, &body)
		path := map[string]string{"openai-chat": "/chat/completions", "openai-responses": "/responses", "anthropic": "/messages", "gemini": "/models/fixture:streamGenerateContent"}[protocol]
		authValid := false
		switch protocol {
		case "anthropic":
			authValid = request.Header.Get("x-api-key") == "synthetic-benchmark" && request.Header.Get("Authorization") == ""
		case "gemini":
			authValid = request.Header.Get("x-goog-api-key") == "synthetic-benchmark" && request.Header.Get("Authorization") == "" && request.URL.RawQuery == "alt=sse"
		default:
			authValid = request.Header.Get("Authorization") == "Bearer synthetic-benchmark" && request.Header.Get("x-api-key") == ""
		}
		bodyValid := (protocol == "gemini" && len(body.Contents) > 0) || (protocol != "gemini" && body.Model == "fixture" && body.Stream && (len(body.Messages) > 0 || len(body.Input) > 0))
		valid := readErr == nil && len(content) <= 16<<20 && parseErr == nil && request.Method == http.MethodPost && request.URL.Path == path && authValid && bodyValid
		recorder.mutex.Lock()
		recorder.counts.requests++
		recorder.counts.bytes += int64(len(content))
		recorder.counts.postBytes = append(recorder.counts.postBytes, int64(len(content)))
		digest := sha256.Sum256(content)
		recorder.counts.requestHash = fmt.Sprintf("%x", digest)
		semantic, cacheKey, hashErr := requestHashes(content)
		// Ordered chains compare every physical POST, including retries and tool continuations.
		recorder.counts.semanticHash = fmt.Sprintf("%x", sha256.Sum256([]byte(recorder.counts.semanticHash+semantic)))
		recorder.counts.cacheKeyHash = fmt.Sprintf("%x", sha256.Sum256([]byte(recorder.counts.cacheKeyHash+cacheKey)))
		normalized, normalizeErr := normalizedRequestHash(content, recorder.root)
		recorder.counts.normalizedHash = fmt.Sprintf("%x", sha256.Sum256([]byte(recorder.counts.normalizedHash+normalized)))
		prompt, key, orderErr := promptOrder(content)
		comparison := prefixStep{Shared: sharedPrefix(recorder.lastPrompt, prompt), Previous: len(recorder.lastPrompt), KeyChanged: recorder.lastPrompt != nil && key != recorder.lastKey}
		recorder.counts.prefix = append(recorder.counts.prefix, comparison)
		recorder.lastPrompt, recorder.lastKey = prompt, key
		recorder.step++
		recorder.lists = bytes.Contains(content, []byte(`"commands"`))
		step, workload, latency, task, lists := recorder.step, recorder.workload, recorder.latency, recorder.task, recorder.lists
		if workload == "skill" && !bytes.Contains(content, []byte("Explicitly requested skill: global-0000")) {
			valid = false
		}
		items, itemErr := replayItems(content)
		if itemErr != nil || step > 1 && strings.HasPrefix(workload, "tool") && !verifyContinuation(recorder.previous, items, workload) {
			valid = false
		}
		if workload == "task" && itemErr == nil {
			var ok bool
			if recorder.pending, ok = verifyTaskRequest(recorder.previous, items, step, task.script(), recorder.pending); !ok {
				valid = false
			}
		}
		recorder.previous = items
		if hashErr != nil || normalizeErr != nil || orderErr != nil {
			valid = false
		}
		if !valid {
			recorder.counts.failures++
		}
		recorder.mutex.Unlock()
		if !valid {
			responseWriter.WriteHeader(http.StatusBadRequest)
			return
		}
		if workload == "retry" && step == 1 {
			responseWriter.Header().Set("Retry-After", "0")
			responseWriter.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(responseWriter, `{"error":{"message":"synthetic retry"},"usage":{"prompt_tokens":0,"completion_tokens":0,"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}`)
			return
		}
		responseWriter.Header().Set("Content-Type", "text/event-stream")
		if workload == "cancel" {
			_, _ = io.WriteString(responseWriter, ": synthetic pending stream\n\n")
			responseWriter.(http.Flusher).Flush()
			<-request.Context().Done()
			return
		}
		var response string
		switch protocol {
		case "openai-chat":
			response = "data: {\"id\":\"synthetic\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n"
		case "openai-responses":
			response = "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"synthetic\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}],\"usage\":{\"input_tokens\":100,\"output_tokens\":2}}}\n\n"
		case "anthropic":
			response = "data: {\"type\":\"message_start\",\"message\":{\"id\":\"synthetic\",\"usage\":{\"input_tokens\":100}}}\n\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"ok\"}}\n\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\ndata: {\"type\":\"message_stop\"}\n\n"
		case "gemini":
			response = "data: {\"responseId\":\"synthetic\",\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":100,\"candidatesTokenCount\":2}}\n\n"
		}
		if (workload == "tools" || workload == "tool-large" || workload == "tool-flood") && step == 1 || workload == "tool-repeat" && step <= 3 {
			var fixtureErr error
			response, fixtureErr = toolFixture(protocol, workload, step, lists)
			if fixtureErr != nil {
				responseWriter.WriteHeader(http.StatusInternalServerError)
				return
			}
		}
		if workload == "task" {
			var fixtureErr error
			response, fixtureErr = taskFixture(protocol, step, latency, task, lists)
			if fixtureErr != nil {
				responseWriter.WriteHeader(http.StatusInternalServerError)
				return
			}
		}
		if protocol == "openai-chat" && bytes.Contains(content, []byte("The context window is full: summarize the conversation above")) {
			var fixtureErr error
			response, fixtureErr = compactFixture(body.Messages)
			if fixtureErr != nil {
				recorder.mutex.Lock()
				recorder.counts.failures++
				recorder.mutex.Unlock()
				responseWriter.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		if _, err := io.WriteString(responseWriter, response); err != nil {
			recorder.mutex.Lock()
			recorder.counts.failures++
			recorder.mutex.Unlock()
		}
	}))
	recorder.server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{encodedKey}, PrivateKey: key}}}
	recorder.server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			recorder.mutex.Lock()
			recorder.counts.connections++
			recorder.mutex.Unlock()
			if mode == "delay" {
				time.Sleep(20 * time.Millisecond)
			}
		}
	}
	recorder.server.EnableHTTP2 = mode == "h2"
	recorder.server.StartTLS()
	if mode == "proxy-failure" {
		recorder.proxy = httptest.NewUnstartedServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
			recorder.mutex.Lock()
			recorder.counts.proxyRequests++
			recorder.mutex.Unlock()
			responseWriter.WriteHeader(http.StatusProxyAuthRequired)
		}))
		recorder.proxy.Config.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				recorder.mutex.Lock()
				recorder.counts.proxyConnections++
				recorder.mutex.Unlock()
			}
		}
		// The connection callback must be in place before the server accepts its first connection.
		recorder.proxy.Start()
	}
	return recorder, nil

}

// endpoint returns the base URL the binary should use. The hostname and proxy-failure modes change the host name so the benchmark covers name resolution and proxy routing.
func (recorder *recorder) endpoint() string {
	if recorder.mode == "hostname" {
		return strings.Replace(recorder.server.URL, "127.0.0.1", "localhost", 1)
	}
	if recorder.mode == "proxy-failure" {
		return strings.Replace(recorder.server.URL, "127.0.0.1", "benchmark.invalid", 1)
	}
	return recorder.server.URL
}

// close stops the server and the optional proxy.
func (recorder *recorder) close() {
	if recorder.proxy != nil {
		recorder.proxy.Close()
	}
	recorder.server.Close()
}
