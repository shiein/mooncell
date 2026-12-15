// Package browserproto defines the shared wire contracts between Mooncell
// Console, the optional mooncell-browser worker, and the BrowserWorkspace UI.
//
// Security invariant: raw CDP messages, arbitrary JavaScript snippets, raw
// Chromium flags, and host filesystem paths are NEVER part of this protocol.
package browserproto

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
)

const (
	// ProtocolVersion is negotiated on every Console <-> Worker connection.
	// Mismatches MUST reject new sessions fail-closed.
	ProtocolVersion = 1

	// WSSubprotocol is negotiated on GET /api/remote-browser/sessions/{id}/stream.
	WSSubprotocol = "mooncell.browser.v1"

	// MaxControlMessageBytes caps browser <-> Console JSON control messages (§7.2).
	MaxControlMessageBytes = 64 << 10 // 64 KiB

	// MaxFrameHeaderBytes caps the JSON header prefix in binary screen frames (§7.2).
	MaxFrameHeaderBytes = 4 << 10 // 4 KiB

	// MaxFramePayloadBytes caps decoded JPEG/PNG image bytes per frame (§7.2).
	MaxFramePayloadBytes = 8 << 20 // 8 MiB

	// MaxBinaryMessageBytes is the total cap for a binary WS frame (4 + header + payload).
	MaxBinaryMessageBytes = 4 + MaxFrameHeaderBytes + MaxFramePayloadBytes

	// MaxIPCMessageBytes caps a single Unix-socket IPC envelope between Console and Worker.
	// Must accommodate a full 8 MiB image frame plus metadata.
	MaxIPCMessageBytes = 12 << 20 // 12 MiB

	// MaxCDPPipeMessageBytes caps a single NUL-delimited CDP message over fd 3/4.
	// Must accommodate Base64-encoded Page.screencastFrame (~4/3 of 8 MiB) plus metadata (§3.3).
	MaxCDPPipeMessageBytes = 16 << 20 // 16 MiB

	// DefaultClipboardMaxBytes is the initial plain-text clipboard transfer cap (§8).
	DefaultClipboardMaxBytes = 16 << 10 // 16 KiB

	// DefaultMaxFileMiB is the default single-file upload/download cap (§5.1 / §8).
	DefaultMaxFileMiB = 20

	// DefaultSessionScratchMiB caps per-session upload/download staging disk usage (§8).
	DefaultSessionScratchMiB = 64
)

// Error codes shared across HTTP JSON responses ({code, message, retryable}),
// WebSocket error events, and Worker IPC failures (§6.2).
const (
	CodeUnauthorized       = "UNAUTHORIZED"
	CodeForbidden          = "FORBIDDEN"
	CodeOriginDenied       = "ORIGIN_DENIED"
	CodeHTTPSRequired      = "HTTPS_REQUIRED"
	CodeSiteNotFound       = "SITE_NOT_FOUND"
	CodeSiteUnavailable    = "SITE_UNAVAILABLE"
	CodePolicyMismatch     = "POLICY_MISMATCH"
	CodeSessionNotFound    = "SESSION_NOT_FOUND"
	CodeSessionConflict    = "SESSION_CONFLICT"
	CodeControllerConflict = "CONTROLLER_CONFLICT"
	CodeUpdating           = "CONSOLE_UPDATING"
	CodeQuotaExceeded      = "QUOTA_EXCEEDED"
	CodeFileTooLarge       = "FILE_TOO_LARGE"
	CodeRuntimeUnavailable = "RUNTIME_UNAVAILABLE"
	CodePeerCredMismatch   = "PEER_CRED_MISMATCH"
	CodeProtocolMismatch   = "PROTOCOL_MISMATCH"
	CodeNavigationDenied   = "NAVIGATION_DENIED"
	CodeCapabilityDisabled = "CAPABILITY_DISABLED"
	CodeClipboardDenied    = "CLIPBOARD_DENIED"
	CodeChooserInvalid     = "CHOOSER_INVALID"
	CodeTransferInvalid    = "TRANSFER_INVALID"
	CodeTransferCancelled  = "TRANSFER_CANCELLED"
	CodeStaleEpoch         = "STALE_EPOCH"
	CodeInvalidRequest     = "INVALID_REQUEST"
	CodeInternalError      = "INTERNAL_ERROR"
)

// ImageCodec identifies supported screencast encodings (§7.2).
type ImageCodec string

const (
	CodecJPEG ImageCodec = "jpeg"
	CodecPNG  ImageCodec = "png"
)

// Valid reports whether c is an allowed frame codec.
func (c ImageCodec) Valid() bool {
	return c == CodecJPEG || c == CodecPNG
}

// Viewport describes the CSS viewport dimensions and zoom/scale requested by the workspace.
type Viewport struct {
	Width             int     `json:"width"`
	Height            int     `json:"height"`
	DeviceScaleFactor float64 `json:"deviceScaleFactor,omitempty"`
}

// Validate checks sane bounds for a remote browser viewport.
func (v Viewport) Validate() error {
	if v.Width < 320 || v.Width > 3840 {
		return fmt.Errorf("viewport width %d out of range [320, 3840]", v.Width)
	}
	if v.Height < 240 || v.Height > 2160 {
		return fmt.Errorf("viewport height %d out of range [240, 2160]", v.Height)
	}
	if math.IsNaN(v.DeviceScaleFactor) || math.IsInf(v.DeviceScaleFactor, 0) {
		return fmt.Errorf("deviceScaleFactor %v is not finite", v.DeviceScaleFactor)
	}
	if v.DeviceScaleFactor != 0 && (v.DeviceScaleFactor < 0.5 || v.DeviceScaleFactor > 3.0) {
		return fmt.Errorf("deviceScaleFactor %v out of range [0.5, 3.0]", v.DeviceScaleFactor)
	}
	return nil
}

// Capabilities declares per-site feature toggles visible to the workspace and worker.
type Capabilities struct {
	AllowUpload    bool `json:"allowUpload"`
	AllowDownload  bool `json:"allowDownload"`
	AllowClipboard bool `json:"allowClipboard"`
	MaxFileMiB     int  `json:"maxFileMiB"`
}

// ErrorPayload is the unified HTTP and WS error payload (§6.2).
type ErrorPayload struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

// DecodeStrictJSON decodes a single JSON object rejecting null, unknown fields, and trailing data.
func DecodeStrictJSON(data []byte, dst any) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return errors.New("empty or null JSON payload")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	// Ensure no trailing garbage after the first JSON value.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON data")
		}
		return err
	}
	return nil
}
