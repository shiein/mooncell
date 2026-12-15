package browserworker

import (
	"sync"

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
	inFlight     bool
	inFlightSeq  uint64
	inFlightTab  string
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
	g.inFlight = false
	g.inFlightSeq = 0
	g.inFlightTab = ""
	if g.candidate != nil {
		g.droppedCount++
		g.candidate = nil
	}
	return g.epoch
}

// Enqueue accepts a freshly decoded frame for the current epoch.
// Returns a frame immediately if no frame is in-flight; otherwise stores it as the
// single latest candidate (overwriting any previous un-sent candidate and counting a drop).
func (g *FrameGate) Enqueue(tabID string, codec browserproto.ImageCodec, width, height int, payload []byte) (*ScreencastFrame, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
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
	if !g.inFlight {
		g.inFlight = true
		g.inFlightSeq = f.Header.Seq
		g.inFlightTab = f.Header.TabID
		g.sentFrames++
		g.sentBytes += uint64(len(payload))
		return f, true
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
	if epoch != g.epoch || !g.inFlight || seq != g.inFlightSeq || tabID != g.inFlightTab {
		return nil, false
	}
	if g.candidate != nil {
		next := g.candidate
		g.candidate = nil
		g.inFlight = true
		g.inFlightSeq = next.Header.Seq
		g.inFlightTab = next.Header.TabID
		g.sentFrames++
		g.sentBytes += uint64(len(next.Payload))
		return next, true
	}
	g.inFlight = false
	g.inFlightSeq = 0
	g.inFlightTab = ""
	return nil, false
}

// Metrics returns a snapshot of current frame counters.
func (g *FrameGate) Metrics() FrameMetrics {
	g.mu.Lock()
	defer g.mu.Unlock()
	unacked := 0
	if g.inFlight {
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
