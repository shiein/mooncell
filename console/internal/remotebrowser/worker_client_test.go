package remotebrowser

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"mooncell/console/internal/browserproto"
)

type fakeWorkerPeer struct {
	conn    net.Conn
	writeMu sync.Mutex
}

func (p *fakeWorkerPeer) sendEnvelope(env browserproto.IPCEnvelope) error {
	body, err := json.Marshal(env)
	if err != nil {
		return err
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	return browserproto.WriteLengthPrefixed(p.conn, body, browserproto.MaxIPCMessageBytes)
}

func (p *fakeWorkerPeer) send(t *testing.T, env browserproto.IPCEnvelope) {
	t.Helper()
	if err := p.sendEnvelope(env); err != nil {
		t.Fatalf("write fake worker envelope: %v", err)
	}
}

func compileMuxTestSite(t *testing.T, sockPath string) *CompiledSite {
	t.Helper()
	current, err := user.Current()
	if err != nil {
		t.Fatalf("current user: %v", err)
	}
	p := sampleSite()
	p.Socket = sockPath
	p.WorkerUser = current.Username
	site, err := CompileSite(p)
	if err != nil {
		t.Fatalf("CompileSite: %v", err)
	}
	return site
}

// startFakeWorkerMux accepts Unix connections and answers hello/check requests. Accepted
// peers are exposed so tests can inject asynchronous events on the same server-side
// connection while all writes remain serialized.
func startFakeWorkerMux(t *testing.T, site *CompiledSite) <-chan *fakeWorkerPeer {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(site.Policy.Socket), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(site.Policy.Socket)
	ln, err := net.Listen("unix", site.Policy.Socket)
	if err != nil {
		t.Fatalf("listen fake worker: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	peers := make(chan *fakeWorkerPeer, 4)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			peer := &fakeWorkerPeer{conn: conn}
			peers <- peer
			go func() {
				defer conn.Close()
				for {
					raw, err := browserproto.ReadLengthPrefixed(conn, browserproto.MaxIPCMessageBytes)
					if err != nil {
						return
					}
					var req browserproto.IPCEnvelope
					if err := browserproto.DecodeStrictJSON(raw, &req); err != nil {
						return
					}
					if req.Kind != browserproto.IPCHello && req.Kind != browserproto.IPCCheck {
						continue
					}
					payload, _ := json.Marshal(browserproto.HelloPayload{
						ProtocolVersion: browserproto.ProtocolVersion,
						SiteID:          site.Policy.ID,
						PolicyDigest:    site.PolicyDigest,
						Capabilities:    site.Capabilities,
					})
					if err := peer.sendEnvelope(browserproto.IPCEnvelope{
						ProtocolVersion: browserproto.ProtocolVersion,
						RequestID:       req.RequestID,
						Kind:            req.Kind,
						SiteID:          site.Policy.ID,
						PolicyDigest:    site.PolicyDigest,
						Payload:         payload,
					}); err != nil {
						return
					}
				}
			}()
		}
	}()
	return peers
}

func sendFakeNotice(t *testing.T, peer *fakeWorkerPeer, site *CompiledSite, sessionID, text string) {
	t.Helper()
	payload, err := json.Marshal(browserproto.ServerEvent{Type: browserproto.EvtNotice, Text: text})
	if err != nil {
		t.Fatal(err)
	}
	peer.send(t, browserproto.IPCEnvelope{
		ProtocolVersion: browserproto.ProtocolVersion,
		Kind:            browserproto.IPCEvent,
		SiteID:          site.Policy.ID,
		PolicyDigest:    site.PolicyDigest,
		WorkerSessionID: sessionID,
		Payload:         payload,
	})
}

func subscriptionPresent(mux *siteMuxConn, sessionID string, id uint64) bool {
	mux.mu.Lock()
	defer mux.mu.Unlock()
	_, ok := mux.subs[sessionID][id]
	return ok
}

func TestSiteMuxSlowSubscriberIsDetachedWithoutKillingMux(t *testing.T) {
	tmp, err := os.MkdirTemp("/tmp", "mcmux-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	site := compileMuxTestSite(t, filepath.Join(tmp, "control.sock"))
	peers := startFakeWorkerMux(t, site)

	client := NewUnixWorkerClient()
	if runtime.GOOS != "linux" {
		client.skipPeerCred = true
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	mux, err := client.connForSite(ctx, site)
	if err != nil {
		t.Fatalf("connForSite: %v", err)
	}
	var peer *fakeWorkerPeer
	select {
	case peer = <-peers:
	case <-time.After(time.Second):
		t.Fatal("fake worker did not accept mux connection")
	}

	full := make(chan WorkerEvent, 32)
	other := make(chan WorkerEvent, 4)
	mux.mu.Lock()
	mux.subs["ws_slow"] = map[uint64]chan WorkerEvent{1: full}
	mux.subs["ws_other"] = map[uint64]chan WorkerEvent{2: other}
	mux.mu.Unlock()

	for i := 0; i < 32; i++ {
		sendFakeNotice(t, peer, site, "ws_slow", "fill")
	}
	deadline := time.Now().Add(time.Second)
	for len(full) < 32 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(full) != 32 {
		t.Fatalf("failed to fill subscriber queue, len=%d", len(full))
	}

	// The next event cannot be queued. Only this wedged subscription may be detached;
	// the site mux and unrelated sessions must remain usable.
	sendFakeNotice(t, peer, site, "ws_slow", "overflow")
	deadline = time.Now().Add(time.Second)
	for subscriptionPresent(mux, "ws_slow", 1) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if subscriptionPresent(mux, "ws_slow", 1) {
		t.Fatal("slow subscriber was not detached")
	}
	var sawSlowErr bool
	for i := 0; i < 32; i++ {
		ev := <-full
		if errors.Is(ev.Err, ErrWorkerConsumerSlow) {
			sawSlowErr = true
		}
	}
	if !sawSlowErr {
		t.Fatal("detached slow subscriber did not receive ErrWorkerConsumerSlow")
	}
	if _, ok := <-full; ok {
		t.Fatal("detached subscriber channel must be closed")
	}

	sendFakeNotice(t, peer, site, "ws_other", "still alive")
	select {
	case ev := <-other:
		if ev.Event == nil || ev.Event.Text != "still alive" {
			t.Fatalf("unexpected other-session event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("unrelated subscriber stopped receiving events")
	}
	callCtx, cancelCall := context.WithTimeout(context.Background(), time.Second)
	if _, err := mux.call(callCtx, browserproto.IPCHello, "", nil); err != nil {
		cancelCall()
		t.Fatalf("mux control call failed after subscriber detach: %v", err)
	}
	cancelCall()

	// Closing the mux must not block behind a full subscriber channel.
	blocked := make(chan WorkerEvent, 1)
	blocked <- WorkerEvent{}
	mux.mu.Lock()
	mux.subs["ws_blocked_close"] = map[uint64]chan WorkerEvent{3: blocked}
	mux.mu.Unlock()
	closeDone := make(chan struct{})
	go func() {
		mux.close(context.Canceled)
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("mux close blocked behind a full subscriber")
	}
}

func TestSiteMuxDropsOverflowFramesWithoutDetachingAndNotifiesDisconnect(t *testing.T) {
	tmp, err := os.MkdirTemp("/tmp", "mcmux-frame-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	site := compileMuxTestSite(t, filepath.Join(tmp, "control.sock"))
	peers := startFakeWorkerMux(t, site)

	disconnected := make(chan string, 1)
	client := NewUnixWorkerClient()
	if runtime.GOOS != "linux" {
		client.skipPeerCred = true
	}
	client.SetOnSiteDisconnect(func(siteID string) {
		disconnected <- siteID
	})
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	mux, err := client.connForSite(ctx, site)
	if err != nil {
		t.Fatalf("connForSite: %v", err)
	}
	var peer *fakeWorkerPeer
	select {
	case peer = <-peers:
	case <-time.After(time.Second):
		t.Fatal("fake worker did not accept mux connection")
	}

	full := make(chan WorkerEvent, 1)
	full <- WorkerEvent{Frame: []byte{1, 2, 3}}
	mux.mu.Lock()
	mux.subs["ws_frames"] = map[uint64]chan WorkerEvent{1: full}
	mux.mu.Unlock()

	// Dispatching a binary frame to a full channel must drop the frame, NOT detach the subscriber.
	mux.dispatchWorkerEvent("ws_frames", WorkerEvent{Frame: []byte{4, 5, 6}})
	if !subscriptionPresent(mux, "ws_frames", 1) {
		t.Fatal("overflowing binary frame detached a live subscriber")
	}

	// Unexpected peer disconnect must notify onDisconnect so detached sessions are reaped.
	_ = peer.conn.Close()
	select {
	case siteID := <-disconnected:
		if siteID != site.Policy.ID {
			t.Fatalf("unexpected disconnected siteID=%q", siteID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("unexpected worker disconnect did not trigger onDisconnect callback")
	}
}
