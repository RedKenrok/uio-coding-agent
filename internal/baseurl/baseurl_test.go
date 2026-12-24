package baseurl

import (
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestParse protects the base_url rules: an HTTP URL keeps its form, and a unix URL names an absolute socket path, optionally below the home folder, with an optional API root.
func TestParse(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, testCase := range []struct{ input, base, socket string }{
		{"http://localhost:8000/v1/", "http://localhost:8000/v1", ""},
		{"https://api.example.com/v1", "https://api.example.com/v1", ""},
		{"unix:///run/model.sock", "http://localhost/v1", "/run/model.sock"},
		{"unix:///run/model.sock?path=/api/v1/", "http://localhost/api/v1", "/run/model.sock"},
		{"unix://~/run/model.sock", "http://localhost/v1", filepath.Join(home, "run", "model.sock")},
		{"unix:///run/my%20model.sock", "http://localhost/v1", "/run/my model.sock"},
	} {
		address, err := Parse(testCase.input)
		if err != nil || address.Base != testCase.base || address.Socket != testCase.socket {
			t.Fatalf("%s: %+v %v", testCase.input, address, err)
		}
	}
	for _, input := range []string{
		"unix:run/model.sock",
		"unix://host/run/model.sock",
		"unix://user:secret@/run/model.sock",
		"unix:///run/model.sock?root=/v1",
		"unix:///run/model.sock?path=v1",
		"unix:///run/model.sock#fragment",
		"unix:///" + strings.Repeat("a", 120) + ".sock",
		"ftp://example.com",
		"http://user:secret@example.com/v1",
		"http://example.com/v1?key=1",
		"localhost:8000",
	} {
		if _, err := Parse(input); err == nil {
			t.Fatal("accepted", input)
		}
	}
}

// TestSocketClient checks that a request for the address's base URL reaches the server on the socket with localhost as its Host header, and that a missing socket gets the message that names it.
func TestSocketClient(t *testing.T) {
	// t.TempDir is too long for a socket path on macOS, which allows 103 bytes.
	directory, err := os.MkdirTemp("", "uio-socket-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	socket := filepath.Join(directory, "model.sock")
	address, err := Parse("unix://" + socket + "?path=/api/v1")
	if err != nil {
		t.Fatal(err)
	}
	client := address.Client(&http.Client{})
	if _, err = client.Get(address.Base + "/models"); err == nil || !errors.Is(address.Explain(err), ErrOffline) || !strings.Contains(address.Explain(err).Error(), "cannot connect to the socket "+socket+": no such file; is the server running?") {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := http.Server{Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write([]byte(request.Host + " " + request.URL.Path))
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	response, err := client.Get(address.Base + "/models")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body := make([]byte, 64)
	count, _ := response.Body.Read(body)
	if got := string(body[:count]); got != "localhost /api/v1/models" {
		t.Fatal(got)
	}
	if err := address.Explain(errors.New("other")); err.Error() != "other" {
		t.Fatal(err)
	}
}
