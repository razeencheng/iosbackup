package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// ---- 本机 lockdown 配对记录 ----
//
// 经隧道配对时，设备把信任状态记在物理连接方（这台电脑）；NAS 侧因此不会生成
// 记录，拔线后无法用 Wi-Fi 独立握手。做法：把本机已有的 <UDID>.plist 经隧道传给
// NAS，由 NAS 写入自己的 lockdown 目录（证书只认证书本身，不认机器）。
//
// 读取策略：先按普通用户读；只有 macOS 的目录是 root-only，撞权限时返回明确错误，
// 由调用方在控制台说明原因与做法（不静默失败，也不擅自提权）。

// lockdownDirsFn 可注入（测试替换）；生产为 lockdownDirs。
var lockdownDirsFn = lockdownDirs

// lockdownDirs 按平台返回候选目录（首个存在者优先）。
func lockdownDirs() []string {
	switch runtime.GOOS {
	case "darwin":
		return []string{"/var/db/lockdown", "/var/root/Library/Lockdown"}
	case "windows":
		var dirs []string
		if programData := os.Getenv("ProgramData"); programData != "" {
			dirs = append(dirs,
				filepath.Join(programData, "Apple", "Lockdown"),
				filepath.Join(programData, "Apple Computer", "Lockdown"),
			)
		}
		return dirs
	default:
		return []string{"/var/lib/lockdown"}
	}
}

// pairRecordFile 一条配对记录：UDID 与 plist 原始字节。
type pairRecordFile struct {
	UDID  string
	Plist []byte
}

// readPairRecords 读取指定 UDID 的配对记录。返回已找到的记录，以及一条
// 可读的诊断说明（nil 表示没有需要告诉用户的问题）。
func readPairRecords(udids []string) ([]pairRecordFile, error) {
	if len(udids) == 0 {
		return nil, nil
	}
	wanted := make(map[string]bool, len(udids))
	for _, u := range udids {
		wanted[strings.ToUpper(u)] = true
	}
	var records []pairRecordFile
	var permissionErr error
	var searched []string
	for _, dir := range lockdownDirsFn() {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if errors.Is(err, os.ErrPermission) {
				permissionErr = fmt.Errorf("%s: %w", dir, err)
				searched = append(searched, dir)
			}
			continue
		}
		searched = append(searched, dir)
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".plist") {
				continue
			}
			udid := strings.TrimSuffix(entry.Name(), ".plist")
			if udid == "SystemConfiguration" || !wanted[strings.ToUpper(udid)] {
				continue
			}
			data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			if err != nil {
				if errors.Is(err, os.ErrPermission) {
					permissionErr = fmt.Errorf("%s: %w", filepath.Join(dir, entry.Name()), err)
				}
				continue
			}
			records = append(records, pairRecordFile{UDID: udid, Plist: data})
		}
	}
	sort.Slice(records, func(i, j int) bool { return records[i].UDID < records[j].UDID })
	if len(records) == 0 && permissionErr != nil {
		return nil, permissionExplain(permissionErr, searched)
	}
	return records, nil
}

// permissionExplain 把权限错误转成用户能照做的说明。
func permissionExplain(err error, dirs []string) error {
	dirList := strings.Join(dirs, ", ")
	switch runtime.GOOS {
	case "darwin":
		return fmt.Errorf("cannot read the pairing records in %s (%v).\n"+
			"macOS keeps them root-only. Re-run with administrator rights:\n"+
			"  sudo ./iosbk-assistant install --server <URL> --code <CODE>", dirList, err)
	case "windows":
		return fmt.Errorf("cannot read the pairing records in %s (%v).\n"+
			"Run this command from an elevated (Administrator) PowerShell window and retry.", dirList, err)
	default:
		return fmt.Errorf("cannot read the pairing records in %s (%v).\n"+
			"Check that your user can read the usbmuxd lockdown directory, then retry.", dirList, err)
	}
}

// encodePairRecord 控制帧里的记录载荷（base64 避免 JSON 二进制问题）。
func encodePairRecord(rec pairRecordFile) map[string]any {
	return map[string]any{
		"op":    "pair-record",
		"udid":  rec.UDID,
		"plist": base64.StdEncoding.EncodeToString(rec.Plist),
	}
}
