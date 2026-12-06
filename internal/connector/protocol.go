package connector

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

const (
	FrameMagic       byte   = 0xA7
	ProtocolVersion  int    = 1
	ControlStreamID  uint32 = 0
	FrameMaxPayload  uint64 = 4 << 20
	MaxPairRecordLen int    = 256 << 10

	FrameClaim    byte = 0x01
	FrameMuxData  byte = 0x02
	FrameMuxOpen  byte = 0x03
	FrameMuxClose byte = 0x04
	FramePing     byte = 0x05
	FramePong     byte = 0x06
)

var (
	ErrInvalidFrame      = errors.New("invalid connector frame")
	ErrInvalidPairRecord = errors.New("invalid pairing record")
	udidPattern          = regexp.MustCompile(`^[A-Za-z0-9-]{1,128}$`)
)

type ClaimPayload struct {
	SessionID       string `json:"session_id"`
	ProtocolVersion int    `json:"protocol_version"`
}

type ClaimAckPayload struct {
	OK              bool   `json:"ok"`
	ProtocolVersion int    `json:"protocol_version"`
	Error           string `json:"error,omitempty"`
}

func EncodeAppFrame(frameType byte, payload []byte) []byte {
	out := make([]byte, 6+len(payload))
	out[0] = FrameMagic
	out[1] = frameType
	binary.BigEndian.PutUint32(out[2:6], uint32(len(payload)))
	copy(out[6:], payload)
	return out
}

func ParseAppFrame(payload []byte) (byte, []byte, error) {
	if len(payload) < 6 || payload[0] != FrameMagic {
		return 0, nil, ErrInvalidFrame
	}
	length := uint64(binary.BigEndian.Uint32(payload[2:6]))
	if length > FrameMaxPayload || length != uint64(len(payload)-6) {
		return 0, nil, ErrInvalidFrame
	}
	return payload[1], payload[6:], nil
}

func EncodeStreamBody(streamID uint32, data []byte) []byte {
	body := make([]byte, 4+len(data))
	binary.BigEndian.PutUint32(body[:4], streamID)
	copy(body[4:], data)
	return body
}

func SplitStreamBody(body []byte) (uint32, []byte, bool) {
	if len(body) < 4 {
		return 0, nil, false
	}
	return binary.BigEndian.Uint32(body[:4]), body[4:], true
}

func ValidatePairRecord(udid string, raw []byte) error {
	if !udidPattern.MatchString(udid) || strings.EqualFold(udid, "SystemConfiguration") {
		return fmt.Errorf("%w: disallowed udid", ErrInvalidPairRecord)
	}
	if len(raw) == 0 || len(raw) > MaxPairRecordLen {
		return fmt.Errorf("%w: invalid size %d", ErrInvalidPairRecord, len(raw))
	}
	if isValidPlistPayload(raw) {
		return nil
	}
	return fmt.Errorf("%w: unrecognized plist payload", ErrInvalidPairRecord)
}

func isValidPlistPayload(raw []byte) bool {
	if bytes.HasPrefix(raw, []byte("bplist00")) && len(raw) >= 16 {
		return true
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		return false
	}
	trimmed := bytes.TrimSpace(raw)
	if !bytes.HasPrefix(trimmed, []byte("<?xml")) &&
		!bytes.HasPrefix(trimmed, []byte("<!DOCTYPE plist")) &&
		!bytes.HasPrefix(trimmed, []byte("<plist")) {
		return false
	}
	hasRoot := bytes.Contains(trimmed, []byte("<plist")) && bytes.HasSuffix(trimmed, []byte("</plist>"))
	hasDict := bytes.Contains(trimmed, []byte("<dict>")) || bytes.Contains(trimmed, []byte("<dict/>"))
	return hasRoot && hasDict
}
