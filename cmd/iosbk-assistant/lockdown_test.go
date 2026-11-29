package main

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestReadPairRecordsFiltersUDID 只回传被请求的 UDID，且跳过 SystemConfiguration。
func TestReadPairRecordsFiltersUDID(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("AAAABBBB-1111222233334444.plist", "wanted")
	write("CCCCDDDD-5555666677778888.plist", "other")
	write("SystemConfiguration.plist", "sys")

	// 覆盖平台目录：直接把 lockdownDirs 指向临时目录。
	orig := lockdownDirsFn
	lockdownDirsFn = func() []string { return []string{dir} }
	defer func() { lockdownDirsFn = orig }()

	records, err := readPairRecords([]string{"AAAABBBB-1111222233334444"})
	if err != nil {
		t.Fatalf("readPairRecords: %v", err)
	}
	if len(records) != 1 || records[0].UDID != "AAAABBBB-1111222233334444" || string(records[0].Plist) != "wanted" {
		t.Fatalf("记录筛选错误: %+v", records)
	}
	// UDID 大小写不敏感（iOS 记录常为小写）。
	records, err = readPairRecords([]string{"aaaabbbb-1111222233334444"})
	if err != nil || len(records) != 1 {
		t.Fatalf("大小写不敏感匹配失败: %v %d", err, len(records))
	}
	// 未请求的 UDID 不回传。
	records, _ = readPairRecords([]string{"ZZZZZZZZ-0000000000000000"})
	if len(records) != 0 {
		t.Fatalf("不应回传未请求的记录: %+v", records)
	}
}

// TestReadPairRecordsMissingDirIsQuiet 目录不存在（如未装 usbmuxd）不算错误。
func TestReadPairRecordsMissingDirIsQuiet(t *testing.T) {
	orig := lockdownDirsFn
	lockdownDirsFn = func() []string { return []string{filepath.Join(t.TempDir(), "nope")} }
	defer func() { lockdownDirsFn = orig }()

	records, err := readPairRecords([]string{"AAAABBBB-1111222233334444"})
	if err != nil || len(records) != 0 {
		t.Fatalf("目录缺失应静默: records=%v err=%v", records, err)
	}
}

// TestEncodePairRecord 载荷可被 base64 还原。
func TestEncodePairRecord(t *testing.T) {
	msg := encodePairRecord(pairRecordFile{UDID: "U1", Plist: []byte{0x00, 0x01, 0xff}})
	if msg["op"] != "pair-record" || msg["udid"] != "U1" {
		t.Fatalf("字段错误: %+v", msg)
	}
	raw, err := base64.StdEncoding.DecodeString(msg["plist"].(string))
	if err != nil || string(raw) != string([]byte{0x00, 0x01, 0xff}) {
		t.Fatalf("base64 往返失败: %v %v", raw, err)
	}
}

// TestLockdownDirsPerPlatform 平台目录符合预期（普通用户可读的 Linux 路径优先）。
func TestLockdownDirsPerPlatform(t *testing.T) {
	dirs := lockdownDirs()
	if len(dirs) == 0 {
		t.Fatal("平台目录不能为空")
	}
	switch runtime.GOOS {
	case "linux":
		if dirs[0] != "/var/lib/lockdown" {
			t.Fatalf("linux 目录错误: %v", dirs)
		}
	case "darwin":
		if dirs[0] != "/var/db/lockdown" {
			t.Fatalf("darwin 目录错误: %v", dirs)
		}
	}
}
