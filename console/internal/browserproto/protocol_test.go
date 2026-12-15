package browserproto

import (
	"bytes"
	"math"
	"strings"
	"testing"
)

func TestBinaryFrameRoundTrip(t *testing.T) {
	hdr := FrameHeader{
		TabID:  "t1",
		Epoch:  3,
		Seq:    104,
		Codec:  CodecJPEG,
		Width:  1366,
		Height: 768,
	}
	img := []byte{0xff, 0xd8, 0xff, 0xe0, 0x01, 0x02, 0x03}
	encoded, err := EncodeBinaryFrame(hdr, img)
	if err != nil {
		t.Fatalf("EncodeBinaryFrame: %v", err)
	}
	gotHdr, gotPayload, err := DecodeBinaryFrame(encoded)
	if err != nil {
		t.Fatalf("DecodeBinaryFrame: %v", err)
	}
	if gotHdr != hdr {
		t.Fatalf("header mismatch: got %+v want %+v", gotHdr, hdr)
	}
	if !bytes.Equal(gotPayload, img) {
		t.Fatalf("payload mismatch: got %x want %x", gotPayload, img)
	}
}

func TestBinaryFrameRejectsInvalidInputs(t *testing.T) {
	validHdr := FrameHeader{TabID: "t1", Epoch: 1, Seq: 1, Codec: CodecPNG, Width: 800, Height: 600}

	if _, err := EncodeBinaryFrame(validHdr, nil); err == nil {
		t.Fatal("expected error for empty payload")
	}
	badCodec := validHdr
	badCodec.Codec = "webp"
	if _, err := EncodeBinaryFrame(badCodec, []byte{1}); err == nil {
		t.Fatal("expected error for unsupported codec")
	}
	badDims := validHdr
	badDims.Width = 0
	if _, err := EncodeBinaryFrame(badDims, []byte{1}); err == nil {
		t.Fatal("expected error for zero width")
	}
	oversized := make([]byte, MaxFramePayloadBytes+1)
	if _, err := EncodeBinaryFrame(validHdr, oversized); err == nil {
		t.Fatal("expected error for oversized payload")
	}
	if _, _, err := DecodeBinaryFrame([]byte{0, 0, 0, 2, '{'}); err == nil {
		t.Fatal("expected error for truncated binary frame")
	}
}

func TestDecodeStrictJSONRejectsUnknownFieldsAndTrailingData(t *testing.T) {
	var msg ClientMessage
	if err := DecodeStrictJSON([]byte(`{"type":"pointer","tabId":"t1","epoch":3,"seq":51,"action":"down","button":0,"x":420,"y":186}`), &msg); err != nil {
		t.Fatalf("valid message failed: %v", err)
	}
	if msg.Type != MsgPointer || msg.TabID != "t1" || msg.Epoch != 3 || msg.Seq != 51 {
		t.Fatalf("unexpected decoded message: %+v", msg)
	}

	var bad ClientMessage
	if err := DecodeStrictJSON([]byte(`{"type":"pointer","rawCdp":"Page.navigate"}`), &bad); err == nil {
		t.Fatal("expected unknown field to be rejected")
	}
	if err := DecodeStrictJSON([]byte(`{"type":"ping"}{"type":"ping"}`), &bad); err == nil {
		t.Fatal("expected trailing JSON data to be rejected")
	}
	if err := DecodeStrictJSON([]byte(`null`), &bad); err == nil {
		t.Fatal("expected null JSON payload to be rejected")
	}
	if err := (Viewport{Width: 800, Height: 600, DeviceScaleFactor: math.NaN()}).Validate(); err == nil {
		t.Fatal("expected NaN deviceScaleFactor to be rejected")
	}
	if err := (Viewport{Width: 800, Height: 600, DeviceScaleFactor: math.Inf(1)}).Validate(); err == nil {
		t.Fatal("expected Inf deviceScaleFactor to be rejected")
	}
}

func TestLengthPrefixedIPCRoundTripAndLimit(t *testing.T) {
	var buf bytes.Buffer
	want := []byte(`{"protocolVersion":1,"kind":"hello"}`)
	if err := WriteLengthPrefixed(&buf, want, MaxIPCMessageBytes); err != nil {
		t.Fatalf("WriteLengthPrefixed: %v", err)
	}
	got, err := ReadLengthPrefixed(&buf, MaxIPCMessageBytes)
	if err != nil {
		t.Fatalf("ReadLengthPrefixed: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("got %q want %q", got, want)
	}

	if err := WriteLengthPrefixed(&buf, []byte(strings.Repeat("a", 32)), 16); err == nil {
		t.Fatal("expected write limit error")
	}
}
