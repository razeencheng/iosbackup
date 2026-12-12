package main

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestReadPairRecordsFiltersUDIDAndSkipsSystemConfiguration(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("AAAA1111BBBB2222CCCC3333.plist", "wanted")
	write("DDDD4444EEEE5555FFFF6666.plist", "other")
	write("SystemConfiguration.plist", "sys")

	orig := lockdownDirsFn
	lockdownDirsFn = func() []string { return []string{dir} }
	defer func() { lockdownDirsFn = orig }()

	res := readPairRecords([]string{"AAAA1111BBBB2222CCCC3333", "SystemConfiguration"})
	if res.PermissionErr != nil {
		t.Fatalf("readPairRecords: %v", res.PermissionErr)
	}
	if len(res.Found) != 1 || res.Found[0].UDID != "AAAA1111BBBB2222CCCC3333" || string(res.Found[0].Plist) != "wanted" {
		t.Fatalf("unexpected records: %+v", res.Found)
	}
	if len(res.Missing) != 0 {
		t.Fatalf("unexpected missing: %+v", res.Missing)
	}

	res = readPairRecords([]string{"aaaa1111bbbb2222cccc3333"})
	if res.PermissionErr != nil || len(res.Found) != 1 || len(res.Missing) != 0 {
		t.Fatalf("case-insensitive lookup failed: %+v", res)
	}

	res = readPairRecords([]string{"ZZZZ9999YYYY8888XXXX7777"})
	if len(res.Found) != 0 || len(res.Missing) != 1 || res.Missing[0] != "ZZZZ9999YYYY8888XXXX7777" {
		t.Fatalf("expected missing UDID, got %+v", res)
	}

	res = readPairRecords([]string{"AAAA1111BBBB2222CCCC3333", "ZZZZ9999YYYY8888XXXX7777"})
	if len(res.Found) != 1 || len(res.Missing) != 1 || res.Missing[0] != "ZZZZ9999YYYY8888XXXX7777" {
		t.Fatalf("partial batch mismatch: %+v", res)
	}
}

func TestReadPairRecordsMissingDirIsQuiet(t *testing.T) {
	orig := lockdownDirsFn
	lockdownDirsFn = func() []string { return []string{filepath.Join(t.TempDir(), "nope")} }
	defer func() { lockdownDirsFn = orig }()

	res := readPairRecords([]string{"AAAA1111BBBB2222CCCC3333"})
	if res.PermissionErr != nil || len(res.Found) != 0 || len(res.Missing) != 1 {
		t.Fatalf("missing dir should be quiet and mark missing: %+v", res)
	}
}

func TestPermissionExplainUsesConnectorCommandAndFreshCode(t *testing.T) {
	origExe := executablePathFn
	executablePathFn = func() (string, error) { return "/opt/local/bin/iosbk-connector", nil }
	defer func() { executablePathFn = origExe }()

	msg := permissionExplain(errors.New("permission denied"), []string{"/var/db/lockdown"}).Error()
	if strings.Contains(msg, "iosbk-assistant") || strings.Contains(msg, "./iosbk") {
		t.Fatalf("permission guidance retains stale binary reference: %s", msg)
	}
	if !strings.Contains(msg, "new pairing code") {
		t.Fatalf("permission guidance should instruct user to generate a new pairing code: %s", msg)
	}
	if runtime.GOOS == "darwin" && !strings.Contains(msg, "sudo /opt/local/bin/iosbk-connector connect") {
		t.Fatalf("darwin guidance should use absolute binary path under sudo: %s", msg)
	}

	if got := shellQuoteArg("/opt/my tools/iosbk-connector"); got != "'/opt/my tools/iosbk-connector'" {
		t.Fatalf("shellQuoteArg spaces: got %q", got)
	}
}

func TestEncodePairRecord(t *testing.T) {
	msg := encodePairRecord(pairRecordFile{UDID: "U1", Plist: []byte{0x00, 0x01, 0xff}})
	if msg["op"] != "pair-record" || msg["udid"] != "U1" {
		t.Fatalf("unexpected encoded message: %+v", msg)
	}
	raw, err := base64.StdEncoding.DecodeString(msg["plist"].(string))
	if err != nil || string(raw) != string([]byte{0x00, 0x01, 0xff}) {
		t.Fatalf("base64 round-trip failed: %v %v", raw, err)
	}
}

func TestLockdownDirsPerPlatform(t *testing.T) {
	dirs := lockdownDirs()
	if len(dirs) == 0 {
		t.Fatal("lockdownDirs must not be empty")
	}
	switch runtime.GOOS {
	case "linux":
		if dirs[0] != "/var/lib/lockdown" {
			t.Fatalf("linux dir=%v", dirs)
		}
	case "darwin":
		if dirs[0] != "/var/db/lockdown" {
			t.Fatalf("darwin dir=%v", dirs)
		}
	}
}

func TestReadPairRecordsWithMuxerRPCFoundAndMissing(t *testing.T) {
	wantPlist := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>HostID</key><string>MUX-HOST</string></dict></plist>`
	wantB64 := base64.StdEncoding.EncodeToString([]byte(wantPlist))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var hdr [16]byte
				if _, err := io.ReadFull(c, hdr[:]); err != nil {
					return
				}
				total := binary.LittleEndian.Uint32(hdr[0:4])
				body := make([]byte, total-16)
				if _, err := io.ReadFull(c, body); err != nil {
					return
				}
				var respBody string
				if strings.Contains(string(body), "MUX-UDID-1") {
					respBody = `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>PairRecordData</key><data>` + "\n\t" + wantB64 + "\n\t" + `</data></dict></plist>`
				} else {
					respBody = `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>MessageType</key><string>Result</string><key>Number</key><integer>2</integer></dict></plist>`
				}
				out := make([]byte, 16+len(respBody))
				binary.LittleEndian.PutUint32(out[0:4], uint32(len(out)))
				binary.LittleEndian.PutUint32(out[4:8], usbmuxVersionPlist)
				binary.LittleEndian.PutUint32(out[8:12], usbmuxMessagePlist)
				binary.LittleEndian.PutUint32(out[12:16], 1)
				copy(out[16:], respBody)
				_, _ = c.Write(out)
			}(c)
		}
	}()

	// 即使磁盘目录完全不可读，经 usbmuxd ReadPairRecord RPC 应直接成功且不触发权限误报。
	orig := lockdownDirsFn
	lockdownDirsFn = func() []string { return []string{"/nonexistent-locked-dir"} }
	defer func() { lockdownDirsFn = orig }()

	res := readPairRecordsWithMuxer("tcp://"+ln.Addr().String(), []string{"MUX-UDID-1", "MUX-MISSING-2", "SystemConfiguration"})
	if res.PermissionErr != nil || len(res.PermissionDenied) != 0 {
		t.Fatalf("muxer RPC should not report disk permission errors: %+v", res)
	}
	if len(res.Found) != 1 || res.Found[0].UDID != "MUX-UDID-1" || string(res.Found[0].Plist) != wantPlist {
		t.Fatalf("unexpected Found: %+v", res.Found)
	}
	if len(res.Missing) != 1 || res.Missing[0] != "MUX-MISSING-2" {
		t.Fatalf("unexpected Missing: %+v", res.Missing)
	}
}
