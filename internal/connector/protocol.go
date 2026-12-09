package connector

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

const (
	FrameMagic       byte   = 0xA7
	ProtocolVersion  int    = 1
	ControlStreamID  uint32 = 0
	FrameMaxPayload  uint64 = 4 << 20
	WSControlMaxLen  uint64 = 125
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
	Hostname        string `json:"hostname,omitempty"`
	OS              string `json:"os,omitempty"`
	Arch            string `json:"arch,omitempty"`
	Version         string `json:"version,omitempty"`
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
	if isValidBinaryPlist(raw) || isValidXMLPlist(raw) {
		return nil
	}
	return fmt.Errorf("%w: unrecognized plist payload", ErrInvalidPairRecord)
}

// isValidBinaryPlist 校验 Apple bplist00 头部、32 字节尾部索引表及顶层 dict 标记。
func isValidBinaryPlist(raw []byte) bool {
	if len(raw) < 40 || !bytes.HasPrefix(raw, []byte("bplist00")) {
		return false
	}
	trailer := raw[len(raw)-32:]
	offsetIntSize := int(trailer[6])
	objectRefSize := int(trailer[7])
	if !isPlistIntSize(offsetIntSize) || !isPlistIntSize(objectRefSize) {
		return false
	}
	numObjects := binary.BigEndian.Uint64(trailer[8:16])
	topObject := binary.BigEndian.Uint64(trailer[16:24])
	offsetTableOffset := binary.BigEndian.Uint64(trailer[24:32])
	bodyEnd := uint64(len(raw) - 32)
	if numObjects == 0 || numObjects > 1<<16 || topObject >= numObjects {
		return false
	}
	if offsetTableOffset < 8 || offsetTableOffset >= bodyEnd {
		return false
	}
	offsetTableSize := numObjects * uint64(offsetIntSize)
	if offsetTableSize/uint64(offsetIntSize) != numObjects || offsetTableOffset+offsetTableSize != bodyEnd {
		return false
	}
	topEntryPos := offsetTableOffset + topObject*uint64(offsetIntSize)
	topOffset := readBigEndianUint(raw[topEntryPos : topEntryPos+uint64(offsetIntSize)])
	if topOffset < 8 || topOffset >= offsetTableOffset {
		return false
	}
	// 顶层对象必须是非空 dict（高 4 位 0xD 且不为 0xD0）。
	return numObjects >= 3 && raw[topOffset]&0xF0 == 0xD0 && raw[topOffset] != 0xD0
}

func isPlistIntSize(n int) bool {
	return n == 1 || n == 2 || n == 4 || n == 8
}

func readBigEndianUint(b []byte) uint64 {
	var v uint64
	for _, c := range b {
		v = (v << 8) | uint64(c)
	}
	return v
}

// isValidXMLPlist 用标准库 encoding/xml 完整解析并验证根 <plist> 与非空 <dict> 键值配对。
func isValidXMLPlist(raw []byte) bool {
	if bytes.IndexByte(raw, 0) >= 0 {
		return false
	}
	dec := xml.NewDecoder(bytes.NewReader(raw))
	dec.Strict = true
	dec.Entity = map[string]string{}

	var stack []string
	seenPlist := false
	seenTopDict := false
	topDictKeys := 0
	expectValue := false
	inTopKey := false
	var currentKey strings.Builder

	for {
		tok, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return false
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name := t.Name.Local
			depth := len(stack)
			if depth == 0 {
				if name != "plist" || seenPlist {
					return false
				}
				seenPlist = true
			} else if depth == 1 {
				if name != "dict" || seenTopDict {
					return false
				}
				seenTopDict = true
			} else if depth == 2 && stack[1] == "dict" {
				if !expectValue {
					if name != "key" {
						return false
					}
					inTopKey = true
					currentKey.Reset()
				} else {
					if name == "key" {
						return false
					}
					expectValue = false
				}
			}
			stack = append(stack, name)
		case xml.CharData:
			if inTopKey {
				currentKey.Write(t)
			}
		case xml.EndElement:
			if len(stack) == 0 || stack[len(stack)-1] != t.Name.Local {
				return false
			}
			if inTopKey && len(stack) == 3 && t.Name.Local == "key" {
				inTopKey = false
				if strings.TrimSpace(currentKey.String()) == "" {
					return false
				}
				topDictKeys++
				expectValue = true
			}
			stack = stack[:len(stack)-1]
		}
	}
	return len(stack) == 0 && seenPlist && seenTopDict && topDictKeys > 0 && !expectValue
}
