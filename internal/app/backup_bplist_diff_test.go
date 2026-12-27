package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"

	"iosbackup/internal/bplist"
)

// synthBplist builds synthetic bplist00 test fixtures in-process with zero external dependencies.
type synthBplist struct {
	objs [][]byte
	refW uint8
}

func (b *synthBplist) add(raw []byte) int {
	i := len(b.objs)
	b.objs = append(b.objs, raw)
	return i
}

func (b *synthBplist) ref(idx int) []byte {
	w := b.refW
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

func sbLen(hi byte, n uint64) []byte {
	if n < 15 {
		return []byte{(hi << 4) | byte(n)}
	}
	out := []byte{(hi << 4) | 0x0f}
	switch {
	case n <= math.MaxUint8:
		return append(out, 0x10, byte(n))
	case n <= math.MaxUint16:
		return binary.BigEndian.AppendUint16(append(out, 0x11), uint16(n))
	default:
		return binary.BigEndian.AppendUint32(append(out, 0x12), uint32(n))
	}
}

func sbASCII(s string) []byte { return append(sbLen(0x5, uint64(len(s))), []byte(s)...) }
func sbUTF16(s string) []byte {
	u := utf16.Encode([]rune(s))
	raw := make([]byte, len(u)*2)
	for i, c := range u {
		binary.BigEndian.PutUint16(raw[i*2:], c)
	}
	return append(sbLen(0x6, uint64(len(u))), raw...)
}
func sbData(d []byte) []byte { return append(sbLen(0x4, uint64(len(d))), d...) }
func sbBool(v bool) []byte {
	if v {
		return []byte{0x09}
	}
	return []byte{0x08}
}
func sbInt64(v int64) []byte { return binary.BigEndian.AppendUint64([]byte{0x13}, uint64(v)) }
func sbU64(v uint64) []byte {
	return binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64([]byte{0x14}, 0), v)
}
func sbFloat(v float64) []byte {
	return binary.BigEndian.AppendUint64([]byte{0x23}, math.Float64bits(v))
}
func sbDate(t time.Time) []byte {
	secs := float64(t.Unix()-time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC).Unix()) + float64(t.Nanosecond())/1e9
	return binary.BigEndian.AppendUint64([]byte{0x33}, math.Float64bits(secs))
}
func sbUID1(v uint8) []byte { return []byte{0x80, v} }
func (b *synthBplist) arr(refs ...int) []byte {
	out := sbLen(0xa, uint64(len(refs)))
	for _, r := range refs {
		out = append(out, b.ref(r)...)
	}
	return out
}
func (b *synthBplist) dict(pairs ...[2]int) []byte {
	out := sbLen(0xd, uint64(len(pairs)))
	for _, p := range pairs {
		out = append(out, b.ref(p[0])...)
	}
	for _, p := range pairs {
		out = append(out, b.ref(p[1])...)
	}
	return out
}
func (b *synthBplist) build(top int) []byte {
	refW := b.refW
	if refW == 0 {
		refW = 1
	}
	body := []byte("bplist00")
	offsets := make([]uint64, len(b.objs))
	for i, obj := range b.objs {
		offsets[i] = uint64(len(body))
		body = append(body, obj...)
	}
	offPos := uint64(len(body))
	var offW uint8 = 1
	switch {
	case offPos <= math.MaxUint8:
		offW = 1
	case offPos <= math.MaxUint16:
		offW = 2
	case offPos <= math.MaxUint32:
		offW = 4
	default:
		offW = 8
	}
	for _, off := range offsets {
		raw := make([]byte, offW)
		v := off
		for i := int(offW) - 1; i >= 0; i-- {
			raw[i] = byte(v)
			v >>= 8
		}
		body = append(body, raw...)
	}
	var trailer [32]byte
	trailer[6] = offW
	trailer[7] = refW
	binary.BigEndian.PutUint64(trailer[8:16], uint64(len(b.objs)))
	binary.BigEndian.PutUint64(trailer[16:24], uint64(top))
	binary.BigEndian.PutUint64(trailer[24:32], offPos)
	return append(body, trailer[:]...)
}

func assertPlistValuesEqual(t *testing.T, got, want map[string]any) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("map length mismatch: got=%d (%v) want=%d (%v)", len(got), got, len(want), want)
	}
	for k, wv := range want {
		gv, ok := got[k]
		if !ok {
			t.Fatalf("missing key %q", k)
		}
		if wt, ok := wv.(time.Time); ok {
			gt, ok := gv.(time.Time)
			if !ok || !gt.Equal(wt) {
				t.Fatalf("key %q time mismatch: got=%v (%T) want=%v", k, gv, gv, wt)
			}
			continue
		}
		if !reflect.DeepEqual(gv, wv) {
			t.Fatalf("key %q mismatch: got=%#v (%T) want=%#v (%T)", k, gv, gv, wv, wv)
		}
	}
}

// TestBackupBinaryPlistMatchesXMLTypesAndDoesNotInferEncryption verifies 100% Go type parity
// between the default pure-Go bplist00 parser and the XML parser without invoking plistutil.
func TestBackupBinaryPlistMatchesXMLTypesAndDoesNotInferEncryption(t *testing.T) {
	ts := time.Date(2026, 10, 16, 2, 3, 4, 0, time.UTC)
	keybagBytes := []byte("synthetic-keybag-bytes")
	xmlDoc := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>IsEncrypted</key><false/>
  <key>Device Name</key><string>合成设备 &amp; Phone 🚀</string>
  <key>BackupKeyBag</key><data>` + base64.StdEncoding.EncodeToString(keybagBytes) + `</data>
  <key>Last Backup Date</key><date>2026-10-16T02:03:04Z</date>
  <key>NegInt</key><integer>-99</integer>
  <key>PosInt</key><integer>42</integer>
  <key>BigU64</key><integer>18446744073709551615</integer>
  <key>Ratio</key><real>1.25</real>
  <key>SharedA</key><string>reused-value</string>
  <key>SharedB</key><string>reused-value</string>
  <key>Nested</key><array><integer>1</integer><dict><key>CF$UID</key><integer>7</integer></dict></array>
</dict></plist>`

	b := &synthBplist{refW: 1}
	top := b.add(nil)
	shared := b.add(sbASCII("reused-value"))
	nested := b.add(b.arr(b.add(sbInt64(1)), b.add(sbUID1(7))))
	b.objs[top] = b.dict(
		[2]int{b.add(sbASCII("IsEncrypted")), b.add(sbBool(false))},
		[2]int{b.add(sbASCII("Device Name")), b.add(sbUTF16("合成设备 & Phone 🚀"))},
		[2]int{b.add(sbASCII("BackupKeyBag")), b.add(sbData(keybagBytes))},
		[2]int{b.add(sbASCII("Last Backup Date")), b.add(sbDate(ts))},
		[2]int{b.add(sbASCII("NegInt")), b.add(sbInt64(-99))},
		[2]int{b.add(sbASCII("PosInt")), b.add(sbInt64(42))},
		[2]int{b.add(sbASCII("BigU64")), b.add(sbU64(math.MaxUint64))},
		[2]int{b.add(sbASCII("Ratio")), b.add(sbFloat(1.25))},
		[2]int{b.add(sbASCII("SharedA")), shared},
		[2]int{b.add(sbASCII("SharedB")), shared},
		[2]int{b.add(sbASCII("Nested")), nested},
	)
	binDoc := b.build(top)

	xmlVals, err := testPlistLimit.parseBackupPlist(context.Background(), []byte(xmlDoc), nil)
	if err != nil {
		t.Fatalf("XML parse failed: %v", err)
	}
	binVals, err := testPlistLimit.parseBackupPlist(context.Background(), binDoc, nil)
	if err != nil {
		t.Fatalf("pure-Go bplist parse failed: %v", err)
	}
	assertPlistValuesEqual(t, binVals, xmlVals)

	// CRITICAL: BackupKeyBag presence without IsEncrypted key must NOT infer IsEncrypted == true.
	b2 := &synthBplist{refW: 1}
	top2 := b2.add(nil)
	b2.objs[top2] = b2.dict([2]int{b2.add(sbASCII("BackupKeyBag")), b2.add(sbData(keybagBytes))})
	app, dir := indexSourceTestApp(t)
	if err := os.WriteFile(filepath.Join(dir, "Manifest.plist"), b2.build(top2), 0600); err != nil {
		t.Fatal(err)
	}
	src, err := app.resolveBackupIndexSource(context.Background(), "OFFLINE")
	if err != nil {
		t.Fatal(err)
	}
	overview, err := testPlistLimit.readBackupIndexOverview(context.Background(), src, nil)
	if err != nil {
		t.Fatalf("overview failed: %v", err)
	}
	if overview.Encrypted != nil {
		t.Fatalf("IsEncrypted was inferred from BackupKeyBag presence: %v", *overview.Encrypted)
	}
}

// TestBackupBinaryPlistDifferentialWithPlistutil validates byte-for-byte Go result parity
// between the pure-Go bplist00 parser and the installed plistutil -> XML pipeline when
// IOSBK_TEST_PLISTUTIL is provided.
func TestBackupBinaryPlistDifferentialWithPlistutil(t *testing.T) {
	binary := os.Getenv("IOSBK_TEST_PLISTUTIL")
	if binary == "" {
		t.Skip("set IOSBK_TEST_PLISTUTIL to run differential validation against plistutil")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("IOSBK_TEST_PLISTUTIL must be an absolute executable path")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	fixtureXML := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>IsEncrypted</key><true/>
  <key>Device Name</key><string>合成 fixture 🚀 &amp; test</string>
  <key>BackupKeyBag</key><data>AQIDBAUGBwg=</data>
  <key>Date</key><date>2026-10-16T02:03:04Z</date>
  <key>Count</key><integer>-1234567890123</integer>
  <key>BigUnsigned</key><integer>18446744073709551615</integer>
  <key>Version</key><real>3.5</real>
  <key>Items</key><array><string>alpha</string><false/><data></data></array>
</dict></plist>`

	cmd := newExecCmd(ctx, binary, "-f", "bin", "-i", "-", "-o", "-")
	cmd.cmd.Stdin = strings.NewReader(fixtureXML)
	binData, err := cmd.Output()
	if err != nil {
		t.Fatalf("plistutil -f bin failed: %v", err)
	}
	if !bytes.HasPrefix(binData, []byte("bplist00")) {
		t.Fatal("plistutil did not output bplist00")
	}

	gotPureGo, err := testPlistLimit.parseBackupPlist(ctx, binData, nil)
	if err != nil {
		t.Fatalf("pure-Go parseBackupPlist failed: %v", err)
	}
	gotPlistutil, err := testPlistLimit.parseBackupPlist(ctx, binData, func(ctx context.Context, data []byte) ([]byte, error) {
		return testPlistLimit.convertBackupBinaryPlistCommand(ctx, binary, data)
	})
	if err != nil {
		t.Fatalf("plistutil converter parseBackupPlist failed: %v", err)
	}
	assertPlistValuesEqual(t, gotPureGo, gotPlistutil)
}

// TestBackupCheckReadPlistBoundedReaderAtForLargeBinaryAndHonestXML exercises backup_check.go's
// readPlist ReaderAt path on large binary plists while keeping XML limits intact.
func TestBackupCheckReadPlistBoundedReaderAtForLargeBinaryAndHonestXML(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// 1. Large binary Manifest.plist within testPlistLimit (850 KiB Applications icon payload,
	// which would exceed 1 MiB if converted via plistutil base64 XML) MUST succeed via bounded
	// ReaderAt while reading only a few KiB from disk.
	b := &synthBplist{refW: 2}
	top := b.add(nil)
	bigApps := b.add(sbData(bytes.Repeat([]byte{0x89, 'P', 'N', 'G'}, 212<<10))) // ~848 KiB binary (>1.1 MiB as XML!)
	keybag := []byte("synthetic-keybag")
	b.objs[top] = b.dict(
		[2]int{b.add(sbASCII("IsEncrypted")), b.add(sbBool(true))},
		[2]int{b.add(sbASCII("BackupKeyBag")), b.add(sbData(keybag))},
		[2]int{b.add(sbASCII("Applications")), bigApps},
	)
	largeManifest := b.build(top)
	if len(largeManifest) >= int(testPlistLimit) || len(largeManifest) < 800<<10 {
		t.Fatalf("fixture size out of expected window: len=%d limit=%d", len(largeManifest), testPlistLimit)
	}
	if err := os.WriteFile(filepath.Join(dir, "Manifest.plist"), largeManifest, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := testPlistLimit.readPlist(context.Background(), root, "Manifest.plist", nil)
	if err != nil {
		t.Fatalf("large binary Manifest.plist failed under ReaderAt path: %v", err)
	}
	if got["IsEncrypted"] != true || !bytes.Equal(got["BackupKeyBag"].([]byte), keybag) {
		t.Fatalf("unexpected Manifest.plist values: %+v", got)
	}

	// 1b. Binary Manifest.plist exceeding IOSBK_PLIST_MAX_MIB input ceiling MUST consistently
	// return plistLimitError (matching docs/manual/configuration.zh-CN.md and warmWorkFingerprint).
	bTooBig := &synthBplist{refW: 2}
	topTooBig := bTooBig.add(nil)
	bTooBig.objs[topTooBig] = bTooBig.dict(
		[2]int{bTooBig.add(sbASCII("IsEncrypted")), bTooBig.add(sbBool(true))},
		[2]int{bTooBig.add(sbASCII("Applications")), bTooBig.add(sbData(bytes.Repeat([]byte{0x89, 'P', 'N', 'G'}, 300<<10)))},
	)
	if err := os.WriteFile(filepath.Join(dir, "Manifest.plist"), bTooBig.build(topTooBig), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = testPlistLimit.readPlist(context.Background(), root, "Manifest.plist", nil)
	var limitErr *plistLimitError
	if !errors.Is(err, errPlistTooLarge) || !errors.As(err, &limitErr) || limitErr.file != "Manifest.plist" {
		t.Fatalf("over-limit binary Manifest.plist err=%v, want plistLimitError", err)
	}

	// 2. Oversized non-Applications payload in binary Status.plist MUST still trigger plistLimitError.
	bOver := &synthBplist{refW: 2}
	topOver := bOver.add(nil)
	bOver.objs[topOver] = bOver.dict(
		[2]int{bOver.add(sbASCII("SnapshotState")), bOver.add(sbASCII("finished"))},
		[2]int{bOver.add(sbASCII("HugeData")), bOver.add(sbData(bytes.Repeat([]byte{'A'}, int(testPlistLimit)+1024)))},
	)
	if err := os.WriteFile(filepath.Join(dir, "Status.plist"), bOver.build(topOver), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = testPlistLimit.readPlist(context.Background(), root, "Status.plist", nil)
	limitErr = nil
	if !errors.Is(err, errPlistTooLarge) || !errors.As(err, &limitErr) || limitErr.file != "Status.plist" {
		t.Fatalf("oversized binary Status.plist err=%v, want plistLimitError", err)
	}

	// 3. Oversized XML Info.plist honestly keeps its existing bounded limit failure.
	xmlBig := "<plist><dict><key>Device Name</key><string>Phone</string><key>Applications</key><data>" +
		strings.Repeat("YWFh", (int(testPlistLimit)+4096)/4) + "</data></dict></plist>"
	if err := os.WriteFile(filepath.Join(dir, "Info.plist"), []byte(xmlBig), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = testPlistLimit.readPlist(context.Background(), root, "Info.plist", nil)
	limitErr = nil
	if !errors.Is(err, errPlistTooLarge) || !errors.As(err, &limitErr) || limitErr.file != "Info.plist" {
		t.Fatalf("oversized XML Info.plist err=%v, want plistLimitError", err)
	}
}

// TestBackupBinaryPlistManyApplicationsAndContainersLowBudget ensures a realistic iOS 27
// Manifest.plist with 1,500+ Applications and 1,500+ Containers succeeds under the minimum
// 1 MiB IOSBK_PLIST_MAX_MIB budget without charging skipped-node overhead against MaxAllocBytes.
func TestBackupBinaryPlistManyApplicationsAndContainersLowBudget(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	b := &synthBplist{refW: 2}
	top := b.add(nil)
	kBundleID := b.add(sbASCII("CFBundleIdentifier"))
	kPath := b.add(sbASCII("Path"))
	kVer := b.add(sbASCII("CFBundleVersion"))
	vVer := b.add(sbASCII("1.0"))

	const appCount = 1500
	appPairs := make([][2]int, 0, appCount)
	containerPairs := make([][2]int, 0, appCount)
	for i := 0; i < appCount; i++ {
		id := b.add(sbASCII(fmt.Sprintf("com.example.app%04d", i)))
		p := b.add(sbASCII(fmt.Sprintf("/private/var/containers/Bundle/Application/%04d", i)))
		entry := b.add(b.dict([2]int{kBundleID, id}, [2]int{kPath, p}, [2]int{kVer, vVer}))
		appPairs = append(appPairs, [2]int{id, entry})
		containerPairs = append(containerPairs, [2]int{id, entry})
	}
	appsDict := b.add(b.dict(appPairs...))
	containersDict := b.add(b.dict(containerPairs...))
	keybag := []byte("synthetic-keybag-bytes")
	b.objs[top] = b.dict(
		[2]int{b.add(sbASCII("IsEncrypted")), b.add(sbBool(true))},
		[2]int{b.add(sbASCII("BackupKeyBag")), b.add(sbData(keybag))},
		[2]int{b.add(sbASCII("Applications")), appsDict},
		[2]int{b.add(sbASCII("Containers")), containersDict},
	)
	raw := b.build(top)
	if len(raw) >= 1<<20 {
		t.Fatalf("fixture unexpectedly exceeds 1 MiB: %d", len(raw))
	}
	if err := os.WriteFile(filepath.Join(dir, "Manifest.plist"), raw, 0600); err != nil {
		t.Fatal(err)
	}

	const oneMiB = plistReadLimit(1 << 20)
	got, err := oneMiB.readPlist(context.Background(), root, "Manifest.plist", nil)
	if err != nil {
		t.Fatalf("1 MiB readPlist failed on 1500-app Manifest.plist: %v", err)
	}
	if got["IsEncrypted"] != true || !bytes.Equal(got["BackupKeyBag"].([]byte), keybag) {
		t.Fatalf("unexpected decoded Manifest.plist values: %+v", got)
	}
	if _, ok := got["Applications"]; ok {
		t.Fatal("Applications should have been skipped")
	}
	if _, ok := got["Containers"]; ok {
		t.Fatal("Containers should have been skipped")
	}

	// Verify skipped Containers cycle is still caught!
	bCyc := &synthBplist{refW: 1}
	topCyc := bCyc.add(nil)
	bCyc.objs[topCyc] = bCyc.dict(
		[2]int{bCyc.add(sbASCII("IsEncrypted")), bCyc.add(sbBool(false))},
		[2]int{bCyc.add(sbASCII("Containers")), topCyc},
	)
	if err := os.WriteFile(filepath.Join(dir, "Manifest.plist"), bCyc.build(topCyc), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := oneMiB.readPlist(context.Background(), root, "Manifest.plist", nil); !errors.Is(err, errBackupIndexCorrupt) {
		t.Fatalf("cycle inside skipped Containers err=%v, want errBackupIndexCorrupt", err)
	}
}

func TestBackupBinaryPlistAdversarialInputs(t *testing.T) {
	t.Run("cycle rejected as corrupt", func(t *testing.T) {
		b := &synthBplist{refW: 1}
		root := b.add(nil)
		k := b.add(sbASCII("loop"))
		b.objs[root] = b.dict([2]int{k, root})
		if _, err := testPlistLimit.parseBackupPlist(context.Background(), b.build(root), nil); !errors.Is(err, errBackupIndexCorrupt) {
			t.Fatalf("cycle err=%v, want errBackupIndexCorrupt", err)
		}
	})

	t.Run("duplicate keys rejected as corrupt", func(t *testing.T) {
		b := &synthBplist{refW: 1}
		root := b.add(nil)
		k1 := b.add(sbASCII("IsEncrypted"))
		k2 := b.add(sbASCII("IsEncrypted"))
		b.objs[root] = b.dict([2]int{k1, b.add(sbBool(true))}, [2]int{k2, b.add(sbBool(false))})
		if _, err := testPlistLimit.parseBackupPlist(context.Background(), b.build(root), nil); !errors.Is(err, errBackupIndexCorrupt) {
			t.Fatalf("duplicate key err=%v, want errBackupIndexCorrupt", err)
		}
	})

	t.Run("corrupt trailer rejected as corrupt", func(t *testing.T) {
		bad := append([]byte("bplist00"), bytes.Repeat([]byte{0xff}, 40)...)
		if _, err := testPlistLimit.parseBackupPlist(context.Background(), bad, nil); !errors.Is(err, errBackupIndexCorrupt) {
			t.Fatalf("corrupt trailer err=%v, want errBackupIndexCorrupt", err)
		}
	})

	t.Run("nesting depth > 32 rejected as limit", func(t *testing.T) {
		b := &synthBplist{refW: 1}
		cur := b.add(sbInt64(1))
		for i := 0; i < 36; i++ {
			cur = b.add(b.arr(cur))
		}
		root := b.add(b.dict([2]int{b.add(sbASCII("nested")), cur}))
		_, err := testPlistLimit.parseBackupPlist(context.Background(), b.build(root), nil)
		if !errors.Is(err, errBackupIndexLimit) || errors.Is(err, errPlistTooLarge) {
			t.Fatalf("deep nesting err=%v, want errBackupIndexLimit (not errPlistTooLarge)", err)
		}
	})

	t.Run("DAG bomb rejected as size limit", func(t *testing.T) {
		b := &synthBplist{refW: 1}
		blob := b.add(sbData(bytes.Repeat([]byte{0x33}, 128<<10))) // 128 KiB
		refs := make([]int, 20)                                    // 2.5 MiB > 1 MiB testPlistLimit
		for i := range refs {
			refs[i] = blob
		}
		arr := b.add(b.arr(refs...))
		root := b.add(b.dict([2]int{b.add(sbASCII("bomb")), arr}))
		if _, err := testPlistLimit.parseBackupPlist(context.Background(), b.build(root), nil); !errors.Is(err, errPlistTooLarge) {
			t.Fatalf("DAG bomb err=%v, want errPlistTooLarge", err)
		}
	})

	t.Run("out-of-range NSKeyedArchiver UID rejected", func(t *testing.T) {
		b := &synthBplist{refW: 1}
		top := b.add(nil)
		o0 := b.add(sbASCII("$null"))
		arr := b.add(b.arr(o0))
		topDict := b.add(b.dict([2]int{b.add(sbASCII("root")), b.add(sbUID1(9))}))
		b.objs[top] = b.dict(
			[2]int{b.add(sbASCII("$archiver")), b.add(sbASCII("NSKeyedArchiver"))},
			[2]int{b.add(sbASCII("$version")), b.add(sbInt64(100000))},
			[2]int{b.add(sbASCII("$top")), topDict},
			[2]int{b.add(sbASCII("$objects")), arr},
		)
		if _, err := bplist.DecodeMBFile(context.Background(), b.build(top), bplist.DefaultMBFileLimits()); !errors.Is(err, bplist.ErrUIDOutOfRange) {
			t.Fatalf("out-of-range UID err=%v, want bplist.ErrUIDOutOfRange", err)
		}
	})

	t.Run("cancellation honored", func(t *testing.T) {
		b := &synthBplist{refW: 1}
		root := b.add(b.dict([2]int{b.add(sbASCII("IsEncrypted")), b.add(sbBool(false))}))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := testPlistLimit.parseBackupPlist(ctx, b.build(root), nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled err=%v, want context.Canceled", err)
		}
	})

	t.Run("cancellation during final ReadAt is not ignored", func(t *testing.T) {
		b := &synthBplist{refW: 1}
		root := b.add(b.dict([2]int{b.add(sbASCII("Date")), b.add(sbDate(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)))}))
		raw := b.build(root)
		ctx, cancel := context.WithCancel(context.Background())
		r := &cancelAfterOffsetReaderAt{r: bytes.NewReader(raw), cancel: cancel}
		if _, err := testPlistLimit.parseBackupBinaryPlistReaderAt(ctx, r, int64(len(raw)), nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("late ReadAt cancel err=%v, want context.Canceled", err)
		}
	})

	t.Run("skipped Applications cycle rejected by runBackupCheck quick", func(t *testing.T) {
		_, src, dir := checkFixture(t)
		b := &synthBplist{refW: 1}
		top := b.add(nil)
		b.objs[top] = b.dict(
			[2]int{b.add(sbASCII("IsEncrypted")), b.add(sbBool(false))},
			[2]int{b.add(sbASCII("Applications")), top},
		)
		if err := os.WriteFile(filepath.Join(dir, "Manifest.plist"), b.build(top), 0600); err != nil {
			t.Fatal(err)
		}
		got := testPlistLimit.runBackupCheck(context.Background(), src, "quick", nil, nil)
		if got.State != "issues" || got.Reason != "metadata_invalid" || got.MetadataComplete {
			t.Fatalf("root cycle in skipped Applications passed quick check: %+v", got)
		}
	})

	t.Run("underlying ReaderAt EIO maps to unavailable/read_failed not corrupt", func(t *testing.T) {
		_, err := testPlistLimit.parseBackupBinaryPlistReaderAt(context.Background(), errReaderAt{err: syscall.EIO}, 64, nil)
		if errors.Is(err, errBackupIndexCorrupt) {
			t.Fatalf("disk EIO misclassified as corrupt: %v", err)
		}
		state, reason := backupCheckError(err)
		if state != "unavailable" || reason != "read_failed" {
			t.Fatalf("backupCheckError(EIO)=(%s,%s), want (unavailable,read_failed)", state, reason)
		}
	})

	t.Run("CF$UID normalization map expansion charged against limit", func(t *testing.T) {
		b := &synthBplist{refW: 1}
		uidObj := b.add(sbUID1(1))
		refs := make([]int, 10_000)
		for i := range refs {
			refs[i] = uidObj
		}
		arr := b.add(b.arr(refs...))
		root := b.add(b.dict([2]int{b.add(sbASCII("uids")), arr}))
		if _, err := testPlistLimit.parseBackupPlist(context.Background(), b.build(root), nil); !errors.Is(err, errPlistTooLarge) {
			t.Fatalf("UID map fanout err=%v, want errPlistTooLarge", err)
		}
	})

	t.Run("unserializable RFC3339 date year rejected as corrupt (including timezone boundary)", func(t *testing.T) {
		appleEpochUnix := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
		for _, secs := range []float64{
			3e11, // year ~11507
			float64(time.Date(9999, 12, 31, 20, 0, 0, 0, time.UTC).Unix() - appleEpochUnix), // overflows to year 10000 in Asia/Shanghai
		} {
			b := &synthBplist{refW: 1}
			dt := binary.BigEndian.AppendUint64([]byte{0x33}, math.Float64bits(secs))
			root := b.add(b.dict([2]int{b.add(sbASCII("Date")), b.add(dt)}))
			if _, err := testPlistLimit.parseBackupPlist(context.Background(), b.build(root), nil); !errors.Is(err, errBackupIndexCorrupt) {
				t.Fatalf("date secs=%g err=%v, want errBackupIndexCorrupt", secs, err)
			}
		}
	})

	t.Run("CF$UID at depth 32 rejected consistently with XML dict+integer depth 33", func(t *testing.T) {
		b := &synthBplist{refW: 1}
		cur := b.add(sbUID1(1)) // depth 32 -> expands to dict(32)+integer(33)
		for i := 0; i < 30; i++ {
			cur = b.add(b.arr(cur))
		}
		root := b.add(b.dict([2]int{b.add(sbASCII("nested")), cur}))
		_, err := testPlistLimit.parseBackupPlist(context.Background(), b.build(root), nil)
		if !errors.Is(err, errBackupIndexLimit) || errors.Is(err, errPlistTooLarge) {
			t.Fatalf("depth-32 CF$UID err=%v, want errBackupIndexLimit (not errPlistTooLarge)", err)
		}
	})
}

type cancelAfterOffsetReaderAt struct {
	r      *bytes.Reader
	cancel context.CancelFunc
}

func (c *cancelAfterOffsetReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.r.ReadAt(p, off)
	// Cancel once payload bytes past the header are read (while leaving trailer reads clean).
	if off >= 8 && off < c.r.Size()-32 {
		c.cancel()
	}
	return n, err
}

type errReaderAt struct{ err error }

func (e errReaderAt) ReadAt(p []byte, off int64) (int, error) { return 0, e.err }
