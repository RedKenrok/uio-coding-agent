// Package baseurl reads a provider's base_url, which names either an HTTP server or a Unix socket, and connects to it. Every request to a provider, model listings included, goes through Parse, so a socket works the same way for every protocol.
package baseurl

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

// ErrOffline matches, with errors.Is, a connection that failed because no server listens on the socket. A caller that asks many providers can then say that this one is offline instead of showing the whole message.
var ErrOffline = errors.New("the server is offline")

// connectError is a failure to connect to a socket. offline is true when no server listens on it, unlike a socket that this user may not open.
type connectError struct {
	message string
	offline bool
}

// Error names the socket and the reason.
func (failure *connectError) Error() string { return failure.message }

// Is matches ErrOffline when no server listens on the socket.
func (failure *connectError) Is(target error) bool { return target == ErrOffline && failure.offline }

// DefaultRoot is the API root inside a server on a socket when its URL names none. Every server uio supports serves its API below /v1.
const DefaultRoot = "/v1"

// Address is where the requests of one provider go.
type Address struct {
	// Base is the HTTP URL that request paths such as /chat/completions are appended to, without a trailing slash. For a socket it is http://localhost followed by the API root: the socket replaces only the connection, and servers expect localhost as the Host header.
	Base string
	// Socket is the absolute path of the Unix socket, or empty for an HTTP or HTTPS server.
	Socket string
}

// Host names where requests to baseURL go: the host and port of an HTTP or HTTPS URL, or "unix:" and the socket path. Two base URLs with the same host reach the same server, whatever their paths. An invalid URL gives "".
func Host(baseURL string) string {
	address, err := Parse(baseURL)
	if err != nil {
		return ""
	}
	if address.Socket != "" {
		return "unix:" + address.Socket
	}
	parsed, err := url.Parse(address.Base)
	if err != nil {
		return ""
	}
	return parsed.Host
}

// IsSocket reports whether baseURL names a Unix socket. It does not validate the URL.
func IsSocket(baseURL string) bool {
	return strings.HasPrefix(strings.ToLower(baseURL), "unix:")
}

// Parse reads a base_url. An http or https URL needs a host and takes no credentials, query or fragment. A unix URL names the socket by its absolute path, with ~/ at its start for the home folder, and takes only a path query that names the API root, such as unix:///run/model.sock?path=/api/v1.
func Parse(baseURL string) (Address, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return Address{}, errors.New("base_url must be an http, https or unix URL")
	}
	switch parsed.Scheme {
	case "http", "https":
		if parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return Address{}, errors.New("base_url must be an http or https URL without credentials, query or fragment, or a unix socket URL such as unix:///run/model.sock")
		}
		return Address{Base: strings.TrimRight(baseURL, "/")}, nil
	case "unix":
		return parseSocket(parsed)
	}
	return Address{}, errors.New("base_url must be an http, https or unix URL")
}

// parseSocket reads a unix URL. The socket path and the API root are both paths, and nothing in /run/model.sock/v1 says where one ends, so the root goes in the query instead. Looking for the file on disk would fail exactly when the server is not running yet, which is when a clear error matters most.
func parseSocket(parsed *url.URL) (Address, error) {
	socket := parsed.Path
	switch {
	case parsed.Host == "~" && strings.HasPrefix(socket, "/"):
		home, err := os.UserHomeDir()
		if err != nil {
			return Address{}, fmt.Errorf("base_url starts with ~/, but the home folder is unknown: %w", err)
		}
		socket = filepath.Join(home, socket)
	case parsed.Host != "" || parsed.Opaque != "" || !strings.HasPrefix(socket, "/"):
		return Address{}, errors.New("a unix base_url names the socket by its absolute path, such as unix:///run/model.sock or unix://~/run/model.sock")
	}
	if parsed.User != nil || parsed.Fragment != "" {
		return Address{}, errors.New("a unix base_url takes no credentials or fragment")
	}
	root := DefaultRoot
	for key, values := range parsed.Query() {
		if key != "path" || len(values) != 1 || !strings.HasPrefix(values[0], "/") {
			return Address{}, errors.New("the only query a unix base_url takes is path, the API root inside the server, such as ?path=/api/v1")
		}
		root = values[0]
	}
	if len(socket) > maxSocketPath {
		return Address{}, fmt.Errorf("the socket path %s is %d bytes, and macOS allows at most %d", socket, len(socket), maxSocketPath)
	}
	return Address{Base: "http://localhost" + strings.TrimRight(root, "/"), Socket: filepath.Clean(socket)}, nil
}

// maxSocketPath is the longest socket path the kernel accepts: the size of sun_path in struct sockaddr_un, less the closing zero byte. Checking it here gives an error that names the limit instead of a vague one at the first request.
const maxSocketPath = 103

// Client returns client with every connection going to the socket when the address names one. The request URL then only carries the path and the Host header, and an HTTP proxy from the environment is never used, because the socket is on this machine.
func (address Address) Client(client *http.Client) *http.Client {
	if address.Socket == "" {
		return client
	}
	socketClient := *client
	socketClient.Transport = socketTransport(address.Socket)
	return &socketClient
}

// socketTransports holds one transport per socket path, so the requests of a run reuse the connections a server keeps open instead of opening one per request and leaving the old ones idle.
var socketTransports sync.Map

// socketTransport returns the transport whose every connection goes to the socket, creating it on first use.
func socketTransport(socket string) *http.Transport {
	if existing, ok := socketTransports.Load(socket); ok {
		return existing.(*http.Transport)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, "unix", socket)
	}
	actual, _ := socketTransports.LoadOrStore(socket, transport)
	return actual.(*http.Transport)
}

// Explain turns a failure to connect to the socket into one message that names the socket and asks whether the server runs. A missing file, a socket nobody listens on and a refused connection all mean that, so they share it. A missing server also matches ErrOffline. Other errors pass unchanged.
func (address Address) Explain(err error) error {
	var operation *net.OpError
	if address.Socket == "" || !errors.As(err, &operation) || operation.Op != "dial" {
		return err
	}
	reason, offline := "the connection failed", false
	switch {
	case errors.Is(err, syscall.ENOENT):
		reason, offline = "no such file", true
	case errors.Is(err, syscall.ECONNREFUSED):
		reason, offline = "nothing listens on it", true
	case errors.Is(err, syscall.EACCES):
		reason = "permission denied"
	}
	return &connectError{message: fmt.Sprintf("cannot connect to the socket %s: %s; is the server running?", address.Socket, reason), offline: offline}
}
