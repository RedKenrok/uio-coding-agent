package netproxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

// TestLocalBlocksReservedAndNAT64Ranges verifies that every reserved IPv4 range, IPv4-mapped IPv6 form, and NAT64 prefix is blocked while ordinary public addresses remain allowed.
func TestLocalBlocksReservedAndNAT64Ranges(t *testing.T) {
	blocked := []string{
		"0.0.0.0",
		"0.1.2.3",
		"127.0.0.1",
		"10.0.0.1",
		"100.64.0.1",
		"169.254.169.254",
		"172.16.0.1",
		"192.0.0.1",
		"192.168.1.1",
		"198.18.0.1",
		"198.19.255.254",
		"240.0.0.1",
		"255.255.255.255",
		"::1",
		"::ffff:0.1.2.3",
		"::ffff:100.64.0.1",
		"::ffff:192.0.0.1",
		"::ffff:198.18.0.1",
		"::ffff:240.0.0.1",
		"64:ff9b::127.0.0.1",
		"64:ff9b::169.254.169.254",
		"64:ff9b::8.8.8.8",
		"64:ff9b:1::1",
	}
	for _, address := range blocked {
		ip := net.ParseIP(address)
		if ip == nil {
			t.Fatalf("failed to parse test IP %q", address)
		}
		if !local(ip) {
			t.Errorf("expected %s to be blocked by local()", address)
		}
	}
	allowed := []string{"1.1.1.1", "8.8.8.8", "140.82.121.4", "2606:4700:4700::1111"}
	for _, address := range allowed {
		ip := net.ParseIP(address)
		if ip == nil {
			t.Fatalf("failed to parse test IP %q", address)
		}
		if local(ip) {
			t.Errorf("expected public address %s to be allowed by local()", address)
		}
	}
}

// TestProxyCloseTerminatesActiveTunnels verifies that closing the proxy tears down open CONNECT tunnels promptly rather than leaving them alive after cancellation.
func TestProxyCloseTerminatesActiveTunnels(t *testing.T) {
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = upstream.Close() }()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, acceptErr := upstream.Accept()
		if acceptErr == nil {
			accepted <- conn
		}
	}()
	proxy, err := Start([]string{"allowed.test"})
	if err != nil {
		t.Fatal(err)
	}
	proxy.localAllowed = true
	proxy.lookup = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	client, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", proxy.Port()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	upstreamPort := upstream.Addr().(*net.TCPAddr).Port
	_, err = fmt.Fprintf(client, "CONNECT allowed.test:%d HTTP/1.1\r\nHost: allowed.test:%d\r\n\r\n", upstreamPort, upstreamPort)
	if err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(client)
	statusLine, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "200") {
		t.Fatalf("CONNECT status = %q, err = %v", statusLine, err)
	}
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "\r\n" {
			break
		}
	}
	serverConn := <-accepted
	defer func() { _ = serverConn.Close() }()

	if err := proxy.Close(); err != nil {
		t.Fatal(err)
	}
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1)
	if _, readErr := reader.Read(buf); readErr == nil {
		t.Fatal("expected tunnel read to fail after proxy.Close()")
	}
}

// TestProxyEnforcesHandshakeTimeout verifies that an idle client that never sends a handshake is closed when handshakeTimeout elapses.
func TestProxyEnforcesHandshakeTimeout(t *testing.T) {
	proxy, err := startWithLimits([]string{"allowed.test"}, 100*time.Millisecond, defaultMaxConnections)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Close() }()

	client, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", proxy.Port()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1)
	_, readErr := client.Read(buf)
	if readErr == nil {
		t.Fatal("expected idle connection to be closed")
	}
	var netErr net.Error
	if errors.As(readErr, &netErr) && netErr.Timeout() {
		t.Fatalf("timed out waiting for proxy handshake timeout: %v", readErr)
	}
}

// TestProxyCapsConcurrentConnections verifies that connections above the concurrency cap are rejected immediately instead of spawning unbounded handlers.
func TestProxyCapsConcurrentConnections(t *testing.T) {
	proxy, err := startWithLimits([]string{"allowed.test"}, 2*time.Second, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Close() }()

	held1, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", proxy.Port()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held1.Close() }()
	held2, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", proxy.Port()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held2.Close() }()

	// Wait briefly until both slots are occupied in the accept loop.
	deadline := time.Now().Add(2 * time.Second)
	for len(proxy.semaphore) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(proxy.semaphore) != 2 {
		t.Fatalf("expected 2 slots held, got %d", len(proxy.semaphore))
	}

	overflow, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", proxy.Port()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = overflow.Close() }()
	_ = overflow.SetReadDeadline(time.Now().Add(1 * time.Second))
	buf := make([]byte, 1)
	_, readErr := overflow.Read(buf)
	if readErr == nil {
		t.Fatal("expected overflow connection to be closed immediately")
	}
	var netErr net.Error
	if errors.As(readErr, &netErr) && netErr.Timeout() {
		t.Fatalf("overflow connection was not rejected promptly: %v", readErr)
	}
}

// TestBuiltinDomainsIncludeMajorRegistries checks that newly added language registries stay in BuiltinDomains.
func TestBuiltinDomainsIncludeMajorRegistries(t *testing.T) {
	for _, host := range []string{"proxy.golang.org", "registry.npmjs.org", "pypi.org", "repo.packagist.org", "api.nuget.org", "repo.hex.pm", "pub.dev"} {
		if !Allowed(host, BuiltinDomains) {
			t.Errorf("expected %s to be allowed by BuiltinDomains", host)
		}
	}
}
