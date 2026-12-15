package remotebrowser

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
)

// ErrHTTPSRequired indicates a request did not arrive via direct TLS or a configured trusted proxy.
var ErrHTTPSRequired = errors.New("远程浏览器仅允许经可信 HTTPS 入口访问")

// OriginGuard enforces §6.1 strict single-public_origin HTTPS and Origin verification.
// Unlike serverops/origin.go, empty Origin is ALWAYS rejected on WebSocket and mutating requests,
// and X-Forwarded-Proto is ONLY accepted from configured trusted_proxies.
type OriginGuard struct {
	publicOrigin   string
	publicHostPort string // canonical host:effectivePort
	trustedProxies []netip.Prefix
}

// NewOriginGuard constructs an OriginGuard from validated public_origin and trusted_proxies.
func NewOriginGuard(publicOrigin string, trustedProxies []string) (*OriginGuard, error) {
	norm, err := NormalizeOrigin(publicOrigin, false, true)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(norm)
	if err != nil {
		return nil, err
	}
	prefixes := make([]netip.Prefix, 0, len(trustedProxies))
	for _, raw := range trustedProxies {
		p, err := ParseTrustedProxyPrefix(raw)
		if err != nil {
			return nil, err
		}
		prefixes = append(prefixes, p)
	}
	host := normalizeCanonicalHost(u.Hostname())
	port := effectivePort("https", u.Port())
	return &OriginGuard{
		publicOrigin:   norm,
		publicHostPort: formatHostEffectivePort(host, port),
		trustedProxies: prefixes,
	}, nil
}

// PublicOrigin returns the normalized HTTPS public_origin.
func (g *OriginGuard) PublicOrigin() string {
	if g == nil {
		return ""
	}
	return g.publicOrigin
}

// ValidateHTTPS verifies the request arrived over direct TLS or via a configured
// trusted proxy asserting a single unambiguous X-Forwarded-Proto: https, and that
// the Host header matches public_origin (§6.1).
func (g *OriginGuard) ValidateHTTPS(r *http.Request) error {
	if g == nil {
		return errors.New("来源校验未初始化")
	}
	if r.TLS == nil {
		if !g.isTrustedProxyHTTPS(r) {
			return ErrHTTPSRequired
		}
	}
	reqHost, err := normalizeHostHeader(r.Host, "https")
	if err != nil || reqHost != g.publicHostPort {
		return fmt.Errorf("请求主机 %q 与已配置的 public_origin 不一致", r.Host)
	}
	return nil
}

// ValidateOrigin requires a non-empty Origin header exactly equal to public_origin (§6.1).
func (g *OriginGuard) ValidateOrigin(r *http.Request) error {
	if g == nil {
		return errors.New("来源校验未初始化")
	}
	vals := r.Header.Values("Origin")
	if len(vals) != 1 {
		return errors.New("缺少或存在多个 Origin 请求头")
	}
	raw := strings.TrimSpace(vals[0])
	if raw == "" || strings.EqualFold(raw, "null") {
		return errors.New("拒绝空或 null Origin")
	}
	norm, err := NormalizeOrigin(raw, false, true)
	if err != nil {
		return fmt.Errorf("非法 Origin: %w", err)
	}
	if norm != g.publicOrigin {
		return fmt.Errorf("Origin %q 与 public_origin 不匹配", norm)
	}
	return nil
}

// ValidateRequest enforces HTTPS+Host on every request, and strict Origin on WS upgrades
// and state-changing HTTP methods.
func (g *OriginGuard) ValidateRequest(r *http.Request, isWebSocket bool) error {
	if err := g.ValidateHTTPS(r); err != nil {
		return err
	}
	if isWebSocket || isMutatingMethod(r.Method) {
		if err := g.ValidateOrigin(r); err != nil {
			return err
		}
	}
	return nil
}

func (g *OriginGuard) isTrustedProxyHTTPS(r *http.Request) bool {
	if len(g.trustedProxies) == 0 {
		return false
	}
	ip, ok := parseRemoteIP(r.RemoteAddr)
	if !ok {
		return false
	}
	trusted := false
	for _, p := range g.trustedProxies {
		if p.Contains(ip) {
			trusted = true
			break
		}
	}
	if !trusted {
		return false
	}
	// Must have exactly one X-Forwarded-Proto header with a single exact value "https"
	// (rejects comma-separated multi-value spoofing like "http, https").
	protos := r.Header.Values("X-Forwarded-Proto")
	if len(protos) != 1 {
		return false
	}
	val := strings.TrimSpace(protos[0])
	if strings.Contains(val, ",") {
		return false
	}
	return strings.EqualFold(val, "https")
}

func parseRemoteIP(remoteAddr string) (netip.Addr, bool) {
	host := strings.TrimSpace(remoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

func normalizeHostHeader(hostHeader, scheme string) (string, error) {
	raw := strings.TrimSpace(hostHeader)
	if raw == "" || strings.ContainsAny(raw, " \t\r\n/\\@?#") {
		return "", errors.New("空或非法 Host")
	}
	u, err := url.Parse(scheme + "://" + raw)
	if err != nil || u.User != nil || u.Hostname() == "" || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New("解析 Host 失败")
	}
	if port := u.Port(); port != "" && !validStrictPort(port) {
		return "", errors.New("Host 端口非法")
	}
	host := normalizeCanonicalHost(u.Hostname())
	port := effectivePort(scheme, u.Port())
	return formatHostEffectivePort(host, port), nil
}

func formatHostEffectivePort(host, port string) string {
	if strings.Contains(host, ":") {
		return "[" + host + "]:" + port
	}
	return host + ":" + port
}

func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	default:
		return true
	}
}
