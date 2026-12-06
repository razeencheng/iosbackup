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

var lockdownDirsFn = lockdownDirs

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

type pairRecordFile struct {
	UDID  string
	Plist []byte
}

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
			if strings.EqualFold(udid, "SystemConfiguration") || !wanted[strings.ToUpper(udid)] {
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

func permissionExplain(err error, dirs []string) error {
	dirList := strings.Join(dirs, ", ")
	switch runtime.GOOS {
	case "darwin":
		return fmt.Errorf("cannot read pairing records in %s (%v).\n"+
			"macOS keeps them root-only. Generate a new pairing code on the server page (the previous code was already consumed) and re-run with administrator rights:\n"+
			"  sudo iosbk-connector connect --server <URL> --code <NEW_CODE>", dirList, err)
	case "windows":
		return fmt.Errorf("cannot read pairing records in %s (%v).\n"+
			"Generate a new pairing code on the server page and run the command from an elevated (Administrator) PowerShell window.", dirList, err)
	default:
		return fmt.Errorf("cannot read pairing records in %s (%v).\n"+
			"Ensure your user can read the usbmuxd lockdown directory, generate a new pairing code, and retry.", dirList, err)
	}
}

func encodePairRecord(rec pairRecordFile) map[string]any {
	return map[string]any{
		"op":    "pair-record",
		"udid":  rec.UDID,
		"plist": base64.StdEncoding.EncodeToString(rec.Plist),
	}
}
