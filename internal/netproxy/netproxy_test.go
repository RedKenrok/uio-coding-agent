package netproxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// TestAllowed protects host matching: a name matches itself, a "*." pattern matches names below its domain but not the domain itself or a name that only ends with the same letters.
func TestAllowed(t *testing.T) {
	patterns := []string{"registry.npmjs.org", "*.example.com"}
	for host, want := range map[string]bool{"registry.npmjs.org": true, "REGISTRY.npmjs.org.": true, "a.example.com": true, "a.b.example.com": true, "example.com": false, "badexample.com": false, "npmjs.org": false} {
		if Allowed(host, patterns) != want {
			t.Errorf("%s: want %v", host, want)
		}
	}
}

// testProxy starts a proxy whose allowed host "allowed.test" leads to a local test server, and returns the proxy and the server's port.
func testProxy(t *testing.T) (*Proxy, string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, "reached "+request.Host)
	}))
	t.Cleanup(server.Close)
	_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
	proxy, err := Start([]string{"allowed.test", "local.test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxy.Close() })
	proxy.localAllowed = true
	proxy.lookup = func(_ context.Context, host string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	return proxy, port
}

// TestHTTPProxy protects the HTTP side: a plain request and a CONNECT tunnel reach an allowed host, and another host is refused with 403 and recorded for the command's result.
func TestHTTPProxy(t *testing.T) {
	proxy, port := testProxy(t)
	proxyURL, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", proxy.Port()))
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	response, err := client.Get("http://allowed.test:" + port + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if !strings.HasPrefix(string(body), "reached allowed.test") {
		t.Fatal(string(body))
	}
	response, err = client.Get("http://other.test:" + port + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatal(response.Status)
	}
	connection, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", proxy.Port()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = connection.Close() }()
	_, _ = fmt.Fprintf(connection, "CONNECT allowed.test:%s HTTP/1.1\r\nHost: allowed.test:%s\r\n\r\n", port, port)
	reader := bufio.NewReader(connection)
	status, _ := reader.ReadString('\n')
	if !strings.Contains(status, "200") {
		t.Fatal(status)
	}
	_, _ = reader.ReadString('\n')
	_, _ = fmt.Fprintf(connection, "GET / HTTP/1.1\r\nHost: tunnel\r\nConnection: close\r\n\r\n")
	rest, _ := io.ReadAll(reader)
	if !strings.Contains(string(rest), "reached tunnel") {
		t.Fatal(string(rest))
	}
	if hosts, _ := proxy.Refused(0); len(hosts) != 1 || hosts[0] != "other.test" {
		t.Fatal(hosts)
	}
}

// TestSOCKSProxy protects the SOCKS5 side: CONNECT by name reaches an allowed host, and another name is refused.
func TestSOCKSProxy(t *testing.T) {
	proxy, port := testProxy(t)
	connect := func(host string) (net.Conn, byte) {
		connection, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", proxy.Port()))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = connection.Write([]byte{5, 1, 0})
		greeting := make([]byte, 2)
		_, _ = io.ReadFull(connection, greeting)
		var portNumber int
		_, _ = fmt.Sscan(port, &portNumber)
		request := append([]byte{5, 1, 0, 3, byte(len(host))}, host...)
		request = append(request, byte(portNumber>>8), byte(portNumber))
		_, _ = connection.Write(request)
		reply := make([]byte, 10)
		_, _ = io.ReadFull(connection, reply)
		return connection, reply[1]
	}
	connection, code := connect("allowed.test")
	if code != 0 {
		t.Fatal("refused an allowed host", code)
	}
	_, _ = fmt.Fprintf(connection, "GET / HTTP/1.1\r\nHost: socks\r\nConnection: close\r\n\r\n")
	body, _ := io.ReadAll(connection)
	_ = connection.Close()
	if !strings.Contains(string(body), "reached socks") {
		t.Fatal(string(body))
	}
	connection, code = connect("other.test")
	_ = connection.Close()
	if code == 0 {
		t.Fatal("let another host through")
	}
}

// TestLocalAddressRefused protects the address and port checks: an allowed name that resolves to this machine, a private network, the shared range that Tailscale uses or the metadata service is refused, because otherwise a name the user allowed could lead commands to local services, and an allowed name on a port other than 80 and 443 is refused before it is resolved.
func TestLocalAddressRefused(t *testing.T) {
	proxy, err := Start([]string{"allowed.test"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Close() }()
	for _, address := range []string{"127.0.0.1", "10.1.2.3", "100.100.100.100", "169.254.169.254", "::1", "fd00::1"} {
		proxy.lookup = func(context.Context, string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP(address)}}, nil
		}
		if connection, err := proxy.dial("allowed.test:443", ""); err == nil {
			_ = connection.Close()
			t.Fatal("reached", address)
		}
	}
	if connection, err := proxy.dial("127.0.0.1:443", ""); err == nil {
		_ = connection.Close()
		t.Fatal("reached an address literal that is not allowed")
	}
	proxy.lookup = func(context.Context, string) ([]net.IPAddr, error) {
		t.Fatal("resolved a name for a port that is not allowed")
		return nil, nil
	}
	if _, err := proxy.dial("allowed.test:22", ""); err == nil || !strings.Contains(err.Error(), "ports 80 and 443") {
		t.Fatal("reached port 22:", err)
	}
}

// TestRefusedHostsStayBounded protects the memory of a long run: a command that retries one refused host many times keeps one entry for it, and a later command that is refused the same host still has it named.
func TestRefusedHostsStayBounded(t *testing.T) {
	proxy := &Proxy{}
	for range 1000 {
		proxy.refuse("retry.test")
	}
	proxy.refuse("other.test")
	hosts, position := proxy.Refused(0)
	if !slices.Equal(hosts, []string{"retry.test", "other.test"}) {
		t.Fatal(hosts)
	}
	if len(proxy.refused) != 2 {
		t.Fatalf("the proxy keeps %d entries for 2 hosts", len(proxy.refused))
	}
	proxy.refuse("retry.test")
	if hosts, _ = proxy.Refused(position); !slices.Equal(hosts, []string{"retry.test"}) {
		t.Fatal("a host refused again was not named for the later command", hosts)
	}
}
