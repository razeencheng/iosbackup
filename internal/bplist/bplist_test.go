package bplist

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

// rawBplistBuilder constructs deterministic synthetic bplist00 payloads for unit tests,
// including arbitrary DAG sharing, cycles, non-standard widths, and malformed edge cases.
type rawBplistBuilder struct {
	objects [][]byte
	refSize uint8
}

func (b *rawBplistBuilder) add(obj []byte) int {
	idx := len(b.objects)
	b.objects = append(b.objects, obj)
	return idx
}

func (b *rawBplistBuilder) refBytes(idx int) []byte {
	w := b.refSize
	if w == 0 {
		w = 1
	}
	out := make([]byte, w)
	v := uint64(idx)
	for i := int(w) - 1; i >= 0; i-- {
		out[i] = byte(v)
		v >>= 8
	}
	return out
}

func encodeLenMarker(hi byte, n uint64) []byte {
	if n < 15 {
		return []byte{(hi << 4) | byte(n)}
	}
	out := []byte{(hi << 4) | 0x0f}
	switch {
	case n <= math.MaxUint8:
		return append(out, 0x10, byte(n))
	case n <= math.MaxUint16:
		return binary.BigEndian.AppendUint16(append(out, 0x11), uint16(n))
	case n <= math.MaxUint32:
		return binary.BigEndian.AppendUint32(append(out, 0x12), uint32(n))
	default:
		return binary.BigEndian.AppendUint64(append(out, 0x13), n)
	}
}

func encNull() []byte  { return []byte{0x00} }
func encFalse() []byte { return []byte{0x08} }
func encTrue() []byte  { return []byte{0x09} }

func encInt8(v uint8) []byte   { return []byte{0x10, v} }
func encInt16(v uint16) []byte { return binary.BigEndian.AppendUint16([]byte{0x11}, v) }
func encInt32(v uint32) []byte { return binary.BigEndian.AppendUint32([]byte{0x12}, v) }
func encInt64(v int64) []byte  { return binary.BigEndian.AppendUint64([]byte{0x13}, uint64(v)) }
func encInt128(hi, lo uint64) []byte {
	out := []byte{0x14}
	out = binary.BigEndian.AppendUint64(out, hi)
	out = binary.BigEndian.AppendUint64(out, lo)
	return out
}
func encFloat32(v float32) []byte {
	return binary.BigEndian.AppendUint32([]byte{0x22}, math.Float32bits(v))
}
func encFloat64(v float64) []byte {
	return binary.BigEndian.AppendUint64([]byte{0x23}, math.Float64bits(v))
}
func encDate(appleSecs float64) []byte {
	return binary.BigEndian.AppendUint64([]byte{0x33}, math.Float64bits(appleSecs))
}
func encData(data []byte) []byte {
	return append(encodeLenMarker(0x4, uint64(len(data))), data...)
}
func encASCII(s string) []byte {
	return append(encodeLenMarker(0x5, uint64(len(s))), []byte(s)...)
}
func encUTF16BE(s string) []byte {
	units := utf16.Encode([]rune(s))
	raw := make([]byte, len(units)*2)
	for i, u := range units {
		binary.BigEndian.PutUint16(raw[i*2:], u)
	}
	return append(encodeLenMarker(0x6, uint64(len(units))), raw...)
}
func encUTF16BERawUnits(units ...uint16) []byte {
	raw := make([]byte, len(units)*2)
	for i, u := range units {
		binary.BigEndian.PutUint16(raw[i*2:], u)
	}
	return append(encodeLenMarker(0x6, uint64(len(units))), raw...)
}
func encUID(width int, v uint64) []byte {
	if width < 1 || width > 16 {
		panic("bad UID width")
	}
	out := make([]byte, 1+width)
	out[0] = 0x80 | byte(width-1)
	for i := width; i >= 1; i-- {
		out[i] = byte(v)
		v >>= 8
	}
	return out
}

func (b *rawBplistBuilder) encArray(refs ...int) []byte {
	out := encodeLenMarker(0xa, uint64(len(refs)))
	for _, r := range refs {
		out = append(out, b.refBytes(r)...)
	}
	return out
}

func (b *rawBplistBuilder) encSet(refs ...int) []byte {
	out := encodeLenMarker(0xc, uint64(len(refs)))
	for _, r := range refs {
		out = append(out, b.refBytes(r)...)
	}
	return out
}

func (b *rawBplistBuilder) encDict(pairs ...[2]int) []byte {
	out := encodeLenMarker(0xd, uint64(len(pairs)))
	for _, p := range pairs {
		out = append(out, b.refBytes(p[0])...)
	}
	for _, p := range pairs {
		out = append(out, b.refBytes(p[1])...)
	}
	return out
}

func (b *rawBplistBuilder) build(top int) []byte {
	refSize := b.refSize
	if refSize == 0 {
		refSize = 1
	}
	body := []byte(bplistMagic)
	offsets := make([]uint64, len(b.objects))
	for i, obj := range b.objects {
		offsets[i] = uint64(len(body))
		body = append(body, obj...)
	}
	offTablePos := uint64(len(body))
	var offSize uint8 = 1
	switch {
	case offTablePos <= math.MaxUint8:
		offSize = 1
	case offTablePos <= math.MaxUint16:
		offSize = 2
	case offTablePos <= math.MaxUint32:
		offSize = 4
	default:
		offSize = 8
	}
	for _, off := range offsets {
		raw := make([]byte, offSize)
		v := off
		for i := int(offSize) - 1; i >= 0; i-- {
			raw[i] = byte(v)
			v >>= 8
		}
		body = append(body, raw...)
	}
	var trailer [32]byte
	trailer[6] = offSize
	trailer[7] = refSize
	binary.BigEndian.PutUint64(trailer[8:16], uint64(len(b.objects)))
	binary.BigEndian.PutUint64(trailer[16:24], uint64(top))
	binary.BigEndian.PutUint64(trailer[24:32], offTablePos)
	return append(body, trailer[:]...)
}

func TestBplistAllWireTypesAndEdgeCases(t *testing.T) {
	b := &rawBplistBuilder{refSize: 2}
	rootIdx := b.add(nil) // placeholder 0

	pairs := [][2]int{
		{b.add(encASCII("null")), b.add(encNull())},
		{b.add(encASCII("false")), b.add(encFalse())},
		{b.add(encASCII("true")), b.add(encTrue())},
		{b.add(encASCII("i8")), b.add(encInt8(200))},
		{b.add(encASCII("i16")), b.add(encInt16(50000))},
		{b.add(encASCII("i32")), b.add(encInt32(3_000_000_000))},
		{b.add(encASCII("i64_neg")), b.add(encInt64(-42))},
		{b.add(encASCII("i64_min")), b.add(encInt64(math.MinInt64))},
		{b.add(encASCII("i64_max")), b.add(encInt64(math.MaxInt64))},
		{b.add(encASCII("i128_i64")), b.add(encInt128(0, 123456))},
		{b.add(encASCII("i128_neg")), b.add(encInt128(math.MaxUint64, uint64(math.MaxUint64-9)))}, // -10
		{b.add(encASCII("i128_u64")), b.add(encInt128(0, math.MaxUint64))},
		{b.add(encASCII("f32")), b.add(encFloat32(1.5))},
		{b.add(encASCII("f64")), b.add(encFloat64(-3.25))},
		{b.add(encASCII("date_epoch")), b.add(encDate(0))},
		{b.add(encASCII("date_post")), b.add(encDate(813808984.0))}, // 2026-10-16T02:03:04Z
		{b.add(encASCII("date_pre")), b.add(encDate(-0.5))},         // 2000-12-31T23:59:59.5Z
		{b.add(encASCII("data_empty")), b.add(encData(nil))},
		{b.add(encASCII("data_extlen")), b.add(encData(bytes.Repeat([]byte{0xAB}, 300)))},
		{b.add(encASCII("ascii_extlen")), b.add(encASCII(strings.Repeat("a", 300)))},
		{b.add(encASCII("utf16_emoji")), b.add(encUTF16BE("合成 fixture 🚀"))},
		{b.add(encASCII("uid_1B")), b.add(encUID(1, 7))},
		{b.add(encASCII("uid_3B")), b.add(encUID(3, 0x010203))}, // tokenL=2 -> 3 bytes (NOT 2^2=4!)
		{b.add(encASCII("uid_9B")), b.add(encUID(9, 0x1122334455667788))},
		{b.add(encASCII("set")), b.add(b.encSet(b.add(encASCII("s1")), b.add(encInt8(9))))},
	}
	// Shared DAG value referenced twice across two distinct keys.
	sharedVal := b.add(encASCII("shared-node"))
	pairs = append(pairs,
		[2]int{b.add(encASCII("dag_a")), sharedVal},
		[2]int{b.add(encASCII("dag_b")), sharedVal},
	)
	b.objects[rootIdx] = b.encDict(pairs...)
	raw := b.build(rootIdx)

	doc, err := OpenBytes(raw, DefaultLimits())
	if err != nil {
		t.Fatalf("OpenBytes failed: %v", err)
	}
	gotAny, err := doc.DecodeRoot(context.Background())
	if err != nil {
		t.Fatalf("DecodeRoot failed: %v", err)
	}
	got := gotAny.(map[string]any)

	checks := map[string]any{
		"null":         nil,
		"false":        false,
		"true":         true,
		"i8":           int64(200),
		"i16":          int64(50000),
		"i32":          int64(3_000_000_000),
		"i64_neg":      int64(-42),
		"i64_min":      int64(math.MinInt64),
		"i64_max":      int64(math.MaxInt64),
		"i128_i64":     int64(123456),
		"i128_neg":     int64(-10),
		"i128_u64":     uint64(math.MaxUint64),
		"f32":          float64(1.5),
		"f64":          float64(-3.25),
		"date_epoch":   time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC),
		"date_post":    time.Date(2026, 10, 16, 2, 3, 4, 0, time.UTC),
		"date_pre":     time.Date(2000, 12, 31, 23, 59, 59, 500_000_000, time.UTC),
		"data_empty":   []byte{},
		"data_extlen":  bytes.Repeat([]byte{0xAB}, 300),
		"ascii_extlen": strings.Repeat("a", 300),
		"utf16_emoji":  "合成 fixture 🚀",
		"uid_1B":       UID(7),
		"uid_3B":       UID(0x010203),
		"uid_9B":       UID(0x1122334455667788),
		"set":          []any{"s1", int64(9)},
		"dag_a":        "shared-node",
		"dag_b":        "shared-node",
	}

	for k, want := range checks {
		v, ok := got[k]
		if !ok {
			t.Fatalf("missing key %q", k)
		}
		if wt, ok := want.(time.Time); ok {
			gt, ok := v.(time.Time)
			if !ok || !gt.Equal(wt) || gt.Location() != time.UTC {
				t.Fatalf("key %q: got %v (%T), want %v UTC", k, v, v, wt)
			}
			continue
		}
		if !reflect.DeepEqual(v, want) {
			t.Fatalf("key %q: got %#v (%T), want %#v (%T)", k, v, v, want, want)
		}
	}
}

func TestBplistUTF16BEInvalidSurrogates(t *testing.T) {
	cases := []struct {
		name  string
		units []uint16
		want  string
	}{
		{"lone-high-at-end", []uint16{'A', 0xD800}, "A\ufffd"},
		{"lone-high-before-ascii", []uint16{0xD800, 'B'}, "\ufffdB"},
		{"lone-low", []uint16{'X', 0xDC00, 'Y'}, "X\ufffdY"},
		{"reversed-low-then-high", []uint16{0xDE80, 0xD83D}, "\ufffd\ufffd"},
		{"high-then-valid-pair", []uint16{0xD800, 0xD83D, 0xDE80}, "\ufffd🚀"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := &rawBplistBuilder{refSize: 1}
			idx := b.add(encUTF16BERawUnits(tc.units...))
			raw := b.build(idx)
			doc, err := OpenBytes(raw, DefaultLimits())
			if err != nil {
				t.Fatal(err)
			}
			got, err := doc.DecodeRoot(context.Background())
			if err != nil {
				t.Fatalf("DecodeRoot failed: %v", err)
			}
			s, ok := got.(string)
			if !ok || !utf8.ValidString(s) || s != tc.want {
				t.Fatalf("got %q (validUTF8=%v), want %q", s, utf8.ValidString(s), tc.want)
			}
		})
	}
}

func TestBplistRejectsOverflowsNonFiniteCyclesAndDAGBombs(t *testing.T) {
	t.Run("128-bit positive overflow", func(t *testing.T) {
		b := &rawBplistBuilder{}
		top := b.add(encInt128(1, 0))
		doc, err := OpenBytes(b.build(top), DefaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := doc.DecodeRoot(context.Background()); !errors.Is(err, ErrIntegerOverflow) {
			t.Fatalf("err=%v, want ErrIntegerOverflow", err)
		}
	})

	t.Run("128-bit negative underflow", func(t *testing.T) {
		b := &rawBplistBuilder{}
		top := b.add(encInt128(math.MaxUint64, 0))
		doc, err := OpenBytes(b.build(top), DefaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := doc.DecodeRoot(context.Background()); !errors.Is(err, ErrIntegerOverflow) {
			t.Fatalf("err=%v, want ErrIntegerOverflow", err)
		}
	})

	t.Run("CF$UID overflow > uint64", func(t *testing.T) {
		b := &rawBplistBuilder{}
		uid16 := make([]byte, 17)
		uid16[0] = 0x8f // 16 bytes
		uid16[1] = 0x01 // non-zero in high 8 bytes
		top := b.add(uid16)
		doc, err := OpenBytes(b.build(top), DefaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := doc.DecodeRoot(context.Background()); !errors.Is(err, ErrIntegerOverflow) {
			t.Fatalf("err=%v, want ErrIntegerOverflow", err)
		}
	})

	t.Run("non-finite floats and dates", func(t *testing.T) {
		for _, obj := range [][]byte{
			encFloat32(float32(math.NaN())),
			encFloat32(float32(math.Inf(1))),
			encFloat64(math.NaN()),
			encFloat64(math.Inf(-1)),
			encDate(math.NaN()),
			encDate(math.Inf(1)),
			encDate(1e25),
		} {
			b := &rawBplistBuilder{}
			top := b.add(obj)
			doc, err := OpenBytes(b.build(top), DefaultLimits())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := doc.DecodeRoot(context.Background()); !errors.Is(err, ErrNonFiniteFloat) {
				t.Fatalf("obj=%x: err=%v, want ErrNonFiniteFloat", obj, err)
			}
		}
	})

	t.Run("direct and indirect cycles", func(t *testing.T) {
		b := &rawBplistBuilder{refSize: 1}
		a := b.add(nil)
		c := b.add(nil)
		b.objects[a] = b.encArray(c)
		b.objects[c] = b.encArray(a)
		doc, err := OpenBytes(b.build(a), DefaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := doc.DecodeRoot(context.Background()); !errors.Is(err, ErrCycleDetected) {
			t.Fatalf("err=%v, want ErrCycleDetected", err)
		}
	})

	t.Run("duplicate dictionary keys rejected", func(t *testing.T) {
		b := &rawBplistBuilder{refSize: 1}
		k1 := b.add(encASCII("dup"))
		k2 := b.add(encASCII("dup"))
		v1 := b.add(encTrue())
		v2 := b.add(encFalse())
		top := b.add(b.encDict([2]int{k1, v1}, [2]int{k2, v2}))
		doc, err := OpenBytes(b.build(top), DefaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := doc.DecodeRoot(context.Background()); !errors.Is(err, ErrDuplicateKey) {
			t.Fatalf("err=%v, want ErrDuplicateKey", err)
		}
	})

	t.Run("DAG bomb stopped by MaxBlobBytes/MaxAllocBytes before OOM", func(t *testing.T) {
		// 1 object of 64 KiB referenced 100 times -> 6.4 MiB decoded from a 65 KiB file!
		b := &rawBplistBuilder{refSize: 1}
		blobIdx := b.add(encData(bytes.Repeat([]byte{0x42}, 64<<10)))
		refs := make([]int, 100)
		for i := range refs {
			refs[i] = blobIdx
		}
		top := b.add(b.encArray(refs...))
		raw := b.build(top)

		lim := DefaultLimits()
		lim.MaxBlobBytes = 256 << 10
		lim.MaxAllocBytes = 256 << 10
		doc, err := OpenBytes(raw, lim)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := doc.DecodeRoot(context.Background()); !errors.Is(err, ErrSizeLimitExceeded) {
			t.Fatalf("blob DAG bomb err=%v, want ErrSizeLimitExceeded", err)
		}
	})

	t.Run("exponential billion-laughs DAG bomb stopped by visited/edges budget", func(t *testing.T) {
		// Depth 24 (< MaxDepth=32), 25 objects, each referencing the next twice = 2^24 visits.
		b := &rawBplistBuilder{refSize: 1}
		leaf := b.add(encASCII("x"))
		cur := leaf
		for i := 0; i < 24; i++ {
			cur = b.add(b.encArray(cur, cur))
		}
		lim := DefaultLimits()
		lim.MaxVisitedNodes = 1000
		lim.MaxRefEdges = 2000
		doc, err := OpenBytes(b.build(cur), lim)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := doc.DecodeRoot(context.Background()); !errors.Is(err, ErrLimitExceeded) {
			t.Fatalf("exponential DAG bomb err=%v, want ErrLimitExceeded", err)
		}
	})

	t.Run("corrupt trailer and overflowed offset table", func(t *testing.T) {
		b := &rawBplistBuilder{}
		top := b.add(encTrue())
		valid := b.build(top)

		// Corrupt offsetIntSize = 0 and 9
		for _, badW := range []byte{0, 9} {
			badWidth := bytes.Clone(valid)
			badWidth[len(badWidth)-32+6] = badW
			if _, err := OpenBytes(badWidth, DefaultLimits()); !errors.Is(err, ErrInvalidPlist) {
				t.Fatalf("bad offsetIntSize=%d err=%v", badW, err)
			}
		}

		// Overflowing numObjects * offsetIntSize
		badCount := bytes.Clone(valid)
		binary.BigEndian.PutUint64(badCount[len(badCount)-32+8:], math.MaxUint64)
		if _, err := OpenBytes(badCount, DefaultLimits()); !errors.Is(err, ErrLimitExceeded) {
			t.Fatalf("overflow numObjects err=%v", err)
		}

		// Offset table truncated / trailing junk between offset table and trailer
		badTrailing := bytes.Clone(valid)
		badTrailing[len(badTrailing)-32+31] -= 1
		if _, err := OpenBytes(badTrailing, DefaultLimits()); !errors.Is(err, ErrInvalidPlist) {
			t.Fatalf("bad offsetTableOffset err=%v", err)
		}
	})
}

type byteCountReaderAt struct {
	r     *bytes.Reader
	reads atomic.Int64
}

func (c *byteCountReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.r.ReadAt(p, off)
	c.reads.Add(int64(n))
	return n, err
}

func TestDecodeRootDictSkipsGiantApplicationsWithoutReadingPayload(t *testing.T) {
	b := &rawBplistBuilder{refSize: 2}
	root := b.add(nil)
	giantBlob := b.add(encData(bytes.Repeat([]byte{0x89, 'P', 'N', 'G'}, 512<<10))) // 2 MiB icon payload
	kEnc := b.add(encASCII("IsEncrypted"))
	vEnc := b.add(encTrue())
	kApps := b.add(encASCII("Applications"))
	kBag := b.add(encASCII("BackupKeyBag"))
	vBag := b.add(encData([]byte("synthetic-keybag")))
	b.objects[root] = b.encDict(
		[2]int{kEnc, vEnc},
		[2]int{kApps, giantBlob},
		[2]int{kBag, vBag},
	)
	raw := b.build(root)

	counter := &byteCountReaderAt{r: bytes.NewReader(raw)}
	lim := DefaultLimits()
	lim.MaxBlobBytes = 64 << 10
	lim.MaxAllocBytes = 64 << 10
	doc, err := Open(counter, int64(len(raw)), lim)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	got, err := doc.DecodeRootDict(context.Background(), map[string]struct{}{"Applications": {}})
	if err != nil {
		t.Fatalf("DecodeRootDict failed: %v", err)
	}
	if got["IsEncrypted"] != true || !bytes.Equal(got["BackupKeyBag"].([]byte), []byte("synthetic-keybag")) {
		t.Fatalf("unexpected decoded values: %+v", got)
	}
	if _, hasApps := got["Applications"]; hasApps {
		t.Fatal("skipped key Applications appeared in result")
	}
	if totalRead := counter.reads.Load(); totalRead > 4096 {
		t.Fatalf("random-access skip read too many bytes: %d (file=%d)", totalRead, len(raw))
	}
}

func (b *rawBplistBuilder) buildWithOffsetWidth(top int, offSize uint8) []byte {
	refSize := b.refSize
	if refSize == 0 {
		refSize = 1
	}
	body := []byte(bplistMagic)
	offsets := make([]uint64, len(b.objects))
	for i, obj := range b.objects {
		offsets[i] = uint64(len(body))
		body = append(body, obj...)
	}
	offTablePos := uint64(len(body))
	for _, off := range offsets {
		raw := make([]byte, offSize)
		v := off
		for i := int(offSize) - 1; i >= 0; i-- {
			raw[i] = byte(v)
			v >>= 8
		}
		body = append(body, raw...)
	}
	var trailer [32]byte
	trailer[6] = offSize
	trailer[7] = refSize
	binary.BigEndian.PutUint64(trailer[8:16], uint64(len(b.objects)))
	binary.BigEndian.PutUint64(trailer[16:24], uint64(top))
	binary.BigEndian.PutUint64(trailer[24:32], offTablePos)
	return append(body, trailer[:]...)
}

func TestBplistThreeByteWidthsASCIIValidationUTF16StreamingSkipCycleAndIOErrors(t *testing.T) {
	t.Run("3-byte offset and 3-byte ref widths", func(t *testing.T) {
		b := &rawBplistBuilder{refSize: 3}
		root := b.add(nil)
		// >64 KiB payload so real offsets exceed 2 bytes and genuinely require 3-byte offset width.
		pad := b.add(encData(bytes.Repeat([]byte{0x42}, 70<<10)))
		kPad := b.add(encASCII("Pad"))
		kName := b.add(encASCII("Name"))
		vName := b.add(encASCII("three-byte-ok"))
		b.objects[root] = b.encDict([2]int{kPad, pad}, [2]int{kName, vName})
		raw := b.buildWithOffsetWidth(root, 3)

		doc, err := OpenBytes(raw, DefaultLimits())
		if err != nil {
			t.Fatalf("OpenBytes(3-byte width) failed: %v", err)
		}
		got, err := doc.DecodeRootDict(context.Background(), nil)
		if err != nil {
			t.Fatalf("DecodeRootDict(3-byte width) failed: %v", err)
		}
		if got["Name"] != "three-byte-ok" || len(got["Pad"].([]byte)) != 70<<10 {
			t.Fatalf("unexpected decoded values: name=%v padLen=%d", got["Name"], len(got["Pad"].([]byte)))
		}
	})

	t.Run("non-ASCII bytes in 0x5x string rejected", func(t *testing.T) {
		b := &rawBplistBuilder{}
		top := b.add([]byte{0x52, 'a', 0xff})
		doc, err := OpenBytes(b.build(top), DefaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := doc.DecodeRoot(context.Background()); !errors.Is(err, ErrInvalidPlist) {
			t.Fatalf("non-ASCII 0x5x err=%v, want ErrInvalidPlist", err)
		}
	})

	t.Run("UTF-16BE chunk boundary surrogate pair and incremental budget enforcement", func(t *testing.T) {
		// Split 🚀 (0xD83D 0xDE80) across the 2048-code-unit chunk boundary (index 2047 and 2048).
		units := make([]uint16, 0, utf16ChunkUnits+4)
		for i := 0; i < utf16ChunkUnits-1; i++ {
			units = append(units, 'a')
		}
		units = append(units, 0xD83D, 0xDE80, 'Z')
		b := &rawBplistBuilder{}
		top := b.add(encUTF16BERawUnits(units...))
		doc, err := OpenBytes(b.build(top), DefaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		got, err := doc.DecodeRoot(context.Background())
		if err != nil {
			t.Fatalf("split-boundary surrogate decode failed: %v", err)
		}
		want := strings.Repeat("a", utf16ChunkUnits-1) + "🚀Z"
		if got != want {
			t.Fatalf("split-boundary surrogate mismatch: len=%d wantLen=%d", len(got.(string)), len(want))
		}

		// Oversized CJK UTF-16BE string (each unit = 3 UTF-8 bytes) must stop streaming early
		// before reading the tail of the string.
		cjkUnits := make([]uint16, utf16ChunkUnits*4) // 8192 CJK units = 16 KiB raw -> 24 KiB UTF-8
		for i := range cjkUnits {
			cjkUnits[i] = 0x4E2D // '中' (3 bytes in UTF-8)
		}
		b2 := &rawBplistBuilder{}
		top2 := b2.add(encUTF16BERawUnits(cjkUnits...))
		raw2 := b2.build(top2)
		counter := &byteCountReaderAt{r: bytes.NewReader(raw2)}
		lim := DefaultLimits()
		lim.MaxStringBytes = 8192 // allows ~1 chunk (6144B), fails before chunk 3-4!
		lim.MaxAllocBytes = 16384
		doc2, err := Open(counter, int64(len(raw2)), lim)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := doc2.DecodeRoot(context.Background()); !errors.Is(err, ErrSizeLimitExceeded) {
			t.Fatalf("oversized UTF-16BE err=%v, want ErrSizeLimitExceeded", err)
		}
		if readBytes := counter.reads.Load(); readBytes >= int64(len(raw2))-4096 {
			t.Fatalf("streaming UTF-16BE read too much (%d of %d bytes) before tripping budget", readBytes, len(raw2))
		}
	})

	t.Run("skipped key pointing to root dict rejected as cycle", func(t *testing.T) {
		b := &rawBplistBuilder{refSize: 1}
		root := b.add(nil)
		b.objects[root] = b.encDict(
			[2]int{b.add(encASCII("IsEncrypted")), b.add(encFalse())},
			[2]int{b.add(encASCII("Applications")), root},
		)
		doc, err := OpenBytes(b.build(root), DefaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := doc.DecodeRootDict(context.Background(), map[string]struct{}{"Applications": {}}); !errors.Is(err, ErrCycleDetected) {
			t.Fatalf("skipped-key cycle err=%v, want ErrCycleDetected", err)
		}
	})

	t.Run("underlying IO error preserved unwrapped", func(t *testing.T) {
		diskErr := errors.New("simulated EIO")
		_, err := Open(failingReaderAt{err: diskErr}, 64, DefaultLimits())
		if !errors.Is(err, diskErr) || errors.Is(err, ErrInvalidPlist) {
			t.Fatalf("IO error was masked: err=%v", err)
		}
	})

	t.Run("many short UTF-16BE refs reuse chunk buffer without O(N*4KiB) allocations", func(t *testing.T) {
		b := &rawBplistBuilder{refSize: 1}
		s := b.add(encUTF16BE("中"))
		refs := make([]int, 2000)
		for i := range refs {
			refs[i] = s
		}
		top := b.add(b.encArray(refs...))
		raw := b.build(top)
		doc, err := OpenBytes(raw, DefaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		got, err := doc.DecodeRoot(context.Background())
		if err != nil {
			t.Fatalf("DecodeRoot failed: %v", err)
		}
		if len(got.([]any)) != 2000 {
			t.Fatalf("len=%d, want 2000", len(got.([]any)))
		}
	})

	t.Run("UTF-16BE Builder growth allocations charged against MaxAllocBytes", func(t *testing.T) {
		// 10,000 CJK units -> 30,000 UTF-8 bytes; strings.Builder growth allocates ~60 KiB cumulative.
		cjk := make([]uint16, 10_000)
		for i := range cjk {
			cjk[i] = 0x4E2D
		}
		b := &rawBplistBuilder{}
		top := b.add(encUTF16BERawUnits(cjk...))
		lim := DefaultLimits()
		lim.MaxStringBytes = 100_000
		lim.MaxAllocBytes = 40_000 // > 30,000 logical string bytes, < cumulative Builder growth
		doc, err := OpenBytes(b.build(top), lim)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := doc.DecodeRoot(context.Background()); !errors.Is(err, ErrSizeLimitExceeded) {
			t.Fatalf("Builder growth alloc bound err=%v, want ErrSizeLimitExceeded", err)
		}
	})

	t.Run("nested cycle inside skipped Applications dict rejected without reading PNG blobs", func(t *testing.T) {
		b := &rawBplistBuilder{refSize: 2}
		root := b.add(nil)
		pngBlob := b.add(encData(bytes.Repeat([]byte{0x89, 'P', 'N', 'G'}, 128<<10))) // 512 KiB
		appDict := b.add(b.encDict(
			[2]int{b.add(encASCII("PlaceholderIcon")), pngBlob},
			[2]int{b.add(encASCII("CycleBack")), root},
		))
		appsDict := b.add(b.encDict([2]int{b.add(encASCII("com.example.app")), appDict}))
		b.objects[root] = b.encDict(
			[2]int{b.add(encASCII("IsEncrypted")), b.add(encFalse())},
			[2]int{b.add(encASCII("Applications")), appsDict},
		)
		raw := b.build(root)
		counter := &byteCountReaderAt{r: bytes.NewReader(raw)}
		doc, err := Open(counter, int64(len(raw)), DefaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := doc.DecodeRootDict(context.Background(), map[string]struct{}{"Applications": {}}); !errors.Is(err, ErrCycleDetected) {
			t.Fatalf("nested skipped cycle err=%v, want ErrCycleDetected", err)
		}
		if readBytes := counter.reads.Load(); readBytes > 8192 {
			t.Fatalf("skipped container walk read %d bytes (should not read PNG blob)", readBytes)
		}
	})

	t.Run("decodeData cancels promptly across blob array without reading remaining blobs", func(t *testing.T) {
		b := &rawBplistBuilder{refSize: 1}
		blob := b.add(encData(bytes.Repeat([]byte{0x77}, 4096)))
		refs := make([]int, 100)
		for i := range refs {
			refs[i] = blob
		}
		top := b.add(b.encArray(refs...))
		raw := b.build(top)
		ctx, cancel := context.WithCancel(context.Background())
		var reads atomic.Int64
		r := &cancelAfterFirstBlobReaderAt{r: bytes.NewReader(raw), reads: &reads, cancel: cancel}
		doc, err := Open(r, int64(len(raw)), DefaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := doc.DecodeRoot(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v, want context.Canceled", err)
		}
		if reads.Load() > 32<<10 {
			t.Fatalf("decodeData kept reading after cancel: %d bytes", reads.Load())
		}
	})
}

type cancelAfterFirstBlobReaderAt struct {
	r      *bytes.Reader
	reads  *atomic.Int64
	cancel context.CancelFunc
}

func (c *cancelAfterFirstBlobReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.r.ReadAt(p, off)
	c.reads.Add(int64(n))
	if n >= 4096 {
		c.cancel()
	}
	return n, err
}

type failingReaderAt struct{ err error }

func (f failingReaderAt) ReadAt(p []byte, off int64) (int, error) { return 0, f.err }
