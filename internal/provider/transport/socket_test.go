package transport

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestRequestsOverUnixSocket sends the request of each protocol to a server on a Unix socket. The request must arrive below the API root that the URL names, with localhost as its Host header, a missing socket must fail with the message that names it, and many requests share one connection that the server keeps open.
func TestRequestsOverUnixSocket(t *testing.T) {
	// t.TempDir is too long for a socket path on macOS, which allows 103 bytes.
	directory, err := os.MkdirTemp("", "uio-socket-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	socket := filepath.Join(directory, "model.sock")
	options := Options{URL: "unix://" + socket + "?path=/api/v1"}
	_, err = options.Send(context.Background(), Dialect{Path: "/chat/completions"}, core.Request{}, []byte("{}"))
	if err == nil || !strings.Contains(err.Error(), "cannot connect to the socket "+socket+": no such file; is the server running?") {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var host, path string
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		host, path = request.Host, request.URL.Path
		_, _ = writer.Write([]byte("data: {}\n\n"))
	}))
	var connections atomic.Int32
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.Listener = listener
	server.Start()
	defer server.Close()
	for _, protocolPath := range []string{"/chat/completions", "/responses", "/messages"} {
		response, err := options.Send(context.Background(), Dialect{Path: protocolPath}, core.Request{}, []byte("{}"))
		if err != nil {
			t.Fatal(protocolPath, err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		if host != "localhost" || path != "/api/v1"+protocolPath {
			t.Fatal(protocolPath, host, path)
		}
	}
	// A run sends many requests; while the server keeps its connection open, they all share it.
	for range 50 {
		response, err := options.Send(context.Background(), Dialect{Path: "/chat/completions"}, core.Request{}, []byte("{}"))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}
	if opened := connections.Load(); opened != 1 {
		t.Fatalf("requests to one socket opened %d connections", opened)
	}
}
