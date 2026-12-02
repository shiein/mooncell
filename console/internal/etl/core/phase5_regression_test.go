package core_test

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mooncell/console/internal/etl/core"
)

func TestPhase5CoreRegressions(t *testing.T) {
	t.Run("Convert float64 2^63 to KindInteger overflows safely", func(t *testing.T) {
		if _, err := core.Convert(math.Exp2(63), core.KindInteger, core.ConvertOptions{}); err == nil {
			t.Fatal("2^63 must fail integer conversion instead of overflowing")
		}
	})

	t.Run("Value JSON round-trip preserves 64-bit ints as string and KindBinary", func(t *testing.T) {
		big := int64(9007199254740993)
		b, err := json.Marshal(core.NewValue(big))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), `"9007199254740993"`) {
			t.Fatalf("expected string-encoded unsafe int64, got %s", b)
		}
		var outInt core.Value
		if err := json.Unmarshal(b, &outInt); err != nil || outInt.V != big {
			t.Fatalf("unmarshal unsafe int64 failed: %+v err=%v", outInt, err)
		}

		raw := []byte{0xde, 0xad, 0xbe, 0xef}
		bb, err := json.Marshal(core.NewValue(raw))
		if err != nil {
			t.Fatal(err)
		}
		var outBin core.Value
		if err := json.Unmarshal(bb, &outBin); err != nil {
			t.Fatalf("unmarshal KindBinary failed: %v", err)
		}
		if got, ok := outBin.V.([]byte); !ok || !bytes.Equal(got, raw) {
			t.Fatalf("KindBinary mismatch: %#v", outBin.V)
		}
	})

	t.Run("GuardedTransport clears proxy and blocks loopback; CheckRedirect strips headers", func(t *testing.T) {
		tr := core.GuardedTransport(core.MapEnv{})
		if tr.Proxy != nil {
			t.Fatal("GuardedTransport must clear Proxy")
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		cli := core.GuardedHTTPClient(core.MapEnv{}, 0)
		if _, err := cli.Get(srv.URL); err == nil {
			t.Fatal("expected loopback request to fail when HTTPAllowLoopback is false")
		}

		var gotAuth, gotCustom string
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			gotCustom = r.Header.Get("X-Secret")
			w.WriteHeader(http.StatusOK)
		}))
		defer target.Close()
		redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/final", http.StatusFound)
		}))
		defer redir.Close()

		k, v := core.HTTPAllowLoopbackEntry(true)
		allowCli := core.GuardedHTTPClient(core.MapEnv{k: v}, 0)
		req, _ := http.NewRequest("GET", redir.URL, nil)
		req.Header.Set("Authorization", "Bearer topsecret")
		req.Header.Set("X-Secret", "hidden")
		resp, err := allowCli.Do(req)
		if err != nil {
			t.Fatalf("redirect request failed: %v", err)
		}
		resp.Body.Close()
		if gotAuth != "" || gotCustom != "" {
			t.Fatalf("cross-origin redirect leaked headers: Authorization=%q X-Secret=%q", gotAuth, gotCustom)
		}
	})
}
