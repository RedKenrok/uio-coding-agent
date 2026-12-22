package transport

import (
	"crypto/tls"
	"net/http/httptrace"
	"sync"
	"time"
)

// TraceEvent is one timed step of a request attempt, such as a DNS lookup or a connection, for "uio" timing reports. Network and address are set only for connection steps.
type TraceEvent struct {
	Address   string  `json:"address,omitempty"`
	Network   string  `json:"network,omitempty"`
	Stage     string  `json:"stage"`
	ElapsedMS float64 `json:"elapsed_ms"`
	Reused    *bool   `json:"reused,omitempty"`
	Protocol  string  `json:"negotiated_protocol,omitempty"`
	Failed    bool    `json:"failed,omitempty"`
}

// TraceAttempt is the ordered list of trace events of one physical request attempt. Dropped counts events past the cap, so a pathological connection cannot grow the report without bound.
type TraceAttempt struct {
	Attempt int          `json:"attempt"`
	Events  []TraceEvent `json:"events"`
	Dropped int          `json:"dropped_events"`
}

// attemptTrace returns the HTTP client trace hooks for one attempt and a function that returns what they recorded. Callbacks may overlap during address racing, so each records its own monotonic offset from the start instead of summing spans.
func attemptTrace(start time.Time, attempt int) (*httptrace.ClientTrace, func() TraceAttempt) {
	var mutex sync.Mutex
	result := TraceAttempt{Attempt: attempt}
	record := func(stage string, failed bool, reused *bool, protocol string) {
		mutex.Lock()
		defer mutex.Unlock()
		if len(result.Events) >= 64 {
			result.Dropped++
			return
		}
		result.Events = append(result.Events, TraceEvent{Stage: stage, ElapsedMS: float64(time.Since(start).Nanoseconds()) / 1e6, Failed: failed, Reused: reused, Protocol: protocol})
	}
	addressEvent := func(stage, network, address string, failed bool) {
		mutex.Lock()
		defer mutex.Unlock()
		if len(result.Events) >= 64 {
			result.Dropped++
			return
		}
		result.Events = append(result.Events, TraceEvent{Stage: stage, ElapsedMS: float64(time.Since(start).Nanoseconds()) / 1e6, Network: network, Address: address, Failed: failed})
	}
	trace := &httptrace.ClientTrace{
		DNSStart:          func(httptrace.DNSStartInfo) { record("dns_start", false, nil, "") },
		DNSDone:           func(info httptrace.DNSDoneInfo) { record("dns_done", info.Err != nil, nil, "") },
		ConnectStart:      func(network, address string) { addressEvent("connect_start", network, address, false) },
		ConnectDone:       func(network, address string, err error) { addressEvent("connect_done", network, address, err != nil) },
		TLSHandshakeStart: func() { record("tls_start", false, nil, "") },
		TLSHandshakeDone: func(state tls.ConnectionState, err error) {
			record("tls_done", err != nil, nil, state.NegotiatedProtocol)
		},
		GotConn:              func(info httptrace.GotConnInfo) { reused := info.Reused; record("got_connection", false, &reused, "") },
		WroteHeaders:         func() { record("headers_written", false, nil, "") },
		WroteRequest:         func(info httptrace.WroteRequestInfo) { record("request_written", info.Err != nil, nil, "") },
		GotFirstResponseByte: func() { record("first_response_byte", false, nil, "") },
	}
	finish := func() TraceAttempt {
		mutex.Lock()
		defer mutex.Unlock()
		snapshot := result
		snapshot.Events = append([]TraceEvent(nil), result.Events...)
		return snapshot
	}
	return trace, finish
}
