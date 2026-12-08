package agentapp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestSystemSamplerDoesNotBlockHealthEndpoints(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := &agent{started: time.Now()}
	started := make(chan struct{})
	allowSample := make(chan struct{})
	releaseSample := sync.OnceFunc(func() { close(allowSample) })
	defer releaseSample()
	collectStarted := sync.OnceFunc(func() { close(started) })

	samplerStarted := make(chan struct{})
	go func() {
		a.startSystemSampler(ctx, func() SystemInfo {
			collectStarted()
			<-allowSample
			return SystemInfo{CPUPercent: 12.5}
		})
		close(samplerStarted)
	}()
	select {
	case <-samplerStarted:
	case <-time.After(time.Second):
		t.Fatal("startSystemSampler blocked on the first sample")
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("the first sample did not start")
	}

	req := httptest.NewRequest(http.MethodGet, "/api/ping", nil)
	ping := httptest.NewRecorder()
	a.ping(ping, req)
	if ping.Code != http.StatusOK {
		t.Fatalf("ping while sampling: status %d", ping.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/system", nil)
	pending := httptest.NewRecorder()
	a.system(pending, req)
	if pending.Code != http.StatusServiceUnavailable {
		t.Fatalf("system before first sample: status %d, want 503", pending.Code)
	}
	var state map[string]string
	if err := json.Unmarshal(pending.Body.Bytes(), &state); err != nil || state["code"] != "SYSTEM_SAMPLE_PENDING" {
		t.Fatalf("system before first sample: body %s, decode error %v", pending.Body.String(), err)
	}

	releaseSample()
	deadline := time.Now().Add(time.Second)
	for {
		w := httptest.NewRecorder()
		a.system(w, req)
		if w.Code == http.StatusOK {
			var got SystemInfo
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.CPUPercent != 12.5 {
				t.Fatalf("system snapshot: %s, decode error %v", w.Body.String(), err)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("system snapshot did not become available")
		}
		time.Sleep(time.Millisecond)
	}
}
