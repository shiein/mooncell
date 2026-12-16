package browserworker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"mooncell/console/internal/remotebrowser"
)

const (
	maxProxyHeaderBytes   = 32 << 10
	maxProxyConnections   = 96
	proxyHandshakeTimeout = 10 * time.Second
)

// egressProxy is a purpose-built, per-session controlled local egress point.
// It is not a general-purpose proxy: every connection requires per-session
// random proxy credentials and requests are allowlisted by exact scheme/host/
// effective-port before any byte is forwarded. Plain HTTP is proxied as HTTP
// rather than blind TCP so hop-by-hop proxy credentials are stripped on every
// request, including persistent connections. CONNECT is reserved for WebSocket
// and TLS-style tunnels and is allowlisted by exact host/port.
type egressProxy struct {
	ctx        context.Context
	cancel     context.CancelFunc
	listener   net.Listener
	listenPort string
	server     *http.Server
	transport  *http.Transport
	reverse    *httputil.ReverseProxy
	username   string
	password   string
	origin     string

	plainHTTP  map[egressHostPort]struct{}
	plainWS    map[egressHostPort]struct{}
	connectTLS map[egressHostPort]struct{}

	closeOnce sync.Once
	wg        sync.WaitGroup
	mu        sync.Mutex
	closing   bool
	conns     map[net.Conn]*egressConnState
}

type egressHostPort struct {
	host string
	port string
}

type egressConnState struct {
	client net.Conn
	target net.Conn
}

func startEgressProxy(site *remotebrowser.CompiledSite) (*egressProxy, error) {
	if site == nil {
		return nil, errors.New("站点策略不存在")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("创建会话受控出口监听失败: %w", err)
	}
	user, err := randomProxySecret(12)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	pass, err := randomProxySecret(24)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	p := &egressProxy{
		listener:   ln,
		username:   user,
		password:   pass,
		plainHTTP:  make(map[egressHostPort]struct{}),
		plainWS:    make(map[egressHostPort]struct{}),
		connectTLS: make(map[egressHostPort]struct{}),
		conns:      make(map[net.Conn]*egressConnState),
	}
	for _, origin := range append(append([]string{}, site.NavigationOrigins...), site.ResourceOrigins...) {
		key, scheme, err := egressOriginKey(origin)
		if err != nil {
			_ = ln.Close()
			return nil, fmt.Errorf("站点出口策略 %q 无效: %w", origin, err)
		}
		switch scheme {
		case "http":
			p.plainHTTP[key] = struct{}{}
		case "ws":
			p.plainWS[key] = struct{}{}
		case "https", "wss":
			// CONNECT carries only host/port, not the eventual application scheme,
			// and HTTPS/WSS are both TLS once inside the tunnel. They therefore share
			// a TLS endpoint allowance. Cleartext WebSocket-over-CONNECT is separated
			// below by inspecting only the first byte class before forwarding.
			p.connectTLS[key] = struct{}{}
		}
	}
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("解析受控出口地址失败: %w", err)
	}
	p.listenPort = port
	p.origin = "http://127.0.0.1:" + port

	p.transport = &http.Transport{
		Proxy:                 nil,
		DialContext:           p.dialAllowedTCP,
		DisableCompression:    true,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
	}
	p.reverse = &httputil.ReverseProxy{
		Rewrite:       p.rewritePlainRequest,
		Transport:     p.transport,
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			// Do not log the target URL here: URLs may contain sensitive query strings.
			http.Error(w, http.StatusText(http.StatusBadGateway), http.StatusBadGateway)
		},
	}
	p.ctx, p.cancel = context.WithCancel(context.Background())
	p.server = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: proxyHandshakeTimeout,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    maxProxyHeaderBytes,
		ConnState: func(conn net.Conn, state http.ConnState) {
			if state == http.StateClosed {
				p.untrackConn(conn)
			}
		},
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		// The listener is already bound; Serve errors after this point are terminal
		// for the proxy and fail closed. They carry no business URL and are not
		// actionable enough to justify noisy per-session logs.
		_ = p.server.Serve(&egressLimitedListener{listener: ln, proxy: p})
	}()
	return p, nil
}

func randomProxySecret(bytesLen int) (string, error) {
	buf := make([]byte, bytesLen)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("生成受控出口凭据失败: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func egressOriginKey(origin string) (egressHostPort, string, error) {
	u, err := url.Parse(strings.TrimSpace(origin))
	if err != nil {
		return egressHostPort{}, "", err
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" && scheme != "ws" && scheme != "wss" {
		return egressHostPort{}, "", fmt.Errorf("不支持协议 %q", u.Scheme)
	}
	host := normalizeEgressHost(u.Hostname())
	if host == "" {
		return egressHostPort{}, "", errors.New("缺少主机名")
	}
	port := u.Port()
	if port == "" {
		if scheme == "https" || scheme == "wss" {
			port = "443"
		} else {
			port = "80"
		}
	}
	if !validTCPPort(port) {
		return egressHostPort{}, "", fmt.Errorf("非法端口 %q", port)
	}
	return egressHostPort{host: host, port: port}, scheme, nil
}

func normalizeEgressHost(host string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	h = strings.TrimPrefix(strings.TrimSuffix(h, "]"), "[")
	if addr, err := netip.ParseAddr(h); err == nil {
		return addr.Unmap().String()
	}
	return h
}

var cloudMetadataIPv6 = netip.MustParseAddr("fd00:ec2::254")

// dialAllowedTCP resolves host once, enforces IP-layer SSRF/DNS-rebinding guards
// (rejecting unspecified, multicast, link-local, cloud metadata, self-proxy port,
// and unexpected loopback resolutions for non-loopback domains), and dials the
// validated IP directly so DNS cannot rebind between check and connect (§5.2).
func (p *egressProxy) dialAllowedTCP(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("受控出口目标地址无效: %w", err)
	}
	host = normalizeEgressHost(host)
	if !validTCPPort(port) {
		return nil, fmt.Errorf("受控出口目标端口无效: %q", port)
	}
	explicitLoopbackHost := host == "localhost"
	dialer := &net.Dialer{Timeout: 10 * time.Second}

	if literal, parseErr := netip.ParseAddr(host); parseErr == nil {
		ip := literal.Unmap()
		explicitLoopbackHost = ip.IsLoopback()
		if err := p.checkResolvedIP(ip, port, explicitLoopbackHost); err != nil {
			return nil, err
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
	}

	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(addrs) == 0 {
		if err == nil {
			err = errors.New("未解析到有效 IP")
		}
		return nil, fmt.Errorf("受控出口解析目标失败: %w", err)
	}
	var lastErr error
	for _, ipa := range addrs {
		ip, ok := netip.AddrFromSlice(ipa.IP)
		if !ok {
			continue
		}
		ip = ip.Unmap()
		if err := p.checkResolvedIP(ip, port, explicitLoopbackHost); err != nil {
			return nil, err
		}
		conn, derr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if derr == nil {
			return conn, nil
		}
		lastErr = derr
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("受控出口无可拨号目标地址")
}

func (p *egressProxy) checkResolvedIP(ip netip.Addr, port string, allowExplicitLoopback bool) error {
	if !ip.IsValid() || ip.IsUnspecified() || ip.IsMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsLinkLocalMulticast() || ip.IsLinkLocalUnicast() ||
		ip == cloudMetadataIPv6 {
		return fmt.Errorf("受控出口拒绝受限目标地址: %s", ip)
	}
	if ip.IsLoopback() {
		if p != nil && p.listenPort != "" && port == p.listenPort {
			return errors.New("受控出口拒绝回环拨号至自身监听端口")
		}
		if !allowExplicitLoopback {
			return fmt.Errorf("受控出口拒绝域名解析到回环地址: %s", ip)
		}
	}
	return nil
}

func validTCPPort(port string) bool {
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535 && strconv.Itoa(n) == port
}

func (p *egressProxy) addr() string {
	if p == nil || p.listener == nil {
		return ""
	}
	return p.listener.Addr().String()
}

func (p *egressProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !p.validAuth(r.Header) {
		w.Header().Set("Proxy-Authenticate", `Basic realm="mooncell-egress"`)
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusProxyAuthRequired)
		return
	}
	if strings.EqualFold(r.Method, http.MethodConnect) {
		p.handleConnect(w, r)
		return
	}
	if _, err := p.validatePlainRequest(r); err != nil {
		w.Header().Set("Connection", "close")
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return
	}
	p.reverse.ServeHTTP(w, r)
}

func (p *egressProxy) validAuth(header http.Header) bool {
	values := header.Values("Proxy-Authorization")
	if len(values) != 1 {
		return false
	}
	fields := strings.Fields(values[0])
	if len(fields) != 2 || !strings.EqualFold(fields[0], "basic") {
		return false
	}
	decoded, err := base64.StdEncoding.DecodeString(fields[1])
	if err != nil {
		return false
	}
	want := p.username + ":" + p.password
	return subtle.ConstantTimeCompare(decoded, []byte(want)) == 1
}

func (p *egressProxy) validatePlainRequest(r *http.Request) (egressHostPort, error) {
	key, err := p.validatePlainURL(r.URL)
	if err != nil {
		return egressHostPort{}, err
	}
	if strings.EqualFold(r.URL.Scheme, "ws") && !isWebSocketUpgradeRequest(r) {
		return egressHostPort{}, errors.New("仅允许合法 WebSocket 升级请求访问 ws 来源")
	}
	return key, nil
}

func isWebSocketUpgradeRequest(r *http.Request) bool {
	if r == nil || !strings.EqualFold(r.Method, http.MethodGet) {
		return false
	}
	return hasWebSocketUpgrade(r.Header)
}
func hasWebSocketUpgrade(header http.Header) bool {
	if !strings.EqualFold(strings.TrimSpace(header.Get("Upgrade")), "websocket") {
		return false
	}
	for _, val := range header.Values("Connection") {
		for _, tok := range strings.Split(val, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), "upgrade") {
				return true
			}
		}
	}
	return false
}

func (p *egressProxy) validatePlainURL(u *url.URL) (egressHostPort, error) {
	if u == nil || !u.IsAbs() || u.User != nil {
		return egressHostPort{}, errors.New("非法明文代理目标")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "ws" {
		return egressHostPort{}, errors.New("明文代理仅允许绝对 http/ws 目标")
	}
	host := normalizeEgressHost(u.Hostname())
	port := u.Port()
	if port == "" {
		port = "80"
	}
	key := egressHostPort{host: host, port: port}
	if !validTCPPort(key.port) || key.host == "" {
		return egressHostPort{}, errors.New("非法明文目标 host/port")
	}
	allowed := false
	if scheme == "http" {
		_, allowed = p.plainHTTP[key]
	} else {
		_, allowed = p.plainWS[key]
	}
	if !allowed {
		return egressHostPort{}, errors.New("明文目标不在允许范围")
	}
	return key, nil
}

func (p *egressProxy) rewritePlainRequest(pr *httputil.ProxyRequest) {
	in := pr.In
	out := pr.Out
	out.URL.Scheme = strings.ToLower(in.URL.Scheme)
	if out.URL.Scheme == "ws" {
		// ws handshakes are HTTP/1.1 on the wire. Chromium normally tunnels them
		// through CONNECT; this keeps a standards-compliant direct form working.
		out.URL.Scheme = "http"
	}
	out.URL.User = nil
	out.URL.Host = in.URL.Host
	out.URL.Path = in.URL.Path
	out.URL.RawPath = in.URL.RawPath
	out.URL.RawQuery = in.URL.RawQuery
	out.URL.Fragment = ""
	out.Host = in.URL.Host
	// Proxy authentication is strictly hop-by-hop. Delete it on every request,
	// not only the first request on a persistent connection.
	out.Header.Del("Proxy-Authorization")
	out.Header.Del("Proxy-Connection")
}

func (p *egressProxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	key, err := parseConnectAuthority(r.RequestURI)
	if err != nil {
		w.Header().Set("Connection", "close")
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	_, tlsAllowed := p.connectTLS[key]
	_, wsAllowed := p.plainWS[key]
	if !tlsAllowed && !wsAllowed {
		w.Header().Set("Connection", "close")
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	client, rw, err := hijacker.Hijack()
	if err != nil {
		return
	}
	cleanupClient := func() {
		_ = client.Close()
		p.untrackConn(client)
	}
	if _, err := rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err == nil {
		err = rw.Flush()
	}
	if err != nil {
		cleanupClient()
		return
	}

	// Inspect the first byte class BEFORE dialing upstream so protocol mismatches
	// never open a TCP connection to the target. For ws-only endpoints, also verify
	// that the cleartext tunnel begins with a genuine HTTP/1.1 WebSocket Upgrade.
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	first, peekErr := rw.Reader.Peek(1)
	if peekErr != nil || !connectByteClassAllowed(first[0], tlsAllowed, wsAllowed) {
		_ = client.SetReadDeadline(time.Time{})
		cleanupClient()
		return
	}
	var initialPrefix []byte
	if first[0] != 0x16 {
		hdr, herr := readWebSocketUpgradeHeader(rw.Reader)
		if herr != nil {
			_ = client.SetReadDeadline(time.Time{})
			cleanupClient()
			return
		}
		initialPrefix = hdr
	}
	_ = client.SetReadDeadline(time.Time{})

	dialCtx, cancel := context.WithTimeout(p.ctx, 10*time.Second)
	target, err := p.dialAllowedTCP(dialCtx, "tcp", net.JoinHostPort(key.host, key.port))
	cancel()
	if err != nil {
		cleanupClient()
		return
	}
	if !p.attachTunnel(client, target) {
		_ = target.Close()
		cleanupClient()
		return
	}
	go func() {
		defer p.wg.Done()
		defer p.untrackConn(client)
		var down io.Reader = target
		if len(initialPrefix) > 0 {
			defer target.Close()
			defer client.Close()
			_ = target.SetDeadline(time.Now().Add(proxyHandshakeTimeout))
			if _, err := target.Write(initialPrefix); err != nil {
				return
			}
			reader := bufio.NewReader(target)
			header, err := readHeaderBounded(reader)
			if err != nil {
				return
			}
			res, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(header)), nil)
			if err != nil || res.StatusCode != http.StatusSwitchingProtocols || !hasWebSocketUpgrade(res.Header) {
				return
			}
			_ = target.SetDeadline(time.Time{})
			down = io.MultiReader(bytes.NewReader(header), reader)
		}
		proxyTunnel(client, target, rw.Reader, down)
	}()
}

func readHeaderBounded(r *bufio.Reader) ([]byte, error) {
	var buf bytes.Buffer
	for buf.Len() < maxProxyHeaderBytes {
		line, err := r.ReadSlice('\n')
		if len(line) > 0 {
			if buf.Len()+len(line) > maxProxyHeaderBytes {
				return nil, errors.New("websocket handshake header too large")
			}
			buf.Write(line)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			return nil, err
		}
		if bytes.HasSuffix(buf.Bytes(), []byte("\r\n\r\n")) {
			break
		}
	}
	if !bytes.HasSuffix(buf.Bytes(), []byte("\r\n\r\n")) {
		return nil, errors.New("incomplete websocket handshake header")
	}
	return buf.Bytes(), nil
}

func readWebSocketUpgradeHeader(r *bufio.Reader) ([]byte, error) {
	header, err := readHeaderBounded(r)
	if err != nil {
		return nil, err
	}
	req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(header)))
	if err != nil {
		return nil, err
	}
	if !isWebSocketUpgradeRequest(req) {
		return nil, errors.New("cleartext CONNECT only permits WebSocket upgrade")
	}
	return header, nil
}

func connectByteClassAllowed(first byte, tlsAllowed, wsAllowed bool) bool {
	if first == 0x16 {
		return tlsAllowed
	}
	return wsAllowed
}

func parseConnectAuthority(authority string) (egressHostPort, error) {
	if strings.ContainsAny(authority, " \t\r\n\x00@/") {
		return egressHostPort{}, errors.New("非法 CONNECT authority")
	}
	host, port, err := net.SplitHostPort(authority)
	if err != nil {
		return egressHostPort{}, err
	}
	host = normalizeEgressHost(host)
	if host == "" || !validTCPPort(port) {
		return egressHostPort{}, errors.New("非法 CONNECT host/port")
	}
	return egressHostPort{host: host, port: port}, nil
}

type egressLimitedListener struct {
	listener net.Listener
	proxy    *egressProxy
}

func (l *egressLimitedListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.proxy.trackConn(conn) {
			return conn, nil
		}
		_ = conn.Close()
	}
}

func (l *egressLimitedListener) Close() error {
	return l.listener.Close()
}

func (l *egressLimitedListener) Addr() net.Addr {
	return l.listener.Addr()
}

func (p *egressProxy) trackConn(conn net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closing || len(p.conns) >= maxProxyConnections {
		return false
	}
	p.conns[conn] = &egressConnState{client: conn}
	return true
}

func (p *egressProxy) untrackConn(conn net.Conn) {
	p.mu.Lock()
	delete(p.conns, conn)
	p.mu.Unlock()
}

func (p *egressProxy) attachTunnel(client, target net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closing {
		return false
	}
	state := p.conns[client]
	if state == nil {
		state = &egressConnState{client: client}
		p.conns[client] = state
	}
	state.target = target
	p.wg.Add(1)
	return true
}

func proxyTunnel(client, target net.Conn, clientReader, targetReader io.Reader) {
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(target, clientReader)
		closeWrite(target)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, targetReader)
		closeWrite(client)
		done <- struct{}{}
	}()
	<-done
	// Allow brief half-close drain before forcibly closing both sockets.
	select {
	case <-done:
		_ = client.Close()
		_ = target.Close()
	case <-time.After(2 * time.Second):
		_ = client.Close()
		_ = target.Close()
		<-done
	}
}

func closeWrite(conn net.Conn) {
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.CloseWrite()
		return
	}
	_ = conn.Close()
}

func (p *egressProxy) close() {
	if p == nil {
		return
	}
	p.closeOnce.Do(func() {
		if p.cancel != nil {
			p.cancel()
		}
		p.mu.Lock()
		p.closing = true
		states := make([]*egressConnState, 0, len(p.conns))
		for _, state := range p.conns {
			states = append(states, state)
		}
		p.mu.Unlock()
		_ = p.server.Close()
		for _, state := range states {
			if state.client != nil {
				_ = state.client.Close()
			}
			if state.target != nil {
				_ = state.target.Close()
			}
		}
		p.transport.CloseIdleConnections()
		p.wg.Wait()
	})
}
