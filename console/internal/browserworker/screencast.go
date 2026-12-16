package browserworker

import (
	"sync"
	"time"

	"mooncell/console/internal/browserproto"
)

// ScreencastFrame holds a decoded screencast frame ready for dispatch.
type ScreencastFrame struct {
	Header  browserproto.FrameHeader
	Payload []byte
}

// FrameMetrics tracks frame scheduling telemetry without storing page content (§7.2).
type FrameMetrics struct {
	Epoch         uint64
	SentFrames    uint64
	DroppedFrames uint64
	UnackedFrames int
	SentBytes     uint64
}

// FrameGate implements the §7.2 bounded 2-slot frame scheduler:
//   - At most ONE in-flight frame awaiting client frameAck.
//   - At most ONE latest candidate frame; newer arrivals overwrite older candidates.
//   - Epoch increments on tab switch, resize, or reconnect, discarding stale frames.
type FrameGate struct {
	mu           sync.Mutex
	epoch        uint64
	nextSeq      uint64
	inFlight     *ScreencastFrame
	sentAt       time.Time
	candidate    *ScreencastFrame
	sentFrames   uint64
	droppedCount uint64
	sentBytes    uint64
}

// NewFrameGate initializes a FrameGate starting at epoch 1.
func NewFrameGate() *FrameGate {
	return &FrameGate{epoch: 1}
}

// Epoch returns the current fencing epoch.
func (g *FrameGate) Epoch() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.epoch
}

// AdvanceEpoch bumps the epoch (on tab switch, viewport resize, or reconnect)
// and drops any queued stale frames (§7.2).
func (g *FrameGate) AdvanceEpoch() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.epoch++
	g.inFlight = nil
	if g.candidate != nil {
		g.droppedCount++
		g.candidate = nil
	}
	return g.epoch
}

// Enqueue accepts a freshly decoded frame for the current epoch.
// Returns a frame immediately if no frame is in-flight; otherwise stores it as the
// single latest candidate (overwriting any previous un-sent candidate and counting a drop).
func (g *FrameGate) Enqueue(tabID string, expectedEpoch uint64, codec browserproto.ImageCodec, width, height int, payload []byte) (*ScreencastFrame, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if expectedEpoch != g.epoch {
		return nil, false
	}
	g.nextSeq++
	f := &ScreencastFrame{
		Header: browserproto.FrameHeader{
			TabID:  tabID,
			Epoch:  g.epoch,
			Seq:    g.nextSeq,
			Codec:  codec,
			Width:  width,
			Height: height,
		},
		Payload: payload,
	}
	if g.inFlight == nil {
		return g.sendLocked(f, time.Now()), true
	}
	if g.candidate != nil {
		g.droppedCount++
	}
	g.candidate = f
	return nil, false
}

// Ack records a client frameAck for (epoch, seq).
// Ignores stale epochs; when matching the in-flight frame, immediately pops the latest candidate if queued.
func (g *FrameGate) Ack(tabID string, epoch, seq uint64) (*ScreencastFrame, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if epoch != g.epoch || g.inFlight == nil || seq != g.inFlight.Header.Seq || tabID != g.inFlight.Header.TabID {
		return nil, false
	}
	g.inFlight = nil
	if g.candidate == nil {
		return nil, false
	}
	return g.sendLocked(g.candidate, time.Now()), true
}

func (g *FrameGate) sendLocked(f *ScreencastFrame, now time.Time) *ScreencastFrame {
	g.candidate = nil
	g.inFlight = f
	g.sentAt = now
	g.sentFrames++
	g.sentBytes += uint64(len(f.Payload))
	return f
}

// A downstream queue can drop the only outstanding frame. Retry even on a static page,
// with a fresh sequence so late acknowledgements cannot unlock the replacement.
func (g *FrameGate) retryExpired(now time.Time) *ScreencastFrame {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inFlight == nil || now.Sub(g.sentAt) < 4*time.Second {
		return nil
	}
	f := g.candidate
	if f == nil {
		copyFrame := *g.inFlight
		g.nextSeq++
		copyFrame.Header.Seq = g.nextSeq
		f = &copyFrame
	}
	g.droppedCount++
	return g.sendLocked(f, now)
}

// Metrics returns a snapshot of current frame counters.
func (g *FrameGate) Metrics() FrameMetrics {
	g.mu.Lock()
	defer g.mu.Unlock()
	unacked := 0
	if g.inFlight != nil {
		unacked = 1
	}
	return FrameMetrics{
		Epoch:         g.epoch,
		SentFrames:    g.sentFrames,
		DroppedFrames: g.droppedCount,
		UnackedFrames: unacked,
		SentBytes:     g.sentBytes,
	}
}
