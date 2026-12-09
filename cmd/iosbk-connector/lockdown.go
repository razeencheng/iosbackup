package main

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	lockdownDirsFn   = lockdownDirs
	executablePathFn = os.Executable
)

const (
	usbmuxVersionPlist  uint32 = 1
	usbmuxMessagePlist  uint32 = 8
	usbmuxMaxRespBytes  uint32 = 1 << 20
	usbmuxResultNoEntry int    = 2 // ENOENT：本地 usbmuxd 尚无该设备配对记录
)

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

// pairRecordLookup 按 UDID 拆分查询结果，避免同批请求中部分命中时未命中的 UDID 卡在待回传状态。
type pairRecordLookup struct {
	Found            []pairRecordFile
	Missing          []string
	PermissionDenied []string
	PermissionErr    error
}

type muxerPairRecordStatus uint8

const (
	muxerPairRecordUnsupported muxerPairRecordStatus = iota
	muxerPairRecordFound
	muxerPairRecordMissing
)

// readPairRecordsWithMuxer 优先通过本机 usbmuxd/AMDS 的 ReadPairRecord RPC 获取配对记录：
// 无需 sudo、Full Disk Access 或管理员 PowerShell，在 macOS/Windows/Linux 上一致生效；
// 仅当未提供 muxer 地址或对端不支持该 RPC 时回退到磁盘 lockdown 目录读取。
func readPairRecordsWithMuxer(muxerAddr string, udids []string) pairRecordLookup {
	var res pairRecordLookup
	if len(udids) == 0 {
		return res
	}
	if muxerAddr == "" {
		return readPairRecords(udids)
	}

	seen := make(map[string]bool, len(udids))
	var fallback []string
	for _, u := range udids {
		if u == "" || strings.EqualFold(u, "SystemConfiguration") {
			continue
		}
		key := strings.ToUpper(u)
		if seen[key] {
			continue
		}
		seen[key] = true

		data, status := queryUSBMuxPairRecord(muxerAddr, u)
		if status == muxerPairRecordMissing && key != u {
			data, status = queryUSBMuxPairRecord(muxerAddr, key)
		}
		switch status {
		case muxerPairRecordFound:
			res.Found = append(res.Found, pairRecordFile{UDID: u, Plist: data})
		case muxerPairRecordMissing:
			res.Missing = append(res.Missing, u)
		default:
			fallback = append(fallback, u)
		}
	}

	if len(fallback) > 0 {
		disk := readPairRecords(fallback)
		res.Found = append(res.Found, disk.Found...)
		res.Missing = append(res.Missing, disk.Missing...)
		res.PermissionDenied = append(res.PermissionDenied, disk.PermissionDenied...)
		res.PermissionErr = disk.PermissionErr
	}
	sort.Slice(res.Found, func(i, j int) bool { return res.Found[i].UDID < res.Found[j].UDID })
	return res
}

func queryUSBMuxPairRecord(muxerAddr, pairRecordID string) ([]byte, muxerPairRecordStatus) {
	conn, err := dialMuxer(muxerAddr)
	if err != nil {
		return nil, muxerPairRecordUnsupported
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	var escaped bytes.Buffer
	if err := xml.EscapeText(&escaped, []byte(pairRecordID)); err != nil {
		return nil, muxerPairRecordUnsupported
	}
	body := []byte("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n" +
		"<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n" +
		"<plist version=\"1.0\"><dict>" +
		"<key>ClientVersionString</key><string>iosbk-connector</string>" +
		"<key>MessageType</key><string>ReadPairRecord</string>" +
		"<key>PairRecordID</key><string>" + escaped.String() + "</string>" +
		"<key>ProgName</key><string>iosbk-connector</string>" +
		"</dict></plist>")

	req := make([]byte, 16+len(body))
	binary.LittleEndian.PutUint32(req[0:4], uint32(len(req)))
	binary.LittleEndian.PutUint32(req[4:8], usbmuxVersionPlist)
	binary.LittleEndian.PutUint32(req[8:12], usbmuxMessagePlist)
	binary.LittleEndian.PutUint32(req[12:16], 1)
	copy(req[16:], body)
	if _, err := conn.Write(req); err != nil {
		return nil, muxerPairRecordUnsupported
	}

	var hdr [16]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return nil, muxerPairRecordUnsupported
	}
	totalLen := binary.LittleEndian.Uint32(hdr[0:4])
	version := binary.LittleEndian.Uint32(hdr[4:8])
	msgType := binary.LittleEndian.Uint32(hdr[8:12])
	if version != usbmuxVersionPlist || msgType != usbmuxMessagePlist || totalLen < 16 || totalLen > usbmuxMaxRespBytes {
		return nil, muxerPairRecordUnsupported
	}
	resp := make([]byte, totalLen-16)
	if _, err := io.ReadFull(conn, resp); err != nil {
		return nil, muxerPairRecordUnsupported
	}
	return parseUSBMuxPairRecordResponse(resp)
}

func parseUSBMuxPairRecordResponse(raw []byte) ([]byte, muxerPairRecordStatus) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	dec.Strict = true
	dec.Entity = map[string]string{}

	var stack []string
	var currentKey string
	var inKey bool
	var keyBuf strings.Builder
	var valueTag string
	var valueBuf strings.Builder

	var pairRecordB64 string
	var msgType string
	var resultNum int
	var hasResultNum bool

	for {
		tok, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, muxerPairRecordUnsupported
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name := t.Name.Local
			depth := len(stack)
			if depth == 2 && stack[0] == "plist" && stack[1] == "dict" {
				if name == "key" {
					inKey = true
					keyBuf.Reset()
				} else if currentKey != "" {
					valueTag = name
					valueBuf.Reset()
				}
			}
			stack = append(stack, name)
		case xml.CharData:
			if inKey && len(stack) == 3 {
				keyBuf.Write(t)
			} else if valueTag != "" && len(stack) == 3 {
				valueBuf.Write(t)
			}
		case xml.EndElement:
			if len(stack) == 3 && inKey && t.Name.Local == "key" {
				inKey = false
				currentKey = strings.TrimSpace(keyBuf.String())
			} else if len(stack) == 3 && valueTag != "" && t.Name.Local == valueTag {
				val := valueBuf.String()
				switch currentKey {
				case "PairRecordData":
					if valueTag == "data" {
						pairRecordB64 = val
					}
				case "MessageType":
					if valueTag == "string" {
						msgType = strings.TrimSpace(val)
					}
				case "Number":
					if valueTag == "integer" {
						if n, convErr := strconv.Atoi(strings.TrimSpace(val)); convErr == nil {
							resultNum = n
							hasResultNum = true
						}
					}
				}
				currentKey = ""
				valueTag = ""
			}
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}

	if pairRecordB64 != "" {
		cleaned := strings.Map(func(r rune) rune {
			switch r {
			case ' ', '\t', '\r', '\n':
				return -1
			default:
				return r
			}
		}, pairRecordB64)
		decoded, err := base64.StdEncoding.DecodeString(cleaned)
		if err == nil && len(decoded) > 0 {
			return decoded, muxerPairRecordFound
		}
	}
	if msgType == "Result" && hasResultNum && resultNum == usbmuxResultNoEntry {
		return nil, muxerPairRecordMissing
	}
	return nil, muxerPairRecordUnsupported
}

func readPairRecords(udids []string) pairRecordLookup {
	var res pairRecordLookup
	if len(udids) == 0 {
		return res
	}
	wanted := make(map[string]string, len(udids))
	var order []string
	for _, u := range udids {
		if u == "" || strings.EqualFold(u, "SystemConfiguration") {
			continue
		}
		key := strings.ToUpper(u)
		if _, exists := wanted[key]; !exists {
			wanted[key] = u
			order = append(order, key)
		}
	}
	if len(order) == 0 {
		return res
	}

	foundSet := make(map[string]bool, len(order))
	permBlocked := make(map[string]bool)
	var dirPermErr error
	var filePermErr error
	var searched []string

	for _, dir := range lockdownDirsFn() {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if errors.Is(err, os.ErrPermission) {
				if dirPermErr == nil {
					dirPermErr = fmt.Errorf("%s: %w", dir, err)
				}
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
			if strings.EqualFold(udid, "SystemConfiguration") {
				continue
			}
			key := strings.ToUpper(udid)
			if _, ok := wanted[key]; !ok || foundSet[key] {
				continue
			}
			data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			if err != nil {
				if errors.Is(err, os.ErrPermission) {
					if filePermErr == nil {
						filePermErr = fmt.Errorf("%s: %w", filepath.Join(dir, entry.Name()), err)
					}
					permBlocked[key] = true
				}
				continue
			}
			res.Found = append(res.Found, pairRecordFile{UDID: udid, Plist: data})
			foundSet[key] = true
			delete(permBlocked, key)
		}
	}
	sort.Slice(res.Found, func(i, j int) bool { return res.Found[i].UDID < res.Found[j].UDID })

	for _, key := range order {
		if foundSet[key] {
			continue
		}
		if permBlocked[key] || dirPermErr != nil {
			res.PermissionDenied = append(res.PermissionDenied, wanted[key])
		} else {
			res.Missing = append(res.Missing, wanted[key])
		}
	}
	if len(res.PermissionDenied) > 0 {
		permErr := filePermErr
		if permErr == nil {
			permErr = dirPermErr
		}
		res.PermissionErr = permissionExplain(permErr, searched)
	}
	return res
}

func shellQuoteArg(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '/' || c == '.' || c == '_' || c == '-' || c == ':') {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func permissionExplain(err error, dirs []string) error {
	dirList := strings.Join(dirs, ", ")
	switch runtime.GOOS {
	case "darwin":
		exe := "iosbk-connector"
		if p, exeErr := executablePathFn(); exeErr == nil && p != "" {
			exe = p
		}
		return fmt.Errorf("cannot read pairing records in %s (%v).\n"+
			"macOS restricts /var/db/lockdown to root and Full Disk Access. Generate a new pairing code on the server page (the previous code was already consumed) and re-run with administrator rights (granting Full Disk Access to your terminal if needed):\n"+
			"  sudo %s connect --server <URL> --code <NEW_CODE>", dirList, err, shellQuoteArg(exe))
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
