package remotebrowser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"mooncell/console/internal/browserproto"
)

// SiteStatus matches one item in GET /api/remote-browser/status (§6).
type SiteStatus struct {
	SiteID         string                    `json:"siteId"`
	Connected      bool                      `json:"connected"`
	CheckedAt      int64                     `json:"checkedAt"`
	BrowserVersion string                    `json:"browserVersion"`
	Capabilities   browserproto.Capabilities `json:"capabilities"`
	Sessions       int                       `json:"sessions"`
	ErrorCode      string                    `json:"errorCode,omitempty"`
}

// WorkerClient abstracts Console <-> mooncell-browser Unix-socket IPC so unit tests
// can inject protocol doubles without a live Chromium runtime (§10.3).
type WorkerClient interface {
	// ProbeSite checks worker connectivity, SO_PEERCRED, protocol version, and policy digest.
	// Must NOT launch Chromium (§6 GET /status).
	ProbeSite(ctx context.Context, site *CompiledSite) SiteStatus

	// OpenSession asks the site's Worker to start an isolated Chromium session.
	OpenSession(ctx context.Context, site *CompiledSite, req browserproto.OpenSessionPayload) error

	// CloseSession asks the site's Worker to terminate the session and clean up its temp dir.
	CloseSession(ctx context.Context, site *CompiledSite, workerSessionID string) error

	// Close shuts down any pooled management connections.
	Close() error
}

// UnixWorkerClient is the default per-site Unix-socket client skeleton (§2.1 / §6.2).
// TODO(devin)[M0/M1]:
//   - Maintain persistent per-site management connection with automatic reconnect & lease renewal.
//   - Multiplex bidirectional control/event/frame streams between BrowserWorkspace WS and Worker.
//   - Never route one site's request to another site's Worker (§2.1).
type UnixWorkerClient struct {
	mu           sync.Mutex
	dialTimeout  time.Duration
	skipPeerCred bool // ONLY true in explicit non-Linux local tests
}

// NewUnixWorkerClient creates a UnixWorkerClient with conservative timeouts.
func NewUnixWorkerClient() *UnixWorkerClient {
	return &UnixWorkerClient{
		dialTimeout: 3 * time.Second,
	}
}

func (c *UnixWorkerClient) dialAndHandshake(ctx context.Context, site *CompiledSite) (*net.UnixConn, browserproto.HelloPayload, error) {
	if site == nil {
		return nil, browserproto.HelloPayload{}, errors.New("nil site")
	}
	expectedUID, err := LookupUID(site.Policy.WorkerUser)
	if err != nil {
		return nil, browserproto.HelloPayload{}, fmt.Errorf("%s: %w", browserproto.CodePeerCredMismatch, err)
	}
	dialer := net.Dialer{Timeout: c.dialTimeout}
	rawConn, err := dialer.DialContext(ctx, "unix", site.Policy.Socket)
	if err != nil {
		return nil, browserproto.HelloPayload{}, fmt.Errorf("%s: %w", browserproto.CodeRuntimeUnavailable, err)
	}
	uconn, ok := rawConn.(*net.UnixConn)
	if !ok {
		_ = rawConn.Close()
		return nil, browserproto.HelloPayload{}, errors.New("unexpected non-unix connection")
	}
	if !c.skipPeerCred {
		if err := VerifyPeerUID(uconn, expectedUID); err != nil {
			_ = uconn.Close()
			return nil, browserproto.HelloPayload{}, fmt.Errorf("%s: %w", browserproto.CodePeerCredMismatch, err)
		}
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = uconn.SetDeadline(dl)
	} else {
		_ = uconn.SetDeadline(time.Now().Add(5 * time.Second))
	}

	reqBody, err := json.Marshal(browserproto.IPCEnvelope{
		ProtocolVersion: browserproto.ProtocolVersion,
		Kind:            browserproto.IPCHello,
		SiteID:          site.Policy.ID,
		PolicyDigest:    site.PolicyDigest,
	})
	if err != nil {
		_ = uconn.Close()
		return nil, browserproto.HelloPayload{}, err
	}
	if err := browserproto.WriteLengthPrefixed(uconn, reqBody, browserproto.MaxIPCMessageBytes); err != nil {
		_ = uconn.Close()
		return nil, browserproto.HelloPayload{}, err
	}
	respBytes, err := browserproto.ReadLengthPrefixed(uconn, browserproto.MaxIPCMessageBytes)
	if err != nil {
		_ = uconn.Close()
		return nil, browserproto.HelloPayload{}, err
	}
	var env browserproto.IPCEnvelope
	if err := browserproto.DecodeStrictJSON(respBytes, &env); err != nil {
		_ = uconn.Close()
		return nil, browserproto.HelloPayload{}, fmt.Errorf("%s: %w", browserproto.CodeProtocolMismatch, err)
	}
	if env.Error != nil {
		_ = uconn.Close()
		return nil, browserproto.HelloPayload{}, fmt.Errorf("%s: %s", env.Error.Code, env.Error.Message)
	}
	var hello browserproto.HelloPayload
	if err := browserproto.DecodeStrictJSON(env.Payload, &hello); err != nil {
		_ = uconn.Close()
		return nil, browserproto.HelloPayload{}, fmt.Errorf("%s: %w", browserproto.CodeProtocolMismatch, err)
	}
	if hello.ProtocolVersion != browserproto.ProtocolVersion {
		_ = uconn.Close()
		return nil, browserproto.HelloPayload{}, fmt.Errorf("%s: worker version %d != %d",
			browserproto.CodeProtocolMismatch, hello.ProtocolVersion, browserproto.ProtocolVersion)
	}
	if hello.SiteID != site.Policy.ID || hello.PolicyDigest != site.PolicyDigest {
		_ = uconn.Close()
		return nil, browserproto.HelloPayload{}, fmt.Errorf("%s: worker site/policy mismatch", browserproto.CodePolicyMismatch)
	}
	_ = uconn.SetDeadline(time.Time{})
	return uconn, hello, nil
}

// ProbeSite connects briefly to verify worker identity, protocol version, and policy digest.
func (c *UnixWorkerClient) ProbeSite(ctx context.Context, site *CompiledSite) SiteStatus {
	st := SiteStatus{
		SiteID:       site.Policy.ID,
		Capabilities: site.Capabilities,
	}
	conn, hello, err := c.dialAndHandshake(ctx, site)
	if err != nil {
		st.ErrorCode = classifyWorkerError(err)
		return st
	}
	_ = conn.Close()
	st.Connected = true
	st.CheckedAt = hello.CheckedAtUnixMs
	st.BrowserVersion = hello.BrowserVersion
	st.Capabilities = hello.Capabilities
	st.Sessions = hello.ActiveSessions
	return st
}

// OpenSession sends an IPCOpen request over the site's Unix socket.
// TODO(devin)[M0/M1]: Replace one-shot dial with persistent per-site multiplexed session transport.
func (c *UnixWorkerClient) OpenSession(ctx context.Context, site *CompiledSite, req browserproto.OpenSessionPayload) error {
	conn, _, err := c.dialAndHandshake(ctx, site)
	if err != nil {
		return err
	}
	defer conn.Close()
	payload, err := json.Marshal(req)
	if err != nil {
		return err
	}
	envBytes, err := json.Marshal(browserproto.IPCEnvelope{
		ProtocolVersion: browserproto.ProtocolVersion,
		Kind:            browserproto.IPCOpen,
		SiteID:          site.Policy.ID,
		PolicyDigest:    site.PolicyDigest,
		WorkerSessionID: req.WorkerSessionID,
		Payload:         payload,
	})
	if err != nil {
		return err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	if err := browserproto.WriteLengthPrefixed(conn, envBytes, browserproto.MaxIPCMessageBytes); err != nil {
		return err
	}
	respBytes, err := browserproto.ReadLengthPrefixed(conn, browserproto.MaxIPCMessageBytes)
	if err != nil {
		return err
	}
	var resp browserproto.IPCEnvelope
	if err := browserproto.DecodeStrictJSON(respBytes, &resp); err != nil {
		return err
	}
	if resp.Error != nil {
		return fmt.Errorf("%s: %s", resp.Error.Code, resp.Error.Message)
	}
	return nil
}

// CloseSession sends an IPCClose request to the site's Worker.
func (c *UnixWorkerClient) CloseSession(ctx context.Context, site *CompiledSite, workerSessionID string) error {
	conn, _, err := c.dialAndHandshake(ctx, site)
	if err != nil {
		return err
	}
	defer conn.Close()
	envBytes, err := json.Marshal(browserproto.IPCEnvelope{
		ProtocolVersion: browserproto.ProtocolVersion,
		Kind:            browserproto.IPCClose,
		SiteID:          site.Policy.ID,
		PolicyDigest:    site.PolicyDigest,
		WorkerSessionID: workerSessionID,
	})
	if err != nil {
		return err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	if err := browserproto.WriteLengthPrefixed(conn, envBytes, browserproto.MaxIPCMessageBytes); err != nil {
		return err
	}
	_, _ = browserproto.ReadLengthPrefixed(conn, browserproto.MaxIPCMessageBytes)
	return nil
}

// Close releases resources held by UnixWorkerClient.
func (c *UnixWorkerClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return nil
}

func classifyWorkerError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	for _, code := range []string{
		browserproto.CodePeerCredMismatch,
		browserproto.CodeProtocolMismatch,
		browserproto.CodePolicyMismatch,
		browserproto.CodeRuntimeUnavailable,
	} {
		if len(msg) >= len(code) && msg[:len(code)] == code {
			return code
		}
	}
	return browserproto.CodeRuntimeUnavailable
}
