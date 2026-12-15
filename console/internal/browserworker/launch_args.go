package browserworker

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"

	"mooncell/console/internal/browserproto"
)

// BuildChromiumArgs produces the fixed baseline Chromium launch flags (§3.3).
// Hard guardrails:
//   - Always uses --headless=new and private --remote-debugging-pipe (never --remote-debugging-port).
//   - Always uses an isolated per-session --user-data-dir.
//   - NEVER weakens Chromium Linux sandbox (--no-sandbox is forbidden).
//   - NEVER ignores TLS certificate errors (--ignore-certificate-errors is forbidden).
//   - Preserves default graphics backend and password store choices (§3.3).
func BuildChromiumArgs(userDataDir string, vp browserproto.Viewport) ([]string, error) {
	return BuildChromiumArgsWithProxy(userDataDir, vp, "")
}

// BuildChromiumArgsWithProxy adds the session-scoped controlled egress proxy.
// proxyAddr is not operator/user controlled input; it must be the loopback
// listener freshly created by Worker for this Chromium session.
func BuildChromiumArgsWithProxy(userDataDir string, vp browserproto.Viewport, proxyAddr string) ([]string, error) {
	if !filepath.IsAbs(strings.TrimSpace(userDataDir)) {
		return nil, errors.New("userDataDir must be an absolute path")
	}
	if err := vp.Validate(); err != nil {
		return nil, err
	}
	args := []string{
		"--headless=new",
		"--remote-debugging-pipe",
		"--user-data-dir=" + userDataDir,
		fmt.Sprintf("--window-size=%d,%d", vp.Width, vp.Height),
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-sync",
		"--disable-extensions",
		"--disable-default-apps",
		"--disable-background-networking",
		"--disable-component-update",
		"--disable-features=Translate,OptimizationHints,MediaRouter",
		"--metrics-recording-only",
		"--mute-audio",
		"about:blank",
	}
	if strings.TrimSpace(proxyAddr) != "" {
		if err := validateLoopbackProxyAddr(proxyAddr); err != nil {
			return nil, err
		}
		// <-loopback subtracts Chromium's implicit localhost bypass so even loopback
		// test/enterprise endpoints traverse the same authenticated controlled egress.
		// Non-proxied UDP is disabled because this HTTP CONNECT egress cannot audit or
		// allowlist opaque UDP flows; normal HTTP/HTTPS/WS office traffic uses TCP.
		args = append(args,
			"--proxy-server=http://"+proxyAddr,
			"--proxy-bypass-list=<-loopback>",
			"--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
			// Proxied hostnames are resolved by the controlled egress, never by the
			// browser process. This fixed resolver rule makes DNS prefetch and renderer-
			// initiated fallback resolution fail closed instead of leaking beside the proxy.
			"--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1",
			"--disable-quic",
		)
	}
	if err := ValidateLaunchArgs(args); err != nil {
		return nil, err
	}
	return args, nil
}

func validateLoopbackProxyAddr(addr string) error {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return fmt.Errorf("受控出口地址无效: %w", err)
	}
	if host != "127.0.0.1" {
		return fmt.Errorf("受控出口仅允许 127.0.0.1，拒绝 %q", host)
	}
	if !validTCPPort(port) {
		return fmt.Errorf("受控出口端口无效 %q", port)
	}
	return nil
}

var forbiddenArgPrefixes = []string{
	"--no-sandbox",
	"--disable-setuid-sandbox",
	"--disable-seccomp-filter-sandbox",
	"--remote-debugging-port",
	"--remote-debugging-address",
	"--ignore-certificate-errors",
	"--allow-running-insecure-content",
	"--disable-web-security",
	"--password-store=basic",
	"--disable-gpu",
}

// ValidateLaunchArgs enforces §3.3 security invariants on Chromium CLI arguments.
func ValidateLaunchArgs(args []string) error {
	hasPipe := false
	hasUserDir := false
	for _, a := range args {
		lower := strings.ToLower(strings.TrimSpace(a))
		for _, bad := range forbiddenArgPrefixes {
			if lower == bad || strings.HasPrefix(lower, bad+"=") {
				return fmt.Errorf("禁止的 Chromium 启动参数: %s", a)
			}
		}
		if lower == "--remote-debugging-pipe" {
			hasPipe = true
		}
		if strings.HasPrefix(lower, "--user-data-dir=") && len(lower) > len("--user-data-dir=") {
			hasUserDir = true
		}
	}
	if !hasPipe {
		return errors.New("缺少必需参数 --remote-debugging-pipe")
	}
	if !hasUserDir {
		return errors.New("缺少必需参数 --user-data-dir")
	}
	return nil
}
