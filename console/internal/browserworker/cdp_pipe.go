package browserworker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"

	"mooncell/console/internal/browserproto"
)

// CDPEvent represents an asynchronous protocol event emitted by Chromium over fd 4.
type CDPEvent struct {
	SessionID string          `json:"sessionId,omitempty"`
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params,omitempty"`
}

// CDPError mirrors a Chromium CDP JSON-RPC error object.
type CDPError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    string `json:"data,omitempty"`
}

func (e *CDPError) Error() string {
	if e.Data != "" {
		return fmt.Sprintf("cdp error %d: %s (%s)", e.Code, e.Message, e.Data)
	}
	return fmt.Sprintf("cdp error %d: %s", e.Code, e.Message)
}

type cdpRequest struct {
	ID        int64  `json:"id"`
	SessionID string `json:"sessionId,omitempty"`
	Method    string `json:"method"`
	Params    any    `json:"params,omitempty"`
}

type cdpEnvelope struct {
	ID        int64           `json:"id,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *CDPError       `json:"error,omitempty"`
}

type cdpCallResult struct {
	result json.RawMessage
	err    error
}

// PipeCDPClient implements Chromium's --remote-debugging-pipe JSON protocol (§3.3):
//   - Commands are written as NUL-terminated JSON to Chromium's fd 3 (cmdWriter).
//   - Responses and events are read as NUL-terminated JSON from Chromium's fd 4 (evtReader).
//   - Handles split packets, coalesced packets, bounded message sizes up to MaxCDPPipeMessageBytes,
//     concurrent callers, request cancellation, and immediate EOF wakeup of all waiters.
type PipeCDPClient struct {
	cmdWriter io.WriteCloser
	evtReader io.ReadCloser
	maxBytes  int

	nextID atomic.Int64

	writeMu sync.Mutex

	mu      sync.Mutex
	pending map[int64]chan cdpCallResult
	closed  bool
	closeCh chan struct{}
	readErr error

	eventHandler func(CDPEvent)
}

// NewPipeCDPClient starts the background read loop over Chromium's private CDP pipe.
// eventHandler is invoked asynchronously or non-blockingly; callers MUST NOT block
// waiting for network writes inside eventHandler (§7.2).
func NewPipeCDPClient(cmdWriter io.WriteCloser, evtReader io.ReadCloser, maxBytes int, eventHandler func(CDPEvent)) *PipeCDPClient {
	if maxBytes <= 0 {
		maxBytes = browserproto.MaxCDPPipeMessageBytes
	}
	c := &PipeCDPClient{
		cmdWriter:    cmdWriter,
		evtReader:    evtReader,
		maxBytes:     maxBytes,
		pending:      make(map[int64]chan cdpCallResult),
		closeCh:      make(chan struct{}),
		eventHandler: eventHandler,
	}
	go c.readLoop()
	return c
}

// Call sends a CDP method invocation and waits for its response, ctx cancellation, or pipe EOF.
func (c *PipeCDPClient) Call(ctx context.Context, sessionID, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	req := cdpRequest{
		ID:        id,
		SessionID: sessionID,
		Method:    method,
		Params:    params,
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if len(payload)+1 > c.maxBytes {
		return nil, fmt.Errorf("cdp request %s size %d exceeds pipe limit %d", method, len(payload), c.maxBytes)
	}

	ch := make(chan cdpCallResult, 1)
	c.mu.Lock()
	if c.closed {
		err := c.closedErrLocked()
		c.mu.Unlock()
		return nil, err
	}
	c.pending[id] = ch
	c.mu.Unlock()

	cleanup := func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}

	// Write JSON + NUL delimiter atomically under writeMu.
	c.writeMu.Lock()
	_, werr := c.cmdWriter.Write(append(payload, 0))
	c.writeMu.Unlock()
	if werr != nil {
		cleanup()
		return nil, fmt.Errorf("cdp pipe write %s: %w", method, werr)
	}

	select {
	case res := <-ch:
		return res.result, res.err
	case <-ctx.Done():
		cleanup()
		return nil, ctx.Err()
	case <-c.closeCh:
		cleanup()
		c.mu.Lock()
		err := c.closedErrLocked()
		c.mu.Unlock()
		return nil, err
	}
}

// Send writes one CDP command without registering or waiting for its response.
// It is used only for high-frequency input dispatch whose result is not meaningful:
// modal JavaScript dialogs may legitimately delay input responses, and the multiplexed
// IPC control plane must not wait behind them. Writes still occur synchronously under
// the pipe-wide write mutex, preserving the caller's input ordering.
func (c *PipeCDPClient) Send(sessionID, method string, params any) error {
	payload, err := json.Marshal(cdpRequest{
		ID:        c.nextID.Add(1),
		SessionID: sessionID,
		Method:    method,
		Params:    params,
	})
	if err != nil {
		return err
	}
	if len(payload)+1 > c.maxBytes {
		return fmt.Errorf("cdp request %s size %d exceeds pipe limit %d", method, len(payload), c.maxBytes)
	}
	c.mu.Lock()
	if c.closed {
		err := c.closedErrLocked()
		c.mu.Unlock()
		return err
	}
	c.mu.Unlock()
	c.writeMu.Lock()
	_, werr := c.cmdWriter.Write(append(payload, 0))
	c.writeMu.Unlock()
	if werr != nil {
		return fmt.Errorf("cdp pipe write %s: %w", method, werr)
	}
	return nil
}

// CDPCommand is one method invocation in an ordered batch.
type CDPCommand struct {
	Method string
	Params any
}

// CallBatch writes a sequence of commands in the exact slice order, then waits for
// every response. This is required for targets paused by waitForDebuggerOnStart:
// Chromium may not answer setup commands until Runtime.runIfWaitingForDebugger has
// also been written, so awaiting each command sequentially can deadlock startup.
func (c *PipeCDPClient) CallBatch(ctx context.Context, sessionID string, commands []CDPCommand) ([]json.RawMessage, error) {
	if len(commands) == 0 {
		return nil, nil
	}
	type pendingCall struct {
		id int64
		ch chan cdpCallResult
	}
	pending := make([]pendingCall, 0, len(commands))
	payloads := make([][]byte, 0, len(commands))
	cleanup := func() {
		c.mu.Lock()
		for _, p := range pending {
			delete(c.pending, p.id)
		}
		c.mu.Unlock()
	}
	for _, cmd := range commands {
		if cmd.Method == "" {
			cleanup()
			return nil, errors.New("empty cdp method in batch")
		}
		id := c.nextID.Add(1)
		payload, err := json.Marshal(cdpRequest{ID: id, SessionID: sessionID, Method: cmd.Method, Params: cmd.Params})
		if err != nil {
			cleanup()
			return nil, err
		}
		if len(payload)+1 > c.maxBytes {
			cleanup()
			return nil, fmt.Errorf("cdp request %s size %d exceeds pipe limit %d", cmd.Method, len(payload), c.maxBytes)
		}
		ch := make(chan cdpCallResult, 1)
		c.mu.Lock()
		if c.closed {
			err := c.closedErrLocked()
			c.mu.Unlock()
			cleanup()
			return nil, err
		}
		c.pending[id] = ch
		c.mu.Unlock()
		pending = append(pending, pendingCall{id: id, ch: ch})
		payloads = append(payloads, payload)
	}

	c.writeMu.Lock()
	var writeErr error
	for i, payload := range payloads {
		if _, err := c.cmdWriter.Write(append(payload, 0)); err != nil {
			writeErr = fmt.Errorf("cdp pipe write %s: %w", commands[i].Method, err)
			break
		}
	}
	c.writeMu.Unlock()
	if writeErr != nil {
		cleanup()
		return nil, writeErr
	}

	results := make([]json.RawMessage, len(commands))
	var firstErr error
	for i, p := range pending {
		select {
		case res := <-p.ch:
			results[i] = res.result
			if res.err != nil && firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", commands[i].Method, res.err)
			}
		case <-ctx.Done():
			cleanup()
			return nil, ctx.Err()
		case <-c.closeCh:
			cleanup()
			c.mu.Lock()
			err := c.closedErrLocked()
			c.mu.Unlock()
			return nil, err
		}
	}
	return results, firstErr
}

// Done returns a channel closed when the CDP pipe reader exits.
func (c *PipeCDPClient) Done() <-chan struct{} {
	return c.closeCh
}

// Close closes both pipe ends and wakes all pending callers.
func (c *PipeCDPClient) Close() error {
	c.failAll(errors.New("cdp pipe closed"))
	var firstErr error
	if c.cmdWriter != nil {
		if err := c.cmdWriter.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if c.evtReader != nil {
		if err := c.evtReader.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (c *PipeCDPClient) readLoop() {
	reader := bufio.NewReaderSize(c.evtReader, 64<<10)
	var acc bytes.Buffer
	for {
		chunk, err := reader.ReadSlice(0)
		if err == bufio.ErrBufferFull {
			if acc.Len()+len(chunk) > c.maxBytes {
				c.failAll(fmt.Errorf("cdp pipe message exceeds limit %d bytes", c.maxBytes))
				return
			}
			acc.Write(chunk)
			continue
		}
		if err != nil {
			if errors.Is(err, io.EOF) && acc.Len() == 0 && len(chunk) == 0 {
				c.failAll(io.EOF)
				return
			}
			c.failAll(fmt.Errorf("cdp pipe read: %w", err))
			return
		}
		// Strip trailing NUL terminator.
		msg := chunk[:len(chunk)-1]
		if acc.Len() > 0 {
			if acc.Len()+len(msg) > c.maxBytes {
				c.failAll(fmt.Errorf("cdp pipe message exceeds limit %d bytes", c.maxBytes))
				return
			}
			acc.Write(msg)
			msg = acc.Bytes()
		} else if len(msg) > c.maxBytes {
			c.failAll(fmt.Errorf("cdp pipe message exceeds limit %d bytes", c.maxBytes))
			return
		}
		if len(msg) > 0 {
			if !c.dispatchRaw(msg) {
				return
			}
		}
		acc.Reset()
	}
}

func (c *PipeCDPClient) dispatchRaw(raw []byte) bool {
	var env cdpEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		// Malformed CDP JSON terminates the transport fail-closed and stops reading.
		c.failAll(fmt.Errorf("invalid cdp JSON: %w", err))
		if c.evtReader != nil {
			_ = c.evtReader.Close()
		}
		return false
	}
	if env.ID != 0 {
		c.mu.Lock()
		ch, ok := c.pending[env.ID]
		if ok {
			delete(c.pending, env.ID)
		}
		c.mu.Unlock()
		if ok {
			var callErr error
			if env.Error != nil {
				callErr = env.Error
			}
			ch <- cdpCallResult{result: env.Result, err: callErr}
		}
		return true
	}
	if env.Method != "" && c.eventHandler != nil {
		c.eventHandler(CDPEvent{
			SessionID: env.SessionID,
			Method:    env.Method,
			Params:    env.Params,
		})
	}
	return true
}

func (c *PipeCDPClient) failAll(err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.readErr = err
	pending := c.pending
	c.pending = nil
	close(c.closeCh)
	c.mu.Unlock()

	// Unblock any caller currently stuck in cmdWriter.Write after Chromium exits.
	if c.cmdWriter != nil {
		_ = c.cmdWriter.Close()
	}

	for _, ch := range pending {
		ch <- cdpCallResult{err: err}
	}
}

func (c *PipeCDPClient) closedErrLocked() error {
	if c.readErr != nil {
		return c.readErr
	}
	return errors.New("cdp pipe closed")
}
