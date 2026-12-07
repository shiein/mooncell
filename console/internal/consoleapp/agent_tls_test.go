package consoleapp

import (
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTLSAgentPolicyAppliesToExistingRegistration(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	if err := s.addAgent("fixture", "fixture", "http://192.0.2.1:9100", "fixture-token"); err != nil {
		t.Fatal(err)
	}
	a := &api{store: s, requireTLSAgents: true}
	if _, _, err := a.resolveAgentByID("fixture").get("/api/ping"); !errors.Is(err, errAgentTLSRequired) {
		t.Fatalf("unexpected error for stored plaintext Agent: %v", err)
	}
	res := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"name":"fixture","addr":"https://192.0.2.1:9100"}`))
	req.SetPathValue("id", "fixture")
	a.editAgent(res, req)
	row, ok := s.getAgent("fixture")
	if res.Code != http.StatusOK || !ok || row.Addr != "https://192.0.2.1:9100" || row.Token != "fixture-token" ||
		!strings.HasPrefix(a.resolveAgentByID("fixture").base, "https://") {
		t.Fatalf("HTTPS migration or cache invalidation failed: %d", res.Code)
	}
}

func TestTLSAgentUsesConfiguredRoots(t *testing.T) {
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	roots := x509.NewCertPool()
	roots.AddCert(target.Certificate())
	cl := newAgentClient(AgentConfig{Addr: target.URL, roots: roots, requireTLS: true})
	if status, _, err := cl.get("/api/ping"); err != nil || status != http.StatusOK {
		t.Fatalf("custom Agent CA failed: %d, %v", status, err)
	}
}

func TestAgentBaseScheme(t *testing.T) {
	cases := []struct{ addr, want string }{
		{"10.0.0.5:9100", "http://10.0.0.5:9100"}, // 裸 host:port 默认 http(向后兼容)
		{"http://10.0.0.5:9100", "http://10.0.0.5:9100"},
		{"https://10.0.0.5:9100", "https://10.0.0.5:9100"}, // 显式 https 原样
	}
	for _, c := range cases {
		if got := agentBase(c.addr); got != c.want {
			t.Errorf("agentBase(%q)=%q, want %q", c.addr, got, c.want)
		}
	}
}

func TestIsPlaintextNonLoopback(t *testing.T) {
	yes := []string{"10.0.0.5:9100", "http://10.0.0.5:9100", "http://example.com:9100"}
	for _, a := range yes {
		if !isPlaintextNonLoopback(a) {
			t.Errorf("%q 应判为非 loopback 明文(须拒绝)", a)
		}
	}
	no := []string{
		"https://10.0.0.5:9100", // TLS
		"127.0.0.1:9100",        // loopback
		"http://127.0.0.1:9100", // loopback 明文可接受(不过网)
		"localhost:9100",        // loopback
		"http://[::1]:9100",     // IPv6 loopback
	}
	for _, a := range no {
		if isPlaintextNonLoopback(a) {
			t.Errorf("%q 不应判为非 loopback 明文", a)
		}
	}
}

func TestValidAgentAddrAllowsScheme(t *testing.T) {
	ok := []string{"10.0.0.5:9100", "http://10.0.0.5:9100", "https://10.0.0.5:9100", "localhost:80"}
	for _, a := range ok {
		if !validAgentAddr(a) {
			t.Errorf("%q 应为合法地址", a)
		}
	}
	bad := []string{"", "10.0.0.5", "http://10.0.0.5:9100/path", "ftp://x:1", "10.0.0.5:abc"}
	for _, a := range bad {
		if validAgentAddr(a) {
			t.Errorf("%q 应为非法地址", a)
		}
	}
}
