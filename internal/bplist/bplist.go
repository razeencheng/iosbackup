// Package bplist provides a clean-room, stdlib-only, bounded random-access decoder for
// Apple binary property lists (bplist00) and lazy NSKeyedArchiver MBFile archives.
//
// It operates directly on io.ReaderAt so large binary plists (such as Manifest.plist
// containing tens of megabytes of embedded application placeholder icons) can be read
// selectively without loading the entire file into memory, while strictly enforcing
// cumulative budgets against DAG reference bombs.
package bplist

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	bplistMagic   = "bplist00"
	headerSize    = 8
	trailerSize   = 32
	minFileSize   = headerSize + trailerSize
	appleEpochSec = 978307200 // 2001-01-01T00:00:00Z as Unix seconds
	maxAbsDateSec = 1e12      // Bounds float64 seconds to avoid int64 overflow in time.Unix

	// Chunk size (in UTF-16 code units) for streaming UTF-16BE decoding so budgets
	// are charged incrementally before allocating full UTF-8 output.
	utf16ChunkUnits = 2048

	// Overhead estimates charged against MaxAllocBytes for container structures so
	// empty/small container DAG bombs cannot exhaust memory either.
	allocPerNodeOverhead   = 32
	allocPerSliceElemBytes = 16
	allocPerMapEntryBytes  = 48
)

// UID represents a bplist00 CF$UID object (marker 0x8x), which indexes into an
// NSKeyedArchiver $objects array. It is intentionally a distinct type from int64/uint64
// and strictly separate from internal bplist00 object-table indices (objIndex).
type UID uint64

// objIndex is an internal index into a bplist00 document's offset table (0..numObjects-1).
// It is never interchangeable with NSKeyedArchiver UID values.
type objIndex uint64

// Limits bounds every dimension of bplist00 and NSKeyedArchiver decoding to protect
// against OOM and CPU exhaustion from malformed inputs or exponential DAG reference bombs.
// Zero-valued fields are populated from DefaultLimits().
type Limits struct {
	MaxObjects         int
	MaxDepth           int
	MaxVisitedNodes    int
	MaxRefEdges        int
	MaxBlobBytes       int64
	MaxStringBytes     int64
	MaxAllocBytes      int64
	AllowDuplicateKeys bool
}

// DecodeStats reports cumulative resource usage charged during a decode operation.
type DecodeStats struct {
	VisitedNodes int
	RefEdges     int
	BlobBytes    int64
	StringBytes  int64
	AllocBytes   int64
}

// DefaultLimits returns conservative general-purpose limits suitable for metadata plists.
func DefaultLimits() Limits {
	return Limits{
		MaxObjects:      250_000,
		MaxDepth:        32,
		MaxVisitedNodes: 250_000,
		MaxRefEdges:     500_000,
		MaxBlobBytes:    64 << 20,
		MaxStringBytes:  64 << 20,
		MaxAllocBytes:   64 << 20,
	}
}

// DefaultMBFileLimits returns tighter bounds appropriate for individual Manifest.db Files.file blobs.
func DefaultMBFileLimits() Limits {
	return Limits{
		MaxObjects:      4096,
		MaxDepth:        16,
		MaxVisitedNodes: 4096,
		MaxRefEdges:     8192,
		MaxBlobBytes:    1 << 20,
		MaxStringBytes:  1 << 20,
		MaxAllocBytes:   2 << 20,
	}
}

func (l Limits) normalized() Limits {
	return l.normalizedWith(DefaultLimits())
}

func (l Limits) normalizedWith(def Limits) Limits {
	if l.MaxObjects <= 0 {
		l.MaxObjects = def.MaxObjects
	}
	if l.MaxDepth <= 0 {
		l.MaxDepth = def.MaxDepth
	}
	if l.MaxVisitedNodes <= 0 {
		l.MaxVisitedNodes = def.MaxVisitedNodes
	}
	if l.MaxRefEdges <= 0 {
		l.MaxRefEdges = def.MaxRefEdges
	}
	if l.MaxBlobBytes <= 0 {
		l.MaxBlobBytes = def.MaxBlobBytes
	}
	if l.MaxStringBytes <= 0 {
		l.MaxStringBytes = def.MaxStringBytes
	}
	if l.MaxAllocBytes <= 0 {
		l.MaxAllocBytes = def.MaxAllocBytes
	}
	return l
}

// Document represents a validated, random-access bplist00 stream backed by an io.ReaderAt.
type Document struct {
	r                 io.ReaderAt
	size              int64
	offsetIntSize     uint8
	objectRefSize     uint8
	numObjects        uint64
	topObject         objIndex
	offsetTableOffset uint64
	limits            Limits
}

// Open validates the bplist00 header and 32-byte trailer from r without reading the
// object payload or loading the entire offset table into memory.
// Underlying non-EOF I/O errors from r are returned unwrapped so callers can distinguish
// storage read failures from malformed plist structure.
func Open(r io.ReaderAt, size int64, lim Limits) (*Document, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: nil reader", ErrInvalidPlist)
	}
	if size < minFileSize {
		return nil, fmt.Errorf("%w: file too short (%d bytes)", ErrInvalidPlist, size)
	}
	lim = lim.normalized()

	var magic [headerSize]byte
	if err := readExactAt(r, magic[:], 0); err != nil {
		return nil, err
	}
	if string(magic[:]) != bplistMagic {
		return nil, fmt.Errorf("%w: unsupported magic", ErrInvalidPlist)
	}

	var trailer [trailerSize]byte
	if err := readExactAt(r, trailer[:], size-trailerSize); err != nil {
		return nil, err
	}

	offsetIntSize := trailer[6]
	objectRefSize := trailer[7]
	if !validWidth(offsetIntSize) || !validWidth(objectRefSize) {
		return nil, fmt.Errorf("%w: invalid trailer widths offset=%d ref=%d", ErrInvalidPlist, offsetIntSize, objectRefSize)
	}

	numObjects := binary.BigEndian.Uint64(trailer[8:16])
	topObject := binary.BigEndian.Uint64(trailer[16:24])
	offsetTableOffset := binary.BigEndian.Uint64(trailer[24:32])

	if numObjects == 0 {
		return nil, fmt.Errorf("%w: zero objects", ErrInvalidPlist)
	}
	if numObjects > uint64(lim.MaxObjects) {
		return nil, fmt.Errorf("%w: object count %d > %d", ErrLimitExceeded, numObjects, lim.MaxObjects)
	}
	if topObject >= numObjects {
		return nil, fmt.Errorf("%w: top object index %d >= %d", ErrInvalidPlist, topObject, numObjects)
	}

	trailerStart := uint64(size - trailerSize)
	if offsetTableOffset < headerSize || offsetTableOffset > trailerStart {
		return nil, fmt.Errorf("%w: invalid offset table offset %d", ErrInvalidPlist, offsetTableOffset)
	}
	availTableBytes := trailerStart - offsetTableOffset
	if numObjects > availTableBytes/uint64(offsetIntSize) {
		return nil, fmt.Errorf("%w: offset table overflows file", ErrInvalidPlist)
	}
	tableBytes := numObjects * uint64(offsetIntSize)
	if offsetTableOffset+tableBytes != trailerStart {
		return nil, fmt.Errorf("%w: offset table does not end at trailer", ErrInvalidPlist)
	}

	return &Document{
		r:                 r,
		size:              size,
		offsetIntSize:     offsetIntSize,
		objectRefSize:     objectRefSize,
		numObjects:        numObjects,
		topObject:         objIndex(topObject),
		offsetTableOffset: offsetTableOffset,
		limits:            lim,
	}, nil
}

// OpenBytes opens a bplist00 document stored in an in-memory byte slice.
func OpenBytes(data []byte, lim Limits) (*Document, error) {
	return Open(bytes.NewReader(data), int64(len(data)), lim)
}

// NumObjects returns the total number of objects declared in the bplist00 trailer.
func (d *Document) NumObjects() uint64 { return d.numObjects }

// validWidth accepts any big-endian integer width from 1 through 8 bytes (including 3-byte
// offset table entries emitted by Apple Foundation / plutil and Python plistlib for files
// between 64 KiB and 16 MiB).
func validWidth(w uint8) bool {
	return w >= 1 && w <= 8
}

// decodeState tracks cumulative resource usage and active recursion path across a decode operation.
type decodeState struct {
	limits       Limits
	visitedNodes int
	refEdges     int
	blobBytes    int64
	stringBytes  int64
	allocBytes   int64
	visiting     map[objIndex]bool
	chunkBuf     []byte // Lazily allocated, reused across ASCII and UTF-16BE reads within one decode
}

func newDecodeState(lim Limits) *decodeState {
	return &decodeState{
		limits:   lim,
		visiting: make(map[objIndex]bool, 16),
	}
}

func (s *decodeState) getChunkBuf(need int) ([]byte, error) {
	if need > utf16ChunkUnits*2 {
		need = utf16ChunkUnits * 2
	}
	if len(s.chunkBuf) < need {
		newCap := len(s.chunkBuf) * 2
		if newCap < 256 {
			newCap = 256
		}
		if newCap < need {
			newCap = need
		}
		if newCap > utf16ChunkUnits*2 {
			newCap = utf16ChunkUnits * 2
		}
		if rem := s.limits.MaxAllocBytes - s.allocBytes; rem > 0 && int64(newCap) > rem && int64(need) <= rem {
			newCap = int(rem)
		}
		if err := s.chargeAlloc(uint64(newCap)); err != nil {
			return nil, err
		}
		s.chunkBuf = make([]byte, newCap)
	}
	return s.chunkBuf[:need], nil
}

func (s *decodeState) stats() DecodeStats {
	return DecodeStats{
		VisitedNodes: s.visitedNodes,
		RefEdges:     s.refEdges,
		BlobBytes:    s.blobBytes,
		StringBytes:  s.stringBytes,
		AllocBytes:   s.allocBytes,
	}
}

func (s *decodeState) visitNode(ctx context.Context) error {
	if err := s.visitSkippedNode(ctx); err != nil {
		return err
	}
	return s.chargeAlloc(allocPerNodeOverhead)
}

// visitSkippedNode enforces cancellation and MaxVisitedNodes for structural validation
// of skipped subtrees without charging materialized-node heap overhead against MaxAllocBytes.
func (s *decodeState) visitSkippedNode(ctx context.Context) error {
	if s.visitedNodes&0xff == 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if s.visitedNodes >= s.limits.MaxVisitedNodes {
		return fmt.Errorf("%w: visited nodes exceeded %d", ErrLimitExceeded, s.limits.MaxVisitedNodes)
	}
	s.visitedNodes++
	return nil
}

func (s *decodeState) chargeEdges(n uint64) error {
	if n > uint64(s.limits.MaxRefEdges-s.refEdges) {
		return fmt.Errorf("%w: reference edges exceeded %d", ErrLimitExceeded, s.limits.MaxRefEdges)
	}
	s.refEdges += int(n)
	return nil
}

func (s *decodeState) chargeAlloc(n uint64) error {
	if n > uint64(s.limits.MaxAllocBytes-s.allocBytes) {
		return fmt.Errorf("%w: allocated bytes exceeded %d", ErrSizeLimitExceeded, s.limits.MaxAllocBytes)
	}
	s.allocBytes += int64(n)
	return nil
}

func (s *decodeState) chargeBlob(n uint64) error {
	if n > uint64(s.limits.MaxBlobBytes-s.blobBytes) {
		return fmt.Errorf("%w: blob bytes exceeded %d", ErrSizeLimitExceeded, s.limits.MaxBlobBytes)
	}
	if err := s.chargeAlloc(n); err != nil {
		return err
	}
	s.blobBytes += int64(n)
	return nil
}

func (s *decodeState) chargeStringBytesOnly(n uint64) error {
	if n > uint64(s.limits.MaxStringBytes-s.stringBytes) {
		return fmt.Errorf("%w: string bytes exceeded %d", ErrSizeLimitExceeded, s.limits.MaxStringBytes)
	}
	s.stringBytes += int64(n)
	return nil
}

func (s *decodeState) chargeString(n uint64) error {
	if n > uint64(s.limits.MaxStringBytes-s.stringBytes) {
		return fmt.Errorf("%w: string bytes exceeded %d", ErrSizeLimitExceeded, s.limits.MaxStringBytes)
	}
	if err := s.chargeAlloc(n); err != nil {
		return err
	}
	s.stringBytes += int64(n)
	return nil
}

// DecodeRoot decodes the entire root object graph of the bplist00 document into Go values:
//   - dict   -> map[string]any
//   - array  -> []any
//   - set    -> []any
//   - string -> string
//   - data   -> []byte
//   - bool   -> bool
//   - int    -> int64 (or uint64 for 0x14 values in (MaxInt64, MaxUint64])
//   - real   -> float64
//   - date   -> time.Time (UTC)
//   - uid    -> UID
//   - null   -> nil
func (d *Document) DecodeRoot(ctx context.Context) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	state := newDecodeState(d.limits)
	val, err := d.decodeObject(ctx, state, d.topObject, 1)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return val, nil
}

// DecodeRootDict decodes a root dictionary while optionally skipping materialization of
// top-level keys listed in skipKeys (for example, skipping giant embedded "Applications"
// icon dictionaries in binary Manifest.plist).
//
// Even for skipped keys, the root dictionary structure, all root key strings, duplicate-key
// uniqueness, active-path cycle rejection, and the skipped value's object header are validated.
func (d *Document) DecodeRootDict(ctx context.Context, skipKeys map[string]struct{}) (map[string]any, error) {
	dict, _, err := d.DecodeRootDictWithStats(ctx, skipKeys)
	return dict, err
}

// DecodeRootDictWithStats behaves identically to DecodeRootDict and also returns cumulative
// DecodeStats so callers performing post-processing can account against the same budget.
func (d *Document) DecodeRootDictWithStats(ctx context.Context, skipKeys map[string]struct{}) (map[string]any, DecodeStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, DecodeStats{}, err
	}
	state := newDecodeState(d.limits)
	dict, err := d.decodeDictObject(ctx, state, d.topObject, 1, skipKeys)
	if err != nil {
		return nil, state.stats(), err
	}
	if err := ctx.Err(); err != nil {
		return nil, state.stats(), err
	}
	return dict, state.stats(), nil
}

func (d *Document) readObjectOffset(idx objIndex) (uint64, error) {
	if uint64(idx) >= d.numObjects {
		return 0, fmt.Errorf("%w: object index %d >= %d", ErrInvalidPlist, idx, d.numObjects)
	}
	entryPos := d.offsetTableOffset + uint64(idx)*uint64(d.offsetIntSize)
	if entryPos > uint64(math.MaxInt64)-uint64(d.offsetIntSize) {
		return 0, fmt.Errorf("%w: offset table position overflow", ErrInvalidPlist)
	}
	var raw [8]byte
	if err := readExactAt(d.r, raw[:d.offsetIntSize], int64(entryPos)); err != nil {
		return 0, err
	}
	off := decodeBigEndianUint(raw[:d.offsetIntSize])
	if off < headerSize || off >= d.offsetTableOffset {
		return 0, fmt.Errorf("%w: object %d offset %d out of object region [%d,%d)", ErrInvalidPlist, idx, off, headerSize, d.offsetTableOffset)
	}
	return off, nil
}

func (d *Document) readMarkerAndLength(off uint64) (marker byte, length uint64, payloadOff uint64, err error) {
	if off < headerSize || off >= d.offsetTableOffset {
		return 0, 0, 0, fmt.Errorf("%w: marker offset out of range", ErrInvalidPlist)
	}
	var m [1]byte
	if err := readExactAt(d.r, m[:], int64(off)); err != nil {
		return 0, 0, 0, err
	}
	marker = m[0]
	hi := marker >> 4
	lo := marker & 0x0f

	switch hi {
	case 0x4, 0x5, 0x6, 0xa, 0xc, 0xd:
		if lo < 0x0f {
			return marker, uint64(lo), off + 1, nil
		}
		lenVal, nextOff, err := d.readLengthInt(off + 1)
		if err != nil {
			return 0, 0, 0, err
		}
		return marker, lenVal, nextOff, nil
	default:
		return marker, uint64(lo), off + 1, nil
	}
}

func (d *Document) readLengthInt(off uint64) (uint64, uint64, error) {
	if off >= d.offsetTableOffset {
		return 0, 0, fmt.Errorf("%w: truncated extended length marker", ErrInvalidPlist)
	}
	var m [1]byte
	if err := readExactAt(d.r, m[:], int64(off)); err != nil {
		return 0, 0, err
	}
	if m[0]>>4 != 0x1 {
		return 0, 0, fmt.Errorf("%w: extended length marker 0x%02x is not integer", ErrInvalidPlist, m[0])
	}
	exp := m[0] & 0x0f
	if exp > 4 {
		return 0, 0, fmt.Errorf("%w: unsupported extended length width exponent %d", ErrInvalidPlist, exp)
	}
	nBytes := uint64(1) << exp
	if nBytes > d.offsetTableOffset-(off+1) {
		return 0, 0, fmt.Errorf("%w: truncated extended length integer", ErrInvalidPlist)
	}
	var raw [16]byte
	if err := readExactAt(d.r, raw[:nBytes], int64(off+1)); err != nil {
		return 0, 0, err
	}
	nextOff := off + 1 + nBytes
	switch exp {
	case 0, 1, 2:
		return decodeBigEndianUint(raw[:nBytes]), nextOff, nil
	case 3:
		// 0x13 is signed int64 in bplist00; negative lengths are invalid.
		v := int64(binary.BigEndian.Uint64(raw[:8]))
		if v < 0 {
			return 0, 0, fmt.Errorf("%w: negative extended length %d", ErrInvalidPlist, v)
		}
		return uint64(v), nextOff, nil
	case 4:
		hi := binary.BigEndian.Uint64(raw[:8])
		lo := binary.BigEndian.Uint64(raw[8:16])
		if hi != 0 || lo > math.MaxInt64 {
			return 0, 0, fmt.Errorf("%w: extended length 128-bit overflow", ErrIntegerOverflow)
		}
		return lo, nextOff, nil
	default:
		return 0, 0, ErrInvalidPlist
	}
}

func (d *Document) readRefAt(pos uint64) (objIndex, error) {
	if uint64(d.objectRefSize) > d.offsetTableOffset-pos {
		return 0, fmt.Errorf("%w: truncated object reference", ErrInvalidPlist)
	}
	var raw [8]byte
	if err := readExactAt(d.r, raw[:d.objectRefSize], int64(pos)); err != nil {
		return 0, err
	}
	ref := decodeBigEndianUint(raw[:d.objectRefSize])
	if ref >= d.numObjects {
		return 0, fmt.Errorf("%w: object ref %d >= %d", ErrInvalidPlist, ref, d.numObjects)
	}
	return objIndex(ref), nil
}

// validateSkippedSubtree walks container references inside a skipped top-level value
// (such as binary Manifest.plist's Applications or Containers dictionaries) to enforce cycle
// detection, reference bounds, depth/node/edge budgets, and dictionary key marker/length
// validity WITHOUT reading or allocating scalar payloads or validating duplicate keys inside
// skipped subtrees.
func (d *Document) validateSkippedSubtree(ctx context.Context, state *decodeState, idx objIndex, depth int) error {
	if depth > state.limits.MaxDepth {
		return fmt.Errorf("%w: depth %d > %d", ErrDepthLimitExceeded, depth, state.limits.MaxDepth)
	}
	if err := state.visitSkippedNode(ctx); err != nil {
		return err
	}
	if state.visiting[idx] {
		return fmt.Errorf("%w: bplist object %d", ErrCycleDetected, idx)
	}
	state.visiting[idx] = true
	defer delete(state.visiting, idx)

	off, err := d.readObjectOffset(idx)
	if err != nil {
		return err
	}
	marker, length, payloadOff, err := d.readMarkerAndLength(off)
	if err != nil {
		return err
	}
	avail := d.offsetTableOffset - payloadOff
	switch marker >> 4 {
	case 0x0:
		if marker != 0x00 && marker != 0x08 && marker != 0x09 {
			return fmt.Errorf("%w: invalid primitive marker 0x%02x", ErrInvalidPlist, marker)
		}
	case 0x1:
		exp := marker & 0x0f
		if exp > 4 || (uint64(1)<<exp) > avail {
			return fmt.Errorf("%w: invalid or truncated integer marker 0x%02x", ErrInvalidPlist, marker)
		}
	case 0x2:
		lo := marker & 0x0f
		if (lo != 2 && lo != 3) || (uint64(1)<<lo) > avail {
			return fmt.Errorf("%w: invalid or truncated real marker 0x%02x", ErrInvalidPlist, marker)
		}
	case 0x3:
		if marker != 0x33 || avail < 8 {
			return fmt.Errorf("%w: invalid or truncated date marker 0x%02x", ErrInvalidPlist, marker)
		}
	case 0x4, 0x5:
		if length > avail {
			return fmt.Errorf("%w: truncated skipped bytes/ascii payload", ErrInvalidPlist)
		}
	case 0x6:
		if length > avail/2 {
			return fmt.Errorf("%w: truncated skipped UTF-16BE payload", ErrInvalidPlist)
		}
	case 0x8:
		if uint64(marker&0x0f)+1 > avail {
			return fmt.Errorf("%w: truncated skipped CF$UID", ErrInvalidPlist)
		}
	case 0xa, 0xc:
		refSize := uint64(d.objectRefSize)
		if length > avail/refSize {
			return fmt.Errorf("%w: truncated skipped array/set", ErrInvalidPlist)
		}
		if err := state.chargeEdges(length); err != nil {
			return err
		}
		for i := uint64(0); i < length; i++ {
			if i&0xff == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			elemRef, err := d.readRefAt(payloadOff + i*refSize)
			if err != nil {
				return err
			}
			if err := d.validateSkippedSubtree(ctx, state, elemRef, depth+1); err != nil {
				return err
			}
		}
	case 0xd:
		refSize := uint64(d.objectRefSize)
		if length > avail/(2*refSize) {
			return fmt.Errorf("%w: truncated skipped dict", ErrInvalidPlist)
		}
		if length > math.MaxUint64/2 {
			return ErrLimitExceeded
		}
		if err := state.chargeEdges(length * 2); err != nil {
			return err
		}
		valsBase := payloadOff + length*refSize
		for i := uint64(0); i < length; i++ {
			if i&0xff == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			keyRef, err := d.readRefAt(payloadOff + i*refSize)
			if err != nil {
				return err
			}
			if err := d.validateSkippedStringKey(ctx, state, keyRef, depth+1); err != nil {
				return err
			}
			valRef, err := d.readRefAt(valsBase + i*refSize)
			if err != nil {
				return err
			}
			if err := d.validateSkippedSubtree(ctx, state, valRef, depth+1); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("%w: unknown object marker 0x%02x", ErrInvalidPlist, marker)
	}
	return nil
}

func (d *Document) validateSkippedStringKey(ctx context.Context, state *decodeState, idx objIndex, depth int) error {
	if depth > state.limits.MaxDepth {
		return fmt.Errorf("%w: depth %d > %d", ErrDepthLimitExceeded, depth, state.limits.MaxDepth)
	}
	if err := state.visitSkippedNode(ctx); err != nil {
		return err
	}
	if state.visiting[idx] {
		return fmt.Errorf("%w: bplist key object %d", ErrCycleDetected, idx)
	}
	off, err := d.readObjectOffset(idx)
	if err != nil {
		return err
	}
	marker, length, payloadOff, err := d.readMarkerAndLength(off)
	if err != nil {
		return err
	}
	avail := d.offsetTableOffset - payloadOff
	switch marker >> 4 {
	case 0x5:
		if length > avail {
			return fmt.Errorf("%w: truncated skipped dict ASCII key", ErrInvalidPlist)
		}
		return nil
	case 0x6:
		if length > avail/2 {
			return fmt.Errorf("%w: truncated skipped dict UTF-16BE key", ErrInvalidPlist)
		}
		return nil
	default:
		return fmt.Errorf("%w: skipped dictionary key marker 0x%02x is not string", ErrInvalidPlist, marker)
	}
}

func (d *Document) decodeObject(ctx context.Context, state *decodeState, idx objIndex, depth int) (any, error) {
	if depth > state.limits.MaxDepth {
		return nil, fmt.Errorf("%w: depth %d > %d", ErrDepthLimitExceeded, depth, state.limits.MaxDepth)
	}
	if err := state.visitNode(ctx); err != nil {
		return nil, err
	}
	if state.visiting[idx] {
		return nil, fmt.Errorf("%w: bplist object %d", ErrCycleDetected, idx)
	}
	state.visiting[idx] = true
	defer delete(state.visiting, idx)

	off, err := d.readObjectOffset(idx)
	if err != nil {
		return nil, err
	}
	marker, length, payloadOff, err := d.readMarkerAndLength(off)
	if err != nil {
		return nil, err
	}
	avail := d.offsetTableOffset - payloadOff

	switch marker >> 4 {
	case 0x0:
		switch marker {
		case 0x00:
			return nil, nil
		case 0x08:
			return false, nil
		case 0x09:
			return true, nil
		default:
			return nil, fmt.Errorf("%w: unsupported primitive marker 0x%02x", ErrInvalidPlist, marker)
		}

	case 0x1:
		return d.decodeInt(marker&0x0f, payloadOff, avail)

	case 0x2:
		return d.decodeReal(marker&0x0f, payloadOff, avail)

	case 0x3:
		if marker != 0x33 {
			return nil, fmt.Errorf("%w: invalid date marker 0x%02x", ErrInvalidPlist, marker)
		}
		return d.decodeDate(payloadOff, avail)

	case 0x4:
		return d.decodeData(ctx, state, length, payloadOff, avail)

	case 0x5:
		return d.decodeASCIIString(ctx, state, length, payloadOff, avail)

	case 0x6:
		return d.decodeUTF16BEString(ctx, state, length, payloadOff, avail)

	case 0x8:
		return d.decodeUID(marker&0x0f, payloadOff, avail)

	case 0xa, 0xc:
		return d.decodeArray(ctx, state, length, payloadOff, avail, depth)

	case 0xd:
		return d.decodeDictBody(ctx, state, length, payloadOff, avail, depth, nil)

	default:
		return nil, fmt.Errorf("%w: unknown marker 0x%02x", ErrInvalidPlist, marker)
	}
}

func (d *Document) decodeDictObject(ctx context.Context, state *decodeState, idx objIndex, depth int, skipKeys map[string]struct{}) (map[string]any, error) {
	if depth > state.limits.MaxDepth {
		return nil, fmt.Errorf("%w: depth %d > %d", ErrDepthLimitExceeded, depth, state.limits.MaxDepth)
	}
	if err := state.visitNode(ctx); err != nil {
		return nil, err
	}
	if state.visiting[idx] {
		return nil, fmt.Errorf("%w: bplist object %d", ErrCycleDetected, idx)
	}
	state.visiting[idx] = true
	defer delete(state.visiting, idx)

	off, err := d.readObjectOffset(idx)
	if err != nil {
		return nil, err
	}
	marker, count, payloadOff, err := d.readMarkerAndLength(off)
	if err != nil {
		return nil, err
	}
	if marker>>4 != 0xd {
		return nil, fmt.Errorf("%w: expected dictionary object, got marker 0x%02x", ErrInvalidPlist, marker)
	}
	return d.decodeDictBody(ctx, state, count, payloadOff, d.offsetTableOffset-payloadOff, depth, skipKeys)
}

func (d *Document) decodeInt(exp uint8, payloadOff, avail uint64) (any, error) {
	if exp > 4 {
		return nil, fmt.Errorf("%w: invalid integer exponent %d", ErrInvalidPlist, exp)
	}
	nBytes := uint64(1) << exp
	if nBytes > avail {
		return nil, fmt.Errorf("%w: truncated integer (%d bytes)", ErrInvalidPlist, nBytes)
	}
	var raw [16]byte
	if err := readExactAt(d.r, raw[:nBytes], int64(payloadOff)); err != nil {
		return nil, err
	}
	switch exp {
	case 0, 1, 2:
		return int64(decodeBigEndianUint(raw[:nBytes])), nil
	case 3:
		// 0x13 is ALWAYS a signed 64-bit two's-complement integer in bplist00.
		return int64(binary.BigEndian.Uint64(raw[:8])), nil
	case 4:
		// 0x14 is a 128-bit big-endian two's-complement integer.
		// Apple encodes uint64 values in (MaxInt64, MaxUint64] with hi == 0.
		hi := binary.BigEndian.Uint64(raw[:8])
		lo := binary.BigEndian.Uint64(raw[8:16])
		if hi == 0 {
			if lo <= math.MaxInt64 {
				return int64(lo), nil
			}
			return lo, nil
		}
		if hi == math.MaxUint64 && lo >= 0x8000000000000000 {
			return int64(lo), nil
		}
		return nil, fmt.Errorf("%w: 128-bit integer out of 64-bit range", ErrIntegerOverflow)
	default:
		return nil, ErrInvalidPlist
	}
}

func (d *Document) decodeReal(exp uint8, payloadOff, avail uint64) (float64, error) {
	switch exp {
	case 2:
		if avail < 4 {
			return 0, fmt.Errorf("%w: truncated float32", ErrInvalidPlist)
		}
		var raw [4]byte
		if err := readExactAt(d.r, raw[:], int64(payloadOff)); err != nil {
			return 0, err
		}
		v := float64(math.Float32frombits(binary.BigEndian.Uint32(raw[:])))
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, ErrNonFiniteFloat
		}
		return v, nil
	case 3:
		if avail < 8 {
			return 0, fmt.Errorf("%w: truncated float64", ErrInvalidPlist)
		}
		var raw [8]byte
		if err := readExactAt(d.r, raw[:], int64(payloadOff)); err != nil {
			return 0, err
		}
		v := math.Float64frombits(binary.BigEndian.Uint64(raw[:]))
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, ErrNonFiniteFloat
		}
		return v, nil
	default:
		return 0, fmt.Errorf("%w: unsupported real width exponent %d", ErrInvalidPlist, exp)
	}
}

func (d *Document) decodeDate(payloadOff, avail uint64) (time.Time, error) {
	if avail < 8 {
		return time.Time{}, fmt.Errorf("%w: truncated date", ErrInvalidPlist)
	}
	var raw [8]byte
	if err := readExactAt(d.r, raw[:], int64(payloadOff)); err != nil {
		return time.Time{}, err
	}
	secs := math.Float64frombits(binary.BigEndian.Uint64(raw[:]))
	if math.IsNaN(secs) || math.IsInf(secs, 0) || math.Abs(secs) > maxAbsDateSec {
		return time.Time{}, fmt.Errorf("%w: invalid date timestamp", ErrNonFiniteFloat)
	}
	whole := math.Floor(secs)
	frac := secs - whole
	nsec := int64(math.Round(frac * 1e9))
	secInt := int64(whole)
	if nsec >= 1e9 {
		secInt++
		nsec -= 1e9
	} else if nsec < 0 {
		secInt--
		nsec += 1e9
	}
	return time.Unix(appleEpochSec+secInt, nsec).UTC(), nil
}

func (d *Document) decodeData(ctx context.Context, state *decodeState, length, payloadOff, avail uint64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if length > avail {
		return nil, fmt.Errorf("%w: truncated data (%d > %d)", ErrInvalidPlist, length, avail)
	}
	if length > uint64(math.MaxInt) {
		return nil, ErrSizeLimitExceeded
	}
	if err := state.chargeBlob(length); err != nil {
		return nil, err
	}
	if length == 0 {
		return []byte{}, nil
	}
	const dataReadChunk = 32 << 10
	out := make([]byte, int(length))
	for off := uint64(0); off < length; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n := length - off
		if n > dataReadChunk {
			n = dataReadChunk
		}
		if err := readExactAt(d.r, out[off:off+n], int64(payloadOff+off)); err != nil {
			return nil, err
		}
		off += n
	}
	return out, nil
}

func (d *Document) decodeASCIIString(ctx context.Context, state *decodeState, length, payloadOff, avail uint64) (string, error) {
	if length > avail {
		return "", fmt.Errorf("%w: truncated ASCII string (%d > %d)", ErrInvalidPlist, length, avail)
	}
	if length > uint64(math.MaxInt) {
		return "", ErrSizeLimitExceeded
	}
	if length == 0 {
		return "", nil
	}
	if err := state.chargeString(length); err != nil {
		return "", err
	}
	// Stream through state.chunkBuf into a pre-sized strings.Builder so the string is
	// allocated once without a second []byte->string copy.
	var out strings.Builder
	out.Grow(int(length))
	remaining := length
	curOff := payloadOff
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n := remaining
		if n > utf16ChunkUnits*2 {
			n = utf16ChunkUnits * 2
		}
		buf, err := state.getChunkBuf(int(n))
		if err != nil {
			return "", err
		}
		if err := readExactAt(d.r, buf, int64(curOff)); err != nil {
			return "", err
		}
		for _, b := range buf {
			if b >= 0x80 {
				return "", fmt.Errorf("%w: non-ASCII byte 0x%02x in 0x5x ASCII string", ErrInvalidPlist, b)
			}
		}
		_, _ = out.Write(buf)
		curOff += n
		remaining -= n
	}
	return out.String(), nil
}

// decodeUTF16BEString stream-decodes UTF-16BE code units through state.chunkBuf so short
// strings reuse one shared read buffer and long strings charge both logical UTF-8 bytes and
// actual strings.Builder growth allocations BEFORE memory is allocated.
// Valid surrogate pairs (including pairs straddling a chunk boundary) decode to their Unicode
// scalar value; lone high or low surrogates become U+FFFD.
func (d *Document) decodeUTF16BEString(ctx context.Context, state *decodeState, codeUnits, payloadOff, avail uint64) (string, error) {
	if codeUnits > avail/2 || codeUnits > uint64(math.MaxInt)/3 {
		return "", fmt.Errorf("%w: UTF-16BE string length %d out of bounds", ErrInvalidPlist, codeUnits)
	}
	if codeUnits == 0 {
		return "", nil
	}
	// Every UTF-16 code unit produces at least 1 UTF-8 byte, so fail fast if even the lower
	// bound already exceeds the remaining string/allocation budget.
	if codeUnits > uint64(state.limits.MaxStringBytes-state.stringBytes) || codeUnits > uint64(state.limits.MaxAllocBytes-state.allocBytes) {
		return "", fmt.Errorf("%w: UTF-16BE string minimum length %d exceeds budget", ErrSizeLimitExceeded, codeUnits)
	}

	var out strings.Builder
	var pendingHigh uint16
	hasPendingHigh := false

	remaining := codeUnits
	curOff := payloadOff
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		nUnits := remaining
		if nUnits > utf16ChunkUnits {
			nUnits = utf16ChunkUnits
		}
		rawSlice, err := state.getChunkBuf(int(nUnits * 2))
		if err != nil {
			return "", err
		}
		if err := readExactAt(d.r, rawSlice, int64(curOff)); err != nil {
			return "", err
		}
		curOff += nUnits * 2
		remaining -= nUnits

		// Pass 1: measure exact UTF-8 byte length of this chunk before growing strings.Builder.
		chunkUTF8Bytes, nextHasHigh, nextHigh := measureUTF16BEChunk(rawSlice, hasPendingHigh, pendingHigh, remaining == 0)
		if err := state.chargeStringBytesOnly(uint64(chunkUTF8Bytes)); err != nil {
			return "", err
		}
		// Account for the exact backing-slice allocation strings.Builder.Grow will perform
		// (2*cap + n when growing, or n on initial allocation) BEFORE allocating.
		if out.Cap()-out.Len() < chunkUTF8Bytes {
			allocCost := uint64(2*out.Cap() + chunkUTF8Bytes)
			if err := state.chargeAlloc(allocCost); err != nil {
				return "", err
			}
			out.Grow(chunkUTF8Bytes)
		}

		// Pass 2: append decoded runes into strings.Builder.
		appendUTF16BEChunk(&out, rawSlice, hasPendingHigh, pendingHigh, remaining == 0)
		hasPendingHigh = nextHasHigh
		pendingHigh = nextHigh
	}
	return out.String(), nil
}

func measureUTF16BEChunk(raw []byte, hasPendingHigh bool, pendingHigh uint16, isLast bool) (utf8Bytes int, nextHasHigh bool, nextHigh uint16) {
	n := len(raw) / 2
	i := 0
	if hasPendingHigh {
		if n > 0 {
			first := binary.BigEndian.Uint16(raw[0:2])
			if first >= 0xdc00 && first <= 0xdfff {
				utf8Bytes += utf8.RuneLen(utf16.DecodeRune(rune(pendingHigh), rune(first)))
				i = 1
			} else {
				utf8Bytes += utf8.RuneLen(unicode.ReplacementChar)
			}
		} else {
			utf8Bytes += utf8.RuneLen(unicode.ReplacementChar)
		}
		hasPendingHigh = false
	}

	for i < n {
		r1 := binary.BigEndian.Uint16(raw[i*2 : i*2+2])
		switch {
		case r1 >= 0xd800 && r1 <= 0xdbff:
			if i+1 < n {
				r2 := binary.BigEndian.Uint16(raw[(i+1)*2 : (i+1)*2+2])
				if r2 >= 0xdc00 && r2 <= 0xdfff {
					utf8Bytes += utf8.RuneLen(utf16.DecodeRune(rune(r1), rune(r2)))
					i += 2
					continue
				}
				utf8Bytes += utf8.RuneLen(unicode.ReplacementChar)
				i++
			} else if isLast {
				utf8Bytes += utf8.RuneLen(unicode.ReplacementChar)
				i++
			} else {
				return utf8Bytes, true, r1
			}
		case r1 >= 0xdc00 && r1 <= 0xdfff:
			utf8Bytes += utf8.RuneLen(unicode.ReplacementChar)
			i++
		default:
			utf8Bytes += utf8.RuneLen(rune(r1))
			i++
		}
	}
	return utf8Bytes, false, 0
}

func appendUTF16BEChunk(b *strings.Builder, raw []byte, hasPendingHigh bool, pendingHigh uint16, isLast bool) {
	n := len(raw) / 2
	i := 0
	if hasPendingHigh {
		if n > 0 {
			first := binary.BigEndian.Uint16(raw[0:2])
			if first >= 0xdc00 && first <= 0xdfff {
				b.WriteRune(utf16.DecodeRune(rune(pendingHigh), rune(first)))
				i = 1
			} else {
				b.WriteRune(unicode.ReplacementChar)
			}
		} else {
			b.WriteRune(unicode.ReplacementChar)
		}
	}

	for i < n {
		r1 := binary.BigEndian.Uint16(raw[i*2 : i*2+2])
		switch {
		case r1 >= 0xd800 && r1 <= 0xdbff:
			if i+1 < n {
				r2 := binary.BigEndian.Uint16(raw[(i+1)*2 : (i+1)*2+2])
				if r2 >= 0xdc00 && r2 <= 0xdfff {
					b.WriteRune(utf16.DecodeRune(rune(r1), rune(r2)))
					i += 2
					continue
				}
				b.WriteRune(unicode.ReplacementChar)
				i++
			} else if isLast {
				b.WriteRune(unicode.ReplacementChar)
				i++
			} else {
				return
			}
		case r1 >= 0xdc00 && r1 <= 0xdfff:
			b.WriteRune(unicode.ReplacementChar)
			i++
		default:
			b.WriteRune(rune(r1))
			i++
		}
	}
}

func (d *Document) decodeUID(lo uint8, payloadOff, avail uint64) (UID, error) {
	// Per bplist00 specification, 0x8x encodes CF$UID in (lo + 1) big-endian unsigned bytes
	// (1..16 bytes), NOT 2^lo bytes.
	nBytes := uint64(lo) + 1
	if nBytes > avail {
		return 0, fmt.Errorf("%w: truncated CF$UID (%d bytes)", ErrInvalidPlist, nBytes)
	}
	var raw [16]byte
	if err := readExactAt(d.r, raw[:nBytes], int64(payloadOff)); err != nil {
		return 0, err
	}
	if nBytes > 8 {
		for _, b := range raw[:nBytes-8] {
			if b != 0 {
				return 0, fmt.Errorf("%w: CF$UID overflows uint64", ErrIntegerOverflow)
			}
		}
		return UID(binary.BigEndian.Uint64(raw[nBytes-8 : nBytes])), nil
	}
	return UID(decodeBigEndianUint(raw[:nBytes])), nil
}

func (d *Document) decodeArray(ctx context.Context, state *decodeState, count, payloadOff, avail uint64, depth int) ([]any, error) {
	if count > avail/uint64(d.objectRefSize) {
		return nil, fmt.Errorf("%w: array ref table overflows object region", ErrInvalidPlist)
	}
	if err := state.chargeEdges(count); err != nil {
		return nil, err
	}
	if count > uint64(math.MaxInt)/allocPerSliceElemBytes {
		return nil, ErrSizeLimitExceeded
	}
	if err := state.chargeAlloc(count * allocPerSliceElemBytes); err != nil {
		return nil, err
	}

	out := make([]any, 0, int(count))
	for i := uint64(0); i < count; i++ {
		if i&0xff == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		ref, err := d.readRefAt(payloadOff + i*uint64(d.objectRefSize))
		if err != nil {
			return nil, err
		}
		val, err := d.decodeObject(ctx, state, ref, depth+1)
		if err != nil {
			return nil, err
		}
		out = append(out, val)
	}
	return out, nil
}

func (d *Document) decodeDictBody(ctx context.Context, state *decodeState, count, payloadOff, avail uint64, depth int, skipKeys map[string]struct{}) (map[string]any, error) {
	refSize := uint64(d.objectRefSize)
	// A dictionary stores count key refs followed by count value refs = 2*count*refSize bytes.
	if count > avail/(2*refSize) {
		return nil, fmt.Errorf("%w: dict ref table overflows object region", ErrInvalidPlist)
	}
	if count > math.MaxUint64/2 {
		return nil, ErrLimitExceeded
	}
	if err := state.chargeEdges(count * 2); err != nil {
		return nil, err
	}
	if count > uint64(math.MaxInt)/allocPerMapEntryBytes {
		return nil, ErrSizeLimitExceeded
	}
	if err := state.chargeAlloc(count * allocPerMapEntryBytes); err != nil {
		return nil, err
	}

	valsBase := payloadOff + count*refSize
	out := make(map[string]any, int(count))
	seenKeys := make(map[string]struct{}, int(count))

	for i := uint64(0); i < count; i++ {
		if i&0xff == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		keyRef, err := d.readRefAt(payloadOff + i*refSize)
		if err != nil {
			return nil, err
		}
		keyVal, err := d.decodeStringObject(ctx, state, keyRef, depth+1)
		if err != nil {
			return nil, err
		}
		if _, dup := seenKeys[keyVal]; dup && !state.limits.AllowDuplicateKeys {
			return nil, fmt.Errorf("%w: %q", ErrDuplicateKey, keyVal)
		}
		seenKeys[keyVal] = struct{}{}

		valRef, err := d.readRefAt(valsBase + i*refSize)
		if err != nil {
			return nil, err
		}
		if len(skipKeys) > 0 {
			if _, skip := skipKeys[keyVal]; skip {
				if err := d.validateSkippedSubtree(ctx, state, valRef, depth+1); err != nil {
					return nil, err
				}
				continue
			}
		}
		val, err := d.decodeObject(ctx, state, valRef, depth+1)
		if err != nil {
			return nil, err
		}
		out[keyVal] = val
	}
	return out, nil
}

func (d *Document) decodeStringObject(ctx context.Context, state *decodeState, idx objIndex, depth int) (string, error) {
	if depth > state.limits.MaxDepth {
		return "", fmt.Errorf("%w: depth %d > %d", ErrDepthLimitExceeded, depth, state.limits.MaxDepth)
	}
	if err := state.visitNode(ctx); err != nil {
		return "", err
	}
	if state.visiting[idx] {
		return "", fmt.Errorf("%w: bplist key object %d", ErrCycleDetected, idx)
	}
	state.visiting[idx] = true
	defer delete(state.visiting, idx)

	off, err := d.readObjectOffset(idx)
	if err != nil {
		return "", err
	}
	marker, length, payloadOff, err := d.readMarkerAndLength(off)
	if err != nil {
		return "", err
	}
	avail := d.offsetTableOffset - payloadOff
	switch marker >> 4 {
	case 0x5:
		return d.decodeASCIIString(ctx, state, length, payloadOff, avail)
	case 0x6:
		return d.decodeUTF16BEString(ctx, state, length, payloadOff, avail)
	default:
		return "", fmt.Errorf("%w: dictionary key marker 0x%02x is not string", ErrInvalidPlist, marker)
	}
}

// readDictRefs lazily reads a dictionary's keys and value bplist object indices without
// decoding any value subtrees. Used by lazy NSKeyedArchiver decoding.
func (d *Document) readDictRefs(ctx context.Context, state *decodeState, idx objIndex, depth int) (map[string]objIndex, error) {
	if depth > state.limits.MaxDepth {
		return nil, fmt.Errorf("%w: depth %d > %d", ErrDepthLimitExceeded, depth, state.limits.MaxDepth)
	}
	if err := state.visitNode(ctx); err != nil {
		return nil, err
	}
	if state.visiting[idx] {
		return nil, fmt.Errorf("%w: bplist dict %d", ErrCycleDetected, idx)
	}
	state.visiting[idx] = true
	defer delete(state.visiting, idx)

	off, err := d.readObjectOffset(idx)
	if err != nil {
		return nil, err
	}
	marker, count, payloadOff, err := d.readMarkerAndLength(off)
	if err != nil {
		return nil, err
	}
	if marker>>4 != 0xd {
		return nil, fmt.Errorf("%w: expected dictionary, got marker 0x%02x", ErrInvalidPlist, marker)
	}
	avail := d.offsetTableOffset - payloadOff
	refSize := uint64(d.objectRefSize)
	if count > avail/(2*refSize) {
		return nil, fmt.Errorf("%w: dict ref table overflows object region", ErrInvalidPlist)
	}
	if count > math.MaxUint64/2 {
		return nil, ErrLimitExceeded
	}
	if err := state.chargeEdges(count * 2); err != nil {
		return nil, err
	}
	if count > uint64(math.MaxInt)/allocPerMapEntryBytes {
		return nil, ErrSizeLimitExceeded
	}
	if err := state.chargeAlloc(count * allocPerMapEntryBytes); err != nil {
		return nil, err
	}

	valsBase := payloadOff + count*refSize
	entries := make(map[string]objIndex, int(count))
	for i := uint64(0); i < count; i++ {
		if i&0xff == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		keyRef, err := d.readRefAt(payloadOff + i*refSize)
		if err != nil {
			return nil, err
		}
		key, err := d.decodeStringObject(ctx, state, keyRef, depth+1)
		if err != nil {
			return nil, err
		}
		if _, dup := entries[key]; dup && !state.limits.AllowDuplicateKeys {
			return nil, fmt.Errorf("%w: %q", ErrDuplicateKey, key)
		}
		valRef, err := d.readRefAt(valsBase + i*refSize)
		if err != nil {
			return nil, err
		}
		entries[key] = valRef
	}
	return entries, nil
}

// readArrayBounds validates that idx is a bplist00 array (0xAx) and returns the file offset
// of element 0's object ref plus the element count, without materializing any elements.
func (d *Document) readArrayBounds(ctx context.Context, state *decodeState, idx objIndex, depth int) (uint64, uint64, error) {
	if depth > state.limits.MaxDepth {
		return 0, 0, fmt.Errorf("%w: depth %d > %d", ErrDepthLimitExceeded, depth, state.limits.MaxDepth)
	}
	if err := state.visitNode(ctx); err != nil {
		return 0, 0, err
	}
	off, err := d.readObjectOffset(idx)
	if err != nil {
		return 0, 0, err
	}
	marker, count, payloadOff, err := d.readMarkerAndLength(off)
	if err != nil {
		return 0, 0, err
	}
	if marker>>4 != 0xa {
		return 0, 0, fmt.Errorf("%w: expected array, got marker 0x%02x", ErrInvalidPlist, marker)
	}
	avail := d.offsetTableOffset - payloadOff
	if count > avail/uint64(d.objectRefSize) {
		return 0, 0, fmt.Errorf("%w: array ref table overflows object region", ErrInvalidPlist)
	}
	return payloadOff, count, nil
}

func decodeBigEndianUint(b []byte) uint64 {
	var v uint64
	for _, ch := range b {
		v = (v << 8) | uint64(ch)
	}
	return v
}

// readExactAt reads exactly len(buf) bytes from r at off. Unexpected EOF is mapped to
// ErrInvalidPlist (truncated file), while other underlying I/O errors are returned directly
// so callers can distinguish storage read failures from plist corruption.
func readExactAt(r io.ReaderAt, buf []byte, off int64) error {
	if off < 0 {
		return fmt.Errorf("%w: negative offset %d", ErrInvalidPlist, off)
	}
	total := 0
	for total < len(buf) {
		n, err := r.ReadAt(buf[total:], off+int64(total))
		if n < 0 || n > len(buf)-total {
			return fmt.Errorf("%w: invalid ReadAt count %d", ErrInvalidPlist, n)
		}
		total += n
		if total == len(buf) {
			if err == nil || errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return fmt.Errorf("%w: unexpected EOF at offset %d", ErrInvalidPlist, off)
			}
			return err
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
	return nil
}
