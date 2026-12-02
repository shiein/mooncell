package agentapp

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func buildTestTarGz(t *testing.T, entries []struct {
	name     string
	typeflag byte
	body     string
	linkname string
}) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		hdr := &tar.Header{
			Name:     e.name,
			Mode:     0o755,
			Typeflag: e.typeflag,
			Linkname: e.linkname,
			Size:     int64(len(e.body)),
		}
		if e.typeflag == tar.TypeDir {
			hdr.Mode = 0o755
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if e.typeflag == tar.TypeReg && len(e.body) > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "test.tar.gz")
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPhase6AgentRegressions(t *testing.T) {
	t.Run("unsafeAgentConfigReason rejects half-configured TLS", func(t *testing.T) {
		cfg := &Config{
			Server:   ServerConfig{Addr: "127.0.0.1", Port: 9100},
			Security: SecurityConfig{Token: defaultAgentToken, TLSCert: "/etc/cert.pem"},
		}
		if reason := unsafeAgentConfigReason(cfg); reason == "" {
			t.Fatal("expected half-configured TLS (cert only) to be rejected")
		}
		cfg.Security.TLSCert = ""
		cfg.Security.TLSKey = "/etc/key.pem"
		if reason := unsafeAgentConfigReason(cfg); reason == "" {
			t.Fatal("expected half-configured TLS (key only) to be rejected")
		}
		cfg.Security.TLSCert = "/etc/cert.pem"
		if reason := unsafeAgentConfigReason(cfg); reason != "" {
			t.Fatalf("unexpected error when both cert and key set: %s", reason)
		}
	})

	t.Run("runDeployTomcat rejects non-war and deploy-root paths", func(t *testing.T) {
		root := t.TempDir()
		a := &agent{cfg: &Config{Paths: PathsConfig{DeployRoots: []string{root}}}}
		artifact := filepath.Join(t.TempDir(), "app.war")
		_ = os.WriteFile(artifact, []byte("war"), 0o600)

		res := a.runDeployTomcat(DeployConfig{ID: "app1", BinPath: filepath.Join(root, "app.jar")}, artifact, func(Step) {})
		if res.Result != "failed" {
			t.Fatalf("non-.war should fail, got %s", res.Result)
		}

		sentinel := filepath.Join(root, "keep.txt")
		_ = os.WriteFile(sentinel, []byte("stay"), 0o600)
		// /root/.war -> TrimSuffix(".war") == /root/ == root! Must be blocked before touching root.
		res2 := a.runDeployTomcat(DeployConfig{ID: "app1", BinPath: filepath.Join(root, ".war")}, artifact, func(Step) {})
		if res2.Result != "failed" {
			t.Fatalf("exploded==deploy_root should fail, got %s", res2.Result)
		}
		if _, err := os.Stat(sentinel); err != nil {
			t.Fatalf("sentinel in deploy root was removed: %v", err)
		}
	})

	t.Run("prepareRestore rejects dot backup", func(t *testing.T) {
		root := t.TempDir()
		a := &agent{cfg: &Config{Paths: PathsConfig{DeployRoots: []string{root}}}}
		body := `{"config":{"binPath":"` + filepath.Join(root, "app") + `"},"backup":"."}`
		req := httptest.NewRequest(http.MethodPost, "/api/apps/app1/restore", strings.NewReader(body))
		req.SetPathValue("id", "app1")
		rec := httptest.NewRecorder()
		if _, _, ok := a.prepareRestore(rec, req); ok || rec.Code != http.StatusBadRequest {
			t.Fatalf("backup '.' expected ok=false status=400, got ok=%v status=%d", ok, rec.Code)
		}
	})

	t.Run("validateUnitFields rejects trailing backslash and systemdQuoteEnv escapes percent", func(t *testing.T) {
		if err := validateUnitFields(DeployConfig{Name: "app", BinPath: "/srv/app", Args: `foo\`}); err == nil {
			t.Fatal("trailing backslash in Args should be rejected")
		}
		if err := validateUnitFields(DeployConfig{Name: "app", BinPath: "/srv/app", Env: map[string]string{"K": `val\`}}); err == nil {
			t.Fatal("trailing backslash in Env should be rejected")
		}
		got := systemdQuoteEnv("TOKEN", `a%b"c\d`)
		want := `Environment="TOKEN=a%%b\"c\\d"`
		if got != want {
			t.Fatalf("systemdQuoteEnv = %q, want %q", got, want)
		}
	})

	t.Run("parsePm2PidOnline and isUnixSec edge cases", func(t *testing.T) {
		if parsePm2PidOnline("") || parsePm2PidOnline("0") || parsePm2PidOnline("-1") {
			t.Fatal("empty/0/-1 pid should be offline")
		}
		if !parsePm2PidOnline("[PM2] banner\n0\n1234\n") {
			t.Fatal("expected valid positive pid line to report online")
		}
		if isUnixSec("-1") || isUnixSec("") || !isUnixSec("0") || !isUnixSec("1700000000") {
			t.Fatal("isUnixSec validation mismatch")
		}
	})

	t.Run("extractTarSafe symlink policy for untrusted vs backup", func(t *testing.T) {
		archRel := buildTestTarGz(t, []struct {
			name     string
			typeflag byte
			body     string
			linkname string
		}{
			{name: "bin/", typeflag: tar.TypeDir},
			{name: "bin/real", typeflag: tar.TypeReg, body: "ok"},
			{name: "bin/cur", typeflag: tar.TypeSymlink, linkname: "real"},
		})
		if err := extractTarSafe(archRel, filepath.Join(t.TempDir(), "untrusted"), true, &extractLimits{}, false); err == nil {
			t.Fatal("untrusted archive should reject symlinks")
		}
		trustedDest := filepath.Join(t.TempDir(), "trusted")
		_ = os.MkdirAll(trustedDest, 0o755)
		if err := extractTarSafe(archRel, trustedDest, true, &extractLimits{}, true); err != nil {
			t.Fatalf("trusted backup should allow intra-root relative symlink: %v", err)
		}

		archEsc := buildTestTarGz(t, []struct {
			name     string
			typeflag byte
			body     string
			linkname string
		}{
			{name: "esc", typeflag: tar.TypeSymlink, linkname: "../../etc/passwd"},
		})
		if err := extractTarSafe(archEsc, filepath.Join(t.TempDir(), "esc"), true, &extractLimits{}, true); err == nil {
			t.Fatal("trusted backup must still reject escaping symlink")
		}
	})

	t.Run("atomicReplace rejects symlink destination", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src")
		outside := filepath.Join(dir, "outside")
		link := filepath.Join(dir, "dst")
		_ = os.WriteFile(src, []byte("new"), 0o600)
		_ = os.WriteFile(outside, []byte("keep"), 0o600)
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		if err := atomicReplace(src, link); err == nil {
			t.Fatal("atomicReplace must reject symlink target")
		}
	})
}
