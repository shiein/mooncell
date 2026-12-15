package browserworker

import (
	"errors"
	"fmt"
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
	if err := ValidateLaunchArgs(args); err != nil {
		return nil, err
	}
	return args, nil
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
