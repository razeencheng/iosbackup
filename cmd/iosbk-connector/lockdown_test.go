package main

import (
	"encoding/base64"
	"errors"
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

	records, err := readPairRecords([]string{"AAAA1111BBBB2222CCCC3333", "SystemConfiguration"})
	if err != nil {
		t.Fatalf("readPairRecords: %v", err)
	}
	if len(records) != 1 || records[0].UDID != "AAAA1111BBBB2222CCCC3333" || string(records[0].Plist) != "wanted" {
		t.Fatalf("unexpected records: %+v", records)
	}
	records, err = readPairRecords([]string{"aaaa1111bbbb2222cccc3333"})
	if err != nil || len(records) != 1 {
		t.Fatalf("case-insensitive lookup failed: %v %d", err, len(records))
	}
	records, _ = readPairRecords([]string{"ZZZZ9999YYYY8888XXXX7777"})
	if len(records) != 0 {
		t.Fatalf("unexpected unrequested record: %+v", records)
	}
}

func TestReadPairRecordsMissingDirIsQuiet(t *testing.T) {
	orig := lockdownDirsFn
	lockdownDirsFn = func() []string { return []string{filepath.Join(t.TempDir(), "nope")} }
	defer func() { lockdownDirsFn = orig }()

	records, err := readPairRecords([]string{"AAAA1111BBBB2222CCCC3333"})
	if err != nil || len(records) != 0 {
		t.Fatalf("missing dir should be quiet: records=%v err=%v", records, err)
	}
}

func TestPermissionExplainUsesConnectorCommandAndFreshCode(t *testing.T) {
	msg := permissionExplain(errors.New("permission denied"), []string{"/var/db/lockdown"}).Error()
	if strings.Contains(msg, "iosbk-assistant") || strings.Contains(msg, "./iosbk") {
		t.Fatalf("permission guidance retains stale binary reference: %s", msg)
	}
	if !strings.Contains(msg, "new pairing code") {
		t.Fatalf("permission guidance should instruct user to generate a new pairing code: %s", msg)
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
