package browserproto

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// FrameHeader is encoded as UTF-8 JSON immediately after the 4-byte big-endian
// length prefix in every binary screencast message (§7.2).
type FrameHeader struct {
	TabID  string     `json:"tabId"`
	Epoch  uint64     `json:"epoch"`
	Seq    uint64     `json:"seq"`
	Codec  ImageCodec `json:"codec"`
	Width  int        `json:"width"`
	Height int        `json:"height"`
}

// Validate enforces protocol limits on frame metadata.
func (h FrameHeader) Validate() error {
	if h.TabID == "" || len(h.TabID) > 64 {
		return errors.New("invalid frame tabId")
	}
	if !h.Codec.Valid() {
		return fmt.Errorf("unsupported frame codec: %q", h.Codec)
	}
	if h.Width <= 0 || h.Width > 3840 || h.Height <= 0 || h.Height > 2160 {
		return fmt.Errorf("invalid frame dimensions: %dx%d", h.Width, h.Height)
	}
	return nil
}

// EncodeBinaryFrame encodes a screencast frame into the §7.2 wire layout:
//
//	[4-byte uint32 BE headerLen][UTF-8 JSON header][image bytes]
func EncodeBinaryFrame(header FrameHeader, payload []byte) ([]byte, error) {
	if err := header.Validate(); err != nil {
		return nil, err
	}
	if len(payload) == 0 {
		return nil, errors.New("empty frame payload")
	}
	if len(payload) > MaxFramePayloadBytes {
		return nil, fmt.Errorf("frame payload %d exceeds %d bytes", len(payload), MaxFramePayloadBytes)
	}
	hdrBytes, err := json.Marshal(header)
	if err != nil {
		return nil, err
	}
	if len(hdrBytes) > MaxFrameHeaderBytes {
		return nil, fmt.Errorf("frame header %d exceeds %d bytes", len(hdrBytes), MaxFrameHeaderBytes)
	}
	out := make([]byte, 4+len(hdrBytes)+len(payload))
	binary.BigEndian.PutUint32(out[:4], uint32(len(hdrBytes)))
	copy(out[4:4+len(hdrBytes)], hdrBytes)
	copy(out[4+len(hdrBytes):], payload)
	return out, nil
}

// DecodeBinaryFrame parses and validates a §7.2 binary screencast frame.
// The returned payload slice aliases raw; callers should copy if retaining.
func DecodeBinaryFrame(raw []byte) (FrameHeader, []byte, error) {
	if len(raw) < 5 {
		return FrameHeader{}, nil, errors.New("binary frame too short")
	}
	if len(raw) > MaxBinaryMessageBytes {
		return FrameHeader{}, nil, fmt.Errorf("binary frame %d exceeds limit %d", len(raw), MaxBinaryMessageBytes)
	}
	hdrLen := int(binary.BigEndian.Uint32(raw[:4]))
	if hdrLen <= 0 || hdrLen > MaxFrameHeaderBytes {
		return FrameHeader{}, nil, fmt.Errorf("invalid frame header length: %d", hdrLen)
	}
	if 4+hdrLen >= len(raw) {
		return FrameHeader{}, nil, errors.New("binary frame truncated or missing payload")
	}
	var hdr FrameHeader
	if err := DecodeStrictJSON(raw[4:4+hdrLen], &hdr); err != nil {
		return FrameHeader{}, nil, fmt.Errorf("invalid frame header JSON: %w", err)
	}
	if err := hdr.Validate(); err != nil {
		return FrameHeader{}, nil, err
	}
	payload := raw[4+hdrLen:]
	if len(payload) > MaxFramePayloadBytes {
		return FrameHeader{}, nil, fmt.Errorf("frame payload %d exceeds %d bytes", len(payload), MaxFramePayloadBytes)
	}
	return hdr, payload, nil
}

// WriteLengthPrefixed writes a length-prefixed packet (4-byte uint32 BE + body)
// used on the Console <-> Worker Unix domain socket.
func WriteLengthPrefixed(w io.Writer, body []byte, maxBytes int) error {
	if len(body) == 0 || len(body) > maxBytes {
		return fmt.Errorf("ipc packet size %d out of range (0, %d]", len(body), maxBytes)
	}
	var prefix [4]byte
	binary.BigEndian.PutUint32(prefix[:], uint32(len(body)))
	if _, err := w.Write(prefix[:]); err != nil {
		return err
	}
	_, err := w.Write(body)
	return err
}

// ReadLengthPrefixed reads a bounded length-prefixed packet from a Unix socket.
func ReadLengthPrefixed(r io.Reader, maxBytes int) ([]byte, error) {
	var prefix [4]byte
	if _, err := io.ReadFull(r, prefix[:]); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint32(prefix[:]))
	if n <= 0 || n > maxBytes {
		return nil, fmt.Errorf("ipc packet size %d out of range (0, %d]", n, maxBytes)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}
