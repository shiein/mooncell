package browserworker

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"mooncell/console/internal/browserproto"
	"mooncell/console/internal/remotebrowser"
)

func compileEgressTestSite(t *testing.T, home string, resources []string) *remotebrowser.CompiledSite {
	t.Helper()
	nav := []string{home}
	site, err := remotebrowser.CompileSite(remotebrowser.SitePolicy{
		ID:                "oa",
		Name:              "测试站点",
		HomeURL:           home + "/",
		NavigationOrigins: nav,
		ResourceOrigins:   resources,
		Socket:            "/tmp/oa.sock",
		WorkerUser:        "nobody",
	})
	if err != nil {
		t.Fatalf("CompileSite: %v", err)
	}
	return site
}

func proxyAuthHeader(p *egressProxy) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(p.username+":"+p.password))
}

func readHeaderBlock(r *bufio.Reader) (string, error) {
	var b strings.Builder
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return "", err
		}
		b.WriteString(line)
		if line == "\r\n" {
			return b.String(), nil
		}
		if b.Len() > maxProxyHeaderBytes {
			return "", fmt.Errorf("test header too large")
		}
	}
}

func TestEgressProxyPlainHTTPRewritesAndStripsProxyCredentials(t *testing.T) {
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	_, port, _ := net.SplitHostPort(upstream.Addr().String())
	origin := "http://127.0.0.1:" + port
	site := compileEgressTestSite(t, origin, nil)
	proxy, err := startEgressProxy(site)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.close()

	type capture struct {
		header string
		err    error
	}
	captured := make(chan capture, 4)
	go func() {
		for {
			conn, err := upstream.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
				reader := bufio.NewReader(conn)
				for {
					header, readErr := readHeaderBlock(reader)
					if readErr != nil {
						return
					}
					captured <- capture{header: header}
					_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"))
				}
			}(conn)
		}
	}()

	conn, err := net.Dial("tcp", proxy.addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))

	bad := fmt.Sprintf("GET %s/private?q=1 HTTP/1.1\r\nHost: 127.0.0.1:%s\r\n\r\n", origin, port)
	if _, err := conn.Write([]byte(bad)); err != nil {
		t.Fatal(err)
	}
	status, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(status, "407") {
		t.Fatalf("unauthenticated proxy request status=%q", status)
	}

	conn2, err := net.Dial("tcp", proxy.addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	_ = conn2.SetDeadline(time.Now().Add(3 * time.Second))
	good := fmt.Sprintf("GET %s/private?q=1 HTTP/1.1\r\nHost: 127.0.0.1:%s\r\nProxy-Authorization: %s\r\nProxy-Connection: keep-alive\r\nX-Test: yes\r\n\r\n", origin, port, proxyAuthHeader(proxy))
	if _, err := conn2.Write([]byte(good)); err != nil {
		t.Fatal(err)
	}
	got := <-captured
	if got.err != nil {
		t.Fatalf("upstream accept: %v", got.err)
	}
	if !strings.HasPrefix(got.header, "GET /private?q=1 HTTP/1.1\r\n") {
		t.Fatalf("proxy did not rewrite absolute URI to origin form:\n%s", got.header)
	}
	lower := strings.ToLower(got.header)
	if strings.Contains(lower, "proxy-authorization") || strings.Contains(lower, "proxy-connection") {
		t.Fatalf("hop-by-hop proxy credentials/state leaked upstream:\n%s", got.header)
	}
	if !strings.Contains(lower, "x-test: yes") {
		t.Fatalf("ordinary header was not preserved:\n%s", got.header)
	}
	proxyReader := bufio.NewReader(conn2)
	if err := readTestHTTPResponse(proxyReader); err != nil {
		t.Fatal(err)
	}

	// Chromium sends proxy credentials on every plaintext request, including later
	// requests on a persistent proxy connection. The controlled egress must strip
	// them every time rather than degenerating into a blind TCP tunnel.
	second := fmt.Sprintf("GET %s/second?q=2 HTTP/1.1\r\nHost: 127.0.0.1:%s\r\nProxy-Authorization: %s\r\nProxy-Connection: keep-alive\r\n\r\n", origin, port, proxyAuthHeader(proxy))
	if _, err := conn2.Write([]byte(second)); err != nil {
		t.Fatal(err)
	}
	got = <-captured
	if got.err != nil {
		t.Fatalf("upstream second accept/read: %v", got.err)
	}
	if !strings.HasPrefix(got.header, "GET /second?q=2 HTTP/1.1\r\n") {
		t.Fatalf("second proxy request was not rewritten to origin form:\n%s", got.header)
	}
	lower = strings.ToLower(got.header)
	if strings.Contains(lower, "proxy-authorization") || strings.Contains(lower, "proxy-connection") {
		t.Fatalf("hop-by-hop proxy credentials leaked on persistent plaintext request:\n%s", got.header)
	}
	if err := readTestHTTPResponse(proxyReader); err != nil {
		t.Fatal(err)
	}
}

func readTestHTTPResponse(r *bufio.Reader) error {
	status, err := r.ReadString('\n')
	if err != nil {
		return err
	}
	if !strings.Contains(status, " 200") {
		return fmt.Errorf("unexpected proxied response status %q", status)
	}
	contentLength := -1
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return err
		}
		if line == "\r\n" {
			break
		}
		if name, value, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(name), "content-length") {
			if _, err := fmt.Sscanf(strings.TrimSpace(value), "%d", &contentLength); err != nil {
				return err
			}
		}
	}
	if contentLength < 0 {
		return fmt.Errorf("response missing content-length")
	}
	_, err = io.CopyN(io.Discard, r, int64(contentLength))
	return err
}

func TestEgressProxyRejectsOutOfScopePlainHTTPBeforeDial(t *testing.T) {
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	_, port, _ := net.SplitHostPort(upstream.Addr().String())
	// The configured site is intentionally unrelated to the upstream listener.
	site := compileEgressTestSite(t, "http://127.0.0.1:1", nil)
	proxy, err := startEgressProxy(site)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.close()

	accepted := make(chan struct{}, 1)
	go func() {
		conn, err := upstream.Accept()
		if err == nil {
			_ = conn.Close()
			accepted <- struct{}{}
		}
	}()
	conn, err := net.Dial("tcp", proxy.addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	req := fmt.Sprintf("GET http://127.0.0.1:%s/ HTTP/1.1\r\nHost: 127.0.0.1:%s\r\nProxy-Authorization: %s\r\n\r\n", port, port, proxyAuthHeader(proxy))
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatal(err)
	}
	status, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(status, "403") {
		t.Fatalf("out-of-scope plaintext proxy status=%q", status)
	}
	select {
	case <-accepted:
		t.Fatal("out-of-scope plaintext request reached upstream listener")
	case <-time.After(150 * time.Millisecond):
	}
}

func TestEgressOriginKeyCanonicalizesCaseAndDefaultPort(t *testing.T) {
	key, scheme, err := egressOriginKey("http://Example.COM")
	if err != nil {
		t.Fatal(err)
	}
	if scheme != "http" || key.host != "example.com" || key.port != "80" {
		t.Fatalf("unexpected http key scheme=%q key=%+v", scheme, key)
	}
	key, scheme, err = egressOriginKey("wss://Example.COM:443")
	if err != nil {
		t.Fatal(err)
	}
	if scheme != "wss" || key.host != "example.com" || key.port != "443" {
		t.Fatalf("unexpected wss key scheme=%q key=%+v", scheme, key)
	}
	key, _, err = egressOriginKey("http://[2001:db8::1]:8080")
	if err != nil {
		t.Fatal(err)
	}
	if key.host != "2001:db8::1" || key.port != "8080" {
		t.Fatalf("unexpected IPv6 key %+v", key)
	}
}

func TestEgressProxyCONNECTAllowlistAndTunnel(t *testing.T) {
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	_, port, _ := net.SplitHostPort(upstream.Addr().String())
	home := "http://127.0.0.1:1"
	site := compileEgressTestSite(t, home, []string{"wss://127.0.0.1:" + port})
	proxy, err := startEgressProxy(site)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.close()

	conn, err := net.Dial("tcp", proxy.addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	denied := fmt.Sprintf("CONNECT 127.0.0.1:9 HTTP/1.1\r\nHost: 127.0.0.1:9\r\nProxy-Authorization: %s\r\n\r\n", proxyAuthHeader(proxy))
	_, _ = conn.Write([]byte(denied))
	status, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(status, "403") {
		t.Fatalf("out-of-scope CONNECT status=%q", status)
	}

	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := upstream.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	conn2, err := net.Dial("tcp", proxy.addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	_ = conn2.SetDeadline(time.Now().Add(3 * time.Second))
	allowed := fmt.Sprintf("CONNECT 127.0.0.1:%s HTTP/1.1\r\nHost: 127.0.0.1:%s\r\nProxy-Authorization: %s\r\n\r\n", port, port, proxyAuthHeader(proxy))
	if _, err := conn2.Write([]byte(allowed)); err != nil {
		t.Fatal(err)
	}
	reader2 := bufio.NewReader(conn2)
	headerBlock, err := readHeaderBlock(reader2)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(headerBlock, "200") {
		t.Fatalf("allowed CONNECT status=%q", headerBlock)
	}
	if _, err := conn2.Write([]byte{'\x16', 'i', 'n', 'g'}); err != nil {
		t.Fatal(err)
	}
	var upstreamConn net.Conn
	select {
	case upstreamConn = <-accepted:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream did not receive tunneled TLS connection")
	}
	defer upstreamConn.Close()
	_ = upstreamConn.SetDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 4)
	if _, err := io.ReadFull(upstreamConn, buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "\x16ing" {
		t.Fatalf("tunneled bytes=%q", string(buf))
	}
}

func TestEgressProxyCONNECTCleartextRequiresWebSocketUpgrade(t *testing.T) {
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	_, port, _ := net.SplitHostPort(upstream.Addr().String())
	site := compileEgressTestSite(t, "http://127.0.0.1:1", []string{"ws://127.0.0.1:" + port})
	proxy, err := startEgressProxy(site)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.close()

	accepted := make(chan net.Conn, 2)
	go func() {
		for {
			c, err := upstream.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()

	// Plain non-WebSocket HTTP inside ws-only CONNECT must be rejected BEFORE dialing upstream.
	connBad, err := net.Dial("tcp", proxy.addr())
	if err != nil {
		t.Fatal(err)
	}
	defer connBad.Close()
	_ = connBad.SetDeadline(time.Now().Add(3 * time.Second))
	connectReq := fmt.Sprintf("CONNECT 127.0.0.1:%s HTTP/1.1\r\nHost: 127.0.0.1:%s\r\nProxy-Authorization: %s\r\n\r\n", port, port, proxyAuthHeader(proxy))
	if _, err := connBad.Write([]byte(connectReq)); err != nil {
		t.Fatal(err)
	}
	if _, err := readHeaderBlock(bufio.NewReader(connBad)); err != nil {
		t.Fatal(err)
	}
	if _, err := connBad.Write([]byte("GET /admin HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case c := <-accepted:
		_ = c.Close()
		t.Fatal("plain HTTP inside ws-only CONNECT reached upstream")
	case <-time.After(150 * time.Millisecond):
	}

	// Genuine WebSocket Upgrade inside ws-only CONNECT must succeed and preserve handshake bytes.
	connWS, err := net.Dial("tcp", proxy.addr())
	if err != nil {
		t.Fatal(err)
	}
	defer connWS.Close()
	_ = connWS.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := connWS.Write([]byte(connectReq)); err != nil {
		t.Fatal(err)
	}
	if _, err := readHeaderBlock(bufio.NewReader(connWS)); err != nil {
		t.Fatal(err)
	}
	wsUpgrade := "GET /ws HTTP/1.1\r\nHost: 127.0.0.1\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"
	if _, err := connWS.Write([]byte(wsUpgrade)); err != nil {
		t.Fatal(err)
	}
	var upConn net.Conn
	select {
	case upConn = <-accepted:
	case <-time.After(3 * time.Second):
		t.Fatal("valid WebSocket upgrade inside ws CONNECT did not reach upstream")
	}
	defer upConn.Close()
	_ = upConn.SetDeadline(time.Now().Add(3 * time.Second))
	gotHdr, err := readHeaderBlock(bufio.NewReader(upConn))
	if err != nil {
		t.Fatal(err)
	}
	if gotHdr != wsUpgrade {
		t.Fatalf("forwarded ws upgrade mismatch:\ngot:  %q\nwant: %q", gotHdr, wsUpgrade)
	}
}

func TestConnectByteClassAllowed(t *testing.T) {
	if !connectByteClassAllowed(0x16, true, false) {
		t.Fatal("TLS byte must be allowed for a secure origin")
	}
	if connectByteClassAllowed(0x16, false, true) {
		t.Fatal("TLS byte must not be allowed for a plaintext-ws-only origin")
	}
	if !connectByteClassAllowed('G', false, true) {
		t.Fatal("cleartext Upgrade byte must be allowed for a plaintext ws origin")
	}
	if connectByteClassAllowed('G', true, false) {
		t.Fatal("cleartext Upgrade byte must not be allowed for a secure-only origin")
	}
}

func TestValidateLoopbackProxyAddrStrict(t *testing.T) {
	if err := validateLoopbackProxyAddr("127.0.0.1:8080"); err != nil {
		t.Fatalf("valid loopback proxy rejected: %v", err)
	}
	for _, bad := range []string{"localhost:8080", "0.0.0.0:8080", "[::1]:8080", "127.0.0.1:0", "127.0.0.1:65536", "127.0.0.1"} {
		if err := validateLoopbackProxyAddr(bad); err == nil {
			t.Fatalf("non-loopback/invalid proxy addr %q accepted", bad)
		}
	}
}

func TestBuildChromiumArgsWithProxyGuardrails(t *testing.T) {
	args, err := BuildChromiumArgsWithProxy("/var/lib/mooncell-browser/oa/s1", browserproto.Viewport{Width: 1366, Height: 768}, "127.0.0.1:18080")
	if err != nil {
		t.Fatalf("BuildChromiumArgsWithProxy: %v", err)
	}
	joined := strings.Join(args, "\n")
	for _, want := range []string{
		"--proxy-server=http://127.0.0.1:18080",
		"--proxy-bypass-list=<-loopback>",
		"--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
		"--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1",
		"--disable-quic",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in args:\n%s", want, joined)
		}
	}
	if err := ValidateLaunchArgs(args); err != nil {
		t.Fatalf("proxy launch args violate guardrails: %v", err)
	}
	if _, err := BuildChromiumArgsWithProxy("/var/lib/mooncell-browser/oa/s1", browserproto.Viewport{Width: 1366, Height: 768}, "192.0.2.1:8080"); err == nil {
		t.Fatal("non-loopback controlled egress address must be rejected")
	}
}

func TestEgressCheckResolvedIPBlocksRebindingAndMetadata(t *testing.T) {
	p := &egressProxy{listenPort: "18080"}
	for _, blocked := range []struct {
		ip            string
		port          string
		allowLoopback bool
	}{
		{"127.0.0.1", "8080", false},    // DNS rebinding to loopback
		{"::1", "8080", false},          // IPv6 loopback rebinding
		{"127.0.0.1", "18080", true},    // self-dialing egress proxy port
		{"169.254.169.254", "80", true}, // AWS/cloud metadata link-local
		{"fe80::1", "443", true},        // IPv6 link-local
		{"fd00:ec2::254", "80", true},   // IPv6 cloud metadata
		{"0.0.0.0", "80", true},         // unspecified IPv4
		{"::", "80", true},              // unspecified IPv6
		{"224.0.0.1", "80", true},       // multicast
	} {
		addr := netip.MustParseAddr(blocked.ip)
		if err := p.checkResolvedIP(addr, blocked.port, blocked.allowLoopback); err == nil {
			t.Fatalf("expected ip=%s port=%s allowLoopback=%v to be blocked", blocked.ip, blocked.port, blocked.allowLoopback)
		}
	}
	// Explicit loopback target on a different port (e.g., local OA test server) is allowed.
	if err := p.checkResolvedIP(netip.MustParseAddr("127.0.0.1"), "8080", true); err != nil {
		t.Fatalf("explicit loopback test port rejected: %v", err)
	}
	// Private intranet RFC1918 address is allowed.
	if err := p.checkResolvedIP(netip.MustParseAddr("10.20.30.40"), "443", false); err != nil {
		t.Fatalf("intranet RFC1918 target rejected: %v", err)
	}
}

func TestBoundedLargeUpgradeHeaders(t *testing.T) {
	for _, n := range []int{8192, maxProxyHeaderBytes} {
		raw := "GET / HTTP/1.1\r\nHost: localhost\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nCookie: " + strings.Repeat("x", n) + "\r\n\r\n"
		got, err := readWebSocketUpgradeHeader(bufio.NewReaderSize(strings.NewReader(raw), 128))
		if n == 8192 && (err != nil || string(got) != raw) || n == maxProxyHeaderBytes && err == nil {
			t.Fatalf("size %d: %v", n, err)
		}
	}
}
