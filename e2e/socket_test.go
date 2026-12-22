package e2e

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// serveOnSocket serves the recorder's handler on a Unix socket as well, adds the model list that uio models reads, and points the recorder's settings at the socket. It returns the socket's path.
func serveOnSocket(t *testing.T, recorder *protocolRecorder) string {
	t.Helper()
	// t.TempDir is too long for a socket path on macOS, which allows 103 bytes.
	directory, err := os.MkdirTemp("", "uio-socket-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	socket := filepath.Join(directory, "model.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := http.Server{Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/models" {
			_, _ = writer.Write([]byte(`{"data":[{"id":"fixture"}],"has_more":false}`))
			return
		}
		recorder.server.Config.Handler.ServeHTTP(writer, request)
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	recorder.baseURL = "unix://" + socket + "?path=/"
	return socket
}

// TestProvidersOnUnixSocket runs a tool-using prompt and lists the models of a server that listens only on a Unix socket, for each protocol. Only the connection changes, so the turn runs as it does over TCP.
func TestProvidersOnUnixSocket(t *testing.T) {
	for protocol, provider := range map[string]string{"openai-chat": "chat", "openai-responses": "responses", "anthropic": "native"} {
		t.Run(protocol, func(t *testing.T) {
			fixture := setup(t)
			recorder := newProtocolRecorder(t, "printf OK > socket-tool.txt")
			serveOnSocket(t, recorder)
			recorder.configure(fixture, protocol)
			output, _ := fixture.runReal(0, "--trust", "read code")
			if output != "final <>&\n" {
				t.Fatal(output)
			}
			if content, err := os.ReadFile(filepath.Join(fixture.workingDirectory, "socket-tool.txt")); err != nil || string(content) != "OK" {
				t.Fatal("Bash did not run", err)
			}
			if requests := recorder.snapshot(); len(requests) != 2 {
				t.Fatal(len(requests))
			}
			fixture.runReal(0, "models", "refresh", provider)
			if listed, _ := fixture.runReal(0, "models", provider); !strings.Contains(listed, provider+"/fixture") {
				t.Fatal(listed)
			}
		})
	}
}

// TestMissingSocketNamesIt checks that a socket nobody serves fails the run as an unavailable provider, with a message that names the socket and asks whether the server runs.
func TestMissingSocketNamesIt(t *testing.T) {
	fixture := setup(t)
	recorder := newProtocolRecorder(t, "")
	socket := serveOnSocket(t, recorder)
	recorder.baseURL = "unix://" + socket + ".missing?path=/"
	recorder.configure(fixture, "openai-chat")
	_, stderr := fixture.runReal(9, "--trust", "hello")
	if !strings.Contains(stderr, "cannot connect to the socket "+socket+".missing: no such file; is the server running?") {
		t.Fatal(stderr)
	}
}
