// Package netproxy is the network proxy of the shell sandbox's proxy mode. It runs in the uio process, outside the sandbox, and is the only network address sandboxed commands can reach. It lets a connection through only to an allowed host name on port 80 or 443, and never to a local, private, shared or link-local address, so a command can download dependencies but cannot reach any other host, a service on the local network or a cloud metadata service. An allowed host may still accept data: a package registry accepts a publish with a token, so the proxy limits where data can go, not whether it can leave. It speaks HTTP (plain requests and CONNECT) and SOCKS5 on one port, and never decrypts TLS.
package netproxy

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// BuiltinDomains are the package registries and download hosts allowed unless sandbox.builtin_domains is false: Go modules, npm, PyPI, crates.io, RubyGems, Maven Central, Packagist, NuGet, Hex, pub.dev and the download hosts of GitHub archives and release files. github.com and storage.googleapis.com are left out, because they accept uploads from anyone with an account, which would let a command send the project anywhere; a project that needs them names them in sandbox.allowed_domains.
var BuiltinDomains = []string{
	"proxy.golang.org", "sum.golang.org",
	"registry.npmjs.org", "registry.yarnpkg.com",
	"pypi.org", "files.pythonhosted.org",
	"crates.io", "static.crates.io", "index.crates.io",
	"rubygems.org", "index.rubygems.org",
	"repo.maven.apache.org", "repo1.maven.org",
	"repo.packagist.org", "packagist.org",
	"api.nuget.org",
	"repo.hex.pm",
	"pub.dev",
	"codeload.github.com", "objects.githubusercontent.com", "release-assets.githubusercontent.com",
}

// Proxy is a running proxy. Close stops accepting new connections and closes active tunnels.
type Proxy struct {
	listener net.Listener
	allowed  []string
	// lookup resolves host names; tests replace it.
	lookup func(ctx context.Context, host string) ([]net.IPAddr, error)
	// localAllowed lets tests reach their own servers on the loopback address.
	localAllowed bool
	// handshakeTimeout bounds how long a client may take to finish the HTTP or SOCKS5 handshake before the proxy closes the connection.
	handshakeTimeout time.Duration
	// semaphore caps concurrent client connections so a runaway sandboxed process cannot exhaust goroutines or file descriptors.
	semaphore chan struct{}
	lock      sync.Mutex
	closed    bool
	active    map[net.Conn]struct{}
	// refused holds each refusal once, with the number of the latest one, so a command that retries a host for the whole run does not grow the list. refusals counts every refusal, which gives Refused its positions.
	refused  map[Refusal]int
	refusals int
}

// Reason is why the proxy refused a connection.
type Reason int

const (
	// HostNotAllowed is a host that no allowed name covers, which the user can allow.
	HostNotAllowed Reason = iota
	// PortClosed is a port other than 80 and 443, which no setting opens in the proxy.
	PortClosed
	// LocalAddress is a name that leads to this machine or a private network, which stays closed for an allowed host too.
	LocalAddress
)

// Refusal is a destination the proxy refused and the reason. Port is set only when the port is the reason.
type Refusal struct {
	Host, Port string
	Reason     Reason
}

// refusedError is the answer to a client whose destination the rules refuse, as opposed to a network fault.
type refusedError struct{ message string }

// Error returns the message the client reads.
func (refused *refusedError) Error() string { return refused.message }

// dialTimeout bounds how long the proxy waits for a host, so a command that names an unreachable host fails like a direct connection would. defaultHandshakeTimeout bounds idle client handshakes, and defaultMaxConnections bounds concurrent connections through one proxy.
const (
	dialTimeout             = 30 * time.Second
	defaultHandshakeTimeout = 10 * time.Second
	defaultMaxConnections   = 128
)

// Start listens on a free port of the loopback address and serves until Close. allowed lists host names; "*.example.com" allows every name below example.com.
func Start(allowed []string) (*Proxy, error) {
	return startWithLimits(allowed, defaultHandshakeTimeout, defaultMaxConnections)
}

// startWithLimits constructs a Proxy with explicit handshake timeout and concurrency cap before starting its accept loop so tests can configure tight limits without racing with serve.
func startWithLimits(allowed []string, handshake time.Duration, maxConnections int) (*Proxy, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	proxy := &Proxy{
		listener:         listener,
		allowed:          allowed,
		lookup:           net.DefaultResolver.LookupIPAddr,
		handshakeTimeout: handshake,
		semaphore:        make(chan struct{}, maxConnections),
		active:           map[net.Conn]struct{}{},
	}
	go proxy.serve()
	return proxy, nil
}

// Port is the port the proxy listens on.
func (proxy *Proxy) Port() int { return proxy.listener.Addr().(*net.TCPAddr).Port }

// Close stops accepting connections and closes all active client and upstream connections so cancelled runs leave no lingering tunnels behind.
func (proxy *Proxy) Close() error {
	proxy.lock.Lock()
	proxy.closed = true
	connections := make([]net.Conn, 0, len(proxy.active))
	for connection := range proxy.active {
		connections = append(connections, connection)
	}
	clear(proxy.active)
	proxy.lock.Unlock()
	err := proxy.listener.Close()
	for _, connection := range connections {
		_ = connection.Close()
	}
	return err
}

// track registers an open connection for shutdown cleanup, closing it immediately and returning false if the proxy is already closed.
func (proxy *Proxy) track(connection net.Conn) bool {
	proxy.lock.Lock()
	if proxy.closed {
		proxy.lock.Unlock()
		_ = connection.Close()
		return false
	}
	if proxy.active == nil {
		proxy.active = map[net.Conn]struct{}{}
	}
	proxy.active[connection] = struct{}{}
	proxy.lock.Unlock()
	return true
}

// untrack removes a finished connection from shutdown tracking.
func (proxy *Proxy) untrack(connection net.Conn) {
	proxy.lock.Lock()
	delete(proxy.active, connection)
	proxy.lock.Unlock()
}

// Refused returns the refusals from position on, and the position to ask from next time, so a caller can name what was refused while one command ran.
func (proxy *Proxy) Refused(position int) ([]Refusal, int) {
	proxy.lock.Lock()
	defer proxy.lock.Unlock()
	var refusals []Refusal
	for refusal, latest := range proxy.refused {
		if latest >= position {
			refusals = append(refusals, refusal)
		}
	}
	// The refusals are named in the order they last happened, so the order does not depend on the map.
	slices.SortFunc(refusals, func(first, second Refusal) int { return proxy.refused[first] - proxy.refused[second] })
	return refusals, proxy.refusals
}

// serve accepts connections until the listener closes, enforcing the concurrency cap so a runaway command cannot exhaust goroutines.
func (proxy *Proxy) serve() {
	for {
		connection, err := proxy.listener.Accept()
		if err != nil {
			return
		}
		select {
		case proxy.semaphore <- struct{}{}:
		default:
			_ = connection.Close()
			continue
		}
		if !proxy.track(connection) {
			<-proxy.semaphore
			continue
		}
		go func(client net.Conn) {
			defer func() {
				proxy.untrack(client)
				_ = client.Close()
				<-proxy.semaphore
			}()
			proxy.handle(client)
		}(connection)
	}
}

// handle tells SOCKS5 from HTTP by the first byte, which is the version 5 for SOCKS and a letter of the method for HTTP. It enforces handshakeTimeout while the client sends its request and while it receives the answer, but not while the proxy resolves and connects, which dialTimeout bounds.
func (proxy *Proxy) handle(connection net.Conn) {
	if proxy.handshakeTimeout > 0 {
		_ = connection.SetDeadline(time.Now().Add(proxy.handshakeTimeout))
	}
	reader := bufio.NewReader(connection)
	first, err := reader.Peek(1)
	if err != nil {
		return
	}
	if first[0] == 5 {
		proxy.socks(connection, reader)
		return
	}
	proxy.http(connection, reader)
}

// answering bounds how long the client may take to receive the answer to its request.
func (proxy *Proxy) answering(connection net.Conn) {
	if proxy.handshakeTimeout > 0 {
		_ = connection.SetDeadline(time.Now().Add(proxy.handshakeTimeout))
	}
}

// fail answers a request whose destination could not be reached: 403 when the rules refuse it, 504 when the network took too long and 502 for any other network fault, so a fault does not read as a refusal.
func (proxy *Proxy) fail(connection net.Conn, err error) {
	status := http.StatusBadGateway
	var refused *refusedError
	var fault net.Error
	switch {
	case errors.As(err, &refused):
		status = http.StatusForbidden
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &fault) && fault.Timeout():
		status = http.StatusGatewayTimeout
	}
	proxy.answering(connection)
	_, _ = fmt.Fprintf(connection, "HTTP/1.1 %d %s\r\nContent-Type: text/plain\r\nConnection: close\r\n\r\n%s\n", status, http.StatusText(status), err)
}

// http serves one HTTP request: CONNECT opens a tunnel, any other method is forwarded and the connection closes after the response.
func (proxy *Proxy) http(connection net.Conn, reader *bufio.Reader) {
	request, err := http.ReadRequest(reader)
	if err != nil {
		return
	}
	_ = connection.SetDeadline(time.Time{})
	if request.Method == http.MethodConnect {
		upstream, err := proxy.dial(request.Host, "443")
		if err != nil {
			proxy.fail(connection, err)
			return
		}
		if !proxy.track(upstream) {
			return
		}
		defer func() {
			proxy.untrack(upstream)
			_ = upstream.Close()
		}()
		proxy.answering(connection)
		if _, err = io.WriteString(connection, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		_ = connection.SetDeadline(time.Time{})
		Splice(connection, reader, upstream)
		return
	}
	if request.URL.Host == "" {
		proxy.answering(connection)
		_, _ = io.WriteString(connection, "HTTP/1.1 400 Bad Request\r\nConnection: close\r\n\r\n")
		return
	}
	upstream, err := proxy.dial(request.URL.Host, "80")
	if err != nil {
		proxy.fail(connection, err)
		return
	}
	if !proxy.track(upstream) {
		return
	}
	defer func() {
		proxy.untrack(upstream)
		_ = upstream.Close()
	}()
	// One request per connection keeps every request to the host that was checked; a client that reuses the connection opens a new one.
	request.Close = true
	request.Header.Del("Proxy-Connection")
	request.Header.Del("Proxy-Authorization")
	if err = request.Write(upstream); err != nil {
		return
	}
	_, _ = io.Copy(connection, upstream)
}

// socks serves one SOCKS5 CONNECT request without authentication. Only CONNECT is supported, so UDP cannot go through.
func (proxy *Proxy) socks(connection net.Conn, reader *bufio.Reader) {
	header := make([]byte, 2)
	if _, err := io.ReadFull(reader, header); err != nil {
		return
	}
	methods := make([]byte, header[1])
	if _, err := io.ReadFull(reader, methods); err != nil || !slices.Contains(methods, 0) {
		_, _ = connection.Write([]byte{5, 0xff})
		return
	}
	if _, err := connection.Write([]byte{5, 0}); err != nil {
		return
	}
	request := make([]byte, 4)
	if _, err := io.ReadFull(reader, request); err != nil {
		return
	}
	reply := func(code byte) { _, _ = connection.Write([]byte{5, code, 0, 1, 0, 0, 0, 0, 0, 0}) }
	if request[1] != 1 {
		reply(7)
		return
	}
	var host string
	switch request[3] {
	case 1, 4:
		address := make([]byte, map[byte]int{1: 4, 4: 16}[request[3]])
		if _, err := io.ReadFull(reader, address); err != nil {
			return
		}
		host = net.IP(address).String()
	case 3:
		size, err := reader.ReadByte()
		if err != nil {
			return
		}
		name := make([]byte, size)
		if _, err := io.ReadFull(reader, name); err != nil {
			return
		}
		host = string(name)
	default:
		reply(8)
		return
	}
	portBytes := make([]byte, 2)
	if _, err := io.ReadFull(reader, portBytes); err != nil {
		return
	}
	_ = connection.SetDeadline(time.Time{})
	upstream, err := proxy.dial(net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(portBytes)))), "")
	proxy.answering(connection)
	if err != nil {
		// 2 is a connection that the rules do not allow, and 4 a host that cannot be reached.
		var refused *refusedError
		if errors.As(err, &refused) {
			reply(2)
		} else {
			reply(4)
		}
		return
	}
	if !proxy.track(upstream) {
		return
	}
	defer func() {
		proxy.untrack(upstream)
		_ = upstream.Close()
	}()
	reply(0)
	_ = connection.SetDeadline(time.Time{})
	Splice(connection, reader, upstream)
}

// dial checks the host and connects to one of its addresses. The address is checked after the name is resolved and then dialled directly, so a name cannot resolve to a public address for the check and to a local one for the connection. A *refusedError means that the rules refuse the destination; any other error is a network fault.
func (proxy *Proxy) dial(hostPort, defaultPort string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(hostPort)
	if err != nil {
		host, port = hostPort, defaultPort
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	// Package downloads use HTTP and HTTPS. Other ports reach services such as SSH or SMTP on an allowed host, which could carry data out in ways the host name does not suggest.
	if port != "80" && port != "443" && !proxy.localAllowed {
		proxy.refuse(Refusal{Host: host, Port: port, Reason: PortClosed})
		return nil, &refusedError{fmt.Sprintf("uio: the shell sandbox's network proxy only connects to ports 80 and 443, not to port %s of %s", port, host)}
	}
	if !Allowed(host, proxy.allowed) {
		proxy.refuse(Refusal{Host: host, Reason: HostNotAllowed})
		return nil, &refusedError{fmt.Sprintf("uio: the shell sandbox's network proxy does not allow %s", host)}
	}
	ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
	defer cancel()
	var addresses []net.IPAddr
	if literal := net.ParseIP(host); literal != nil {
		addresses = []net.IPAddr{{IP: literal}}
	} else if addresses, err = proxy.lookup(ctx, host); err != nil {
		return nil, err
	}
	var dialer net.Dialer
	for _, address := range addresses {
		if local(address.IP) && !proxy.localAllowed {
			proxy.refuse(Refusal{Host: host, Reason: LocalAddress})
			return nil, &refusedError{fmt.Sprintf("uio: the shell sandbox's network proxy does not connect to the local address of %s", host)}
		}
	}
	deadline, _ := ctx.Deadline()
	for index, address := range addresses {
		// Each address gets an equal part of the time that is left, so a first address that never answers leaves time for the next.
		part := time.Until(deadline) / time.Duration(len(addresses)-index)
		attempt, cancelAttempt := context.WithTimeout(ctx, part)
		connection, dialError := dialer.DialContext(attempt, "tcp", net.JoinHostPort(address.IP.String(), port))
		cancelAttempt()
		if dialError == nil {
			return connection, nil
		}
		err = dialError
	}
	if err == nil {
		err = errors.New("no address for " + host)
	}
	return nil, err
}

// refuse records a refusal for Refused.
func (proxy *Proxy) refuse(refusal Refusal) {
	proxy.lock.Lock()
	defer proxy.lock.Unlock()
	if proxy.refused == nil {
		proxy.refused = map[Refusal]int{}
	}
	proxy.refused[refusal] = proxy.refusals
	proxy.refusals++
}

// reservedNetworks lists IPv4 and IPv6 reserved, shared, benchmarking, and NAT64 ranges that the proxy must always refuse in addition to standard library loopback, private, and link-local checks.
var reservedNetworks = []*net.IPNet{
	{IP: net.IPv4(0, 0, 0, 0), Mask: net.CIDRMask(8, 32)},         // 0.0.0.0/8 ("this network")
	{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)},     // 100.64.0.0/10 (shared CGNAT / Tailscale)
	{IP: net.IPv4(192, 0, 0, 0), Mask: net.CIDRMask(24, 32)},      // 192.0.0.0/24 (IETF protocol assignments)
	{IP: net.IPv4(198, 18, 0, 0), Mask: net.CIDRMask(15, 32)},     // 198.18.0.0/15 (benchmarking)
	{IP: net.IPv4(240, 0, 0, 0), Mask: net.CIDRMask(4, 32)},       // 240.0.0.0/4 (reserved / broadcast)
	{IP: net.ParseIP("64:ff9b::"), Mask: net.CIDRMask(96, 128)},   // 64:ff9b::/96 (NAT64 well-known prefix)
	{IP: net.ParseIP("64:ff9b:1::"), Mask: net.CIDRMask(48, 128)}, // 64:ff9b:1::/48 (NAT64 local-use prefix)
}

// local reports addresses that must stay out of reach whatever name leads to them: this machine, private, shared and reserved networks, NAT64 prefixes, link-local addresses (which include the metadata service of cloud machines) and addresses that are not one host.
func local(address net.IP) bool {
	if address == nil {
		return true
	}
	if address.IsLoopback() || address.IsPrivate() || address.IsLinkLocalUnicast() || address.IsLinkLocalMulticast() || address.IsUnspecified() || address.IsMulticast() || address.IsInterfaceLocalMulticast() {
		return true
	}
	for _, network := range reservedNetworks {
		if network.Contains(address) {
			return true
		}
	}
	return false
}

// Allowed reports whether host matches one of patterns: the same name, or a name below the domain of a "*." pattern.
func Allowed(host string, patterns []string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	for _, pattern := range patterns {
		pattern = strings.ToLower(pattern)
		if domain, wildcard := strings.CutPrefix(pattern, "*."); wildcard {
			if strings.HasSuffix(host, "."+domain) {
				return true
			}
		} else if host == pattern {
			return true
		}
	}
	return false
}

// Splice copies both ways until both sides end, closing the write half of each TCP side when its source ends, so a client that half-closes still gets the whole answer. fromClient reads what the client sends; the proxy passes its buffered reader, because it can hold bytes the client sent after its request, which must reach the host first.
func Splice(client net.Conn, fromClient io.Reader, upstream net.Conn) {
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(upstream, fromClient)
		if tcp, ok := upstream.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, upstream)
		if tcp, ok := client.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
		done <- struct{}{}
	}()
	<-done
	<-done
}
