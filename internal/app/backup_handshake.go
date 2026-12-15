package app

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
)

const (
	backupHandshakeDiagPrefix       = "IOSBK_BACKUP_DIAG"
	maxBackupHandshakeDiagLineBytes = 512
)

type backupHandshakeEvent struct {
	stage           string
	domain          string
	result          string
	code            int32
	hasSSLRequested bool
	sslRequested    int
	hasDLVersion    bool
	dlMajor         uint64
	dlMinor         uint64
	hasElapsedMS    bool
	elapsedMS       uint64
}

// backupHandshakeDiagnostics 聚合单次备份命令的分阶段握手诊断记录（STDERR 内部信号）。
// 只保存白名单内的枚举值与整数，绝不留存原始输出或敏感字段，也不影响看门狗活跃判定。
type backupHandshakeDiagnostics struct {
	mu               sync.Mutex
	completed        bool
	hasSSLRequested  bool
	sslRequested     int
	hasDLVersion     bool
	dlMajor          uint64
	dlMinor          uint64
	hasTLSError      bool
	tlsError         backupHandshakeEvent
	hasPrimaryError  bool
	primaryError     backupHandshakeEvent
	hasWrapperError  bool
	wrapperError     backupHandshakeEvent
	hasAdvisoryError bool
	advisoryError    backupHandshakeEvent
	hasOpenInner     bool
	openInner        backupHandshakeEvent
	hasOpenWrapper   bool
	openWrapper      backupHandshakeEvent
}

func newBackupHandshakeDiagnostics() *backupHandshakeDiagnostics {
	return &backupHandshakeDiagnostics{}
}

// observe 消费来自 STDERR 的 IOSBK_BACKUP_DIAG 行。
// 凡 STDERR 以 IOSBK_BACKUP_DIAG 开头（即便格式错误、超长或未知版本）一律返回 true，
// 防止内部信号进入普通日志或触发看门狗活跃更新；STDOUT 出现的同类文本一律忽略。
func (d *backupHandshakeDiagnostics) observe(line, stream string) bool {
	if stream != "STDERR" {
		return false
	}
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, backupHandshakeDiagPrefix) {
		return false
	}
	if len(trimmed) > maxBackupHandshakeDiagLineBytes {
		return true
	}
	ev, ok := parseBackupHandshakeDiagLine(trimmed)
	if !ok {
		return true
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if ev.hasSSLRequested {
		d.hasSSLRequested = true
		d.sslRequested = ev.sslRequested
	}
	if ev.hasDLVersion {
		d.hasDLVersion = true
		d.dlMajor = ev.dlMajor
		d.dlMinor = ev.dlMinor
	}
	if ev.stage == "mobilebackup2_hello" && ev.result == "ok" {
		d.completed = true
	}

	if isHandshakeWrapperStage(ev.stage) {
		if ev.result == "begin" {
			d.openWrapper = ev
			d.hasOpenWrapper = true
		} else {
			if d.hasOpenWrapper && d.openWrapper.stage == ev.stage {
				d.hasOpenWrapper = false
			}
			d.hasOpenInner = false
		}
	} else {
		if ev.result == "begin" {
			d.openInner = ev
			d.hasOpenInner = true
		} else if d.hasOpenInner && d.openInner.stage == ev.stage {
			d.hasOpenInner = false
		}
	}

	if ev.result == "error" {
		switch {
		case ev.stage == "service_tls":
			if !d.hasTLSError {
				d.hasTLSError = true
				d.tlsError = ev
			}
		case isHandshakeWrapperStage(ev.stage):
			if !d.hasWrapperError {
				d.hasWrapperError = true
				d.wrapperError = ev
			}
		case isHandshakeAdvisoryStage(ev.stage):
			if !d.hasAdvisoryError {
				d.hasAdvisoryError = true
				d.advisoryError = ev
			}
		default:
			if !d.hasPrimaryError {
				d.hasPrimaryError = true
				d.primaryError = ev
			}
		}
	}

	return true
}

// failureLogLine 在命令失败且握手未完成时输出单条英文结构化汇总事件。
// 优先报告最内层根因阶段；若 TLS 曾报错但未立即中断，则附带 tls_code=...。
func (d *backupHandshakeDiagnostics) failureLogLine() (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.completed {
		return "", false
	}

	var selected backupHandshakeEvent
	var resultLabel string
	switch {
	case d.hasPrimaryError:
		selected = d.primaryError
		resultLabel = "error"
	case d.hasWrapperError:
		selected = d.wrapperError
		resultLabel = "error"
	case d.hasOpenInner:
		selected = d.openInner
		resultLabel = "incomplete"
	case d.hasOpenWrapper:
		selected = d.openWrapper
		resultLabel = "incomplete"
	case d.hasTLSError:
		selected = d.tlsError
		resultLabel = "error"
	case d.hasAdvisoryError:
		selected = d.advisoryError
		resultLabel = "error"
	default:
		return "", false
	}

	var b strings.Builder
	fmt.Fprintf(&b, "event=backup.handshake_failed stage=%s domain=%s result=%s code=%d",
		selected.stage, selected.domain, resultLabel, selected.code)
	if d.hasSSLRequested {
		fmt.Fprintf(&b, " ssl_requested=%d", d.sslRequested)
	}
	if d.hasTLSError && selected.stage != "service_tls" {
		fmt.Fprintf(&b, " tls_code=%d", d.tlsError.code)
	}
	if d.hasDLVersion {
		fmt.Fprintf(&b, " dl_version=%d.%d", d.dlMajor, d.dlMinor)
	}
	if resultLabel != "incomplete" && selected.hasElapsedMS {
		fmt.Fprintf(&b, " elapsed_ms=%d", selected.elapsedMS)
	}
	return b.String(), true
}

const (
	diagKeyV uint16 = 1 << iota
	diagKeyStage
	diagKeyDomain
	diagKeyResult
	diagKeyCode
	diagKeySSLRequested
	diagKeyDLMajor
	diagKeyDLMinor
	diagKeyElapsedMS
)

const diagRequiredKeys = diagKeyV | diagKeyStage | diagKeyDomain | diagKeyResult | diagKeyCode

func parseBackupHandshakeDiagLine(trimmed string) (backupHandshakeEvent, bool) {
	fields := strings.Fields(trimmed)
	if len(fields) < 2 || fields[0] != backupHandshakeDiagPrefix {
		return backupHandshakeEvent{}, false
	}

	var ev backupHandshakeEvent
	var seen uint16
	for _, token := range fields[1:] {
		k, v, ok := strings.Cut(token, "=")
		if !ok || k == "" || v == "" {
			return backupHandshakeEvent{}, false
		}
		switch k {
		case "v":
			if seen&diagKeyV != 0 || v != "1" {
				return backupHandshakeEvent{}, false
			}
			seen |= diagKeyV
		case "stage":
			stage, valid := canonicalHandshakeStage(v)
			if seen&diagKeyStage != 0 || !valid {
				return backupHandshakeEvent{}, false
			}
			seen |= diagKeyStage
			ev.stage = stage
		case "domain":
			domain, valid := canonicalHandshakeDomain(v)
			if seen&diagKeyDomain != 0 || !valid {
				return backupHandshakeEvent{}, false
			}
			seen |= diagKeyDomain
			ev.domain = domain
		case "result":
			res, valid := canonicalHandshakeResult(v)
			if seen&diagKeyResult != 0 || !valid {
				return backupHandshakeEvent{}, false
			}
			seen |= diagKeyResult
			ev.result = res
		case "code":
			code, valid := parseDiagInt32(v)
			if seen&diagKeyCode != 0 || !valid {
				return backupHandshakeEvent{}, false
			}
			seen |= diagKeyCode
			ev.code = code
		case "ssl_requested":
			if seen&diagKeySSLRequested != 0 || (v != "0" && v != "1") {
				return backupHandshakeEvent{}, false
			}
			seen |= diagKeySSLRequested
			ev.hasSSLRequested = true
			if v == "1" {
				ev.sslRequested = 1
			}
		case "dl_major":
			major, valid := parseDiagUint64(v)
			if seen&diagKeyDLMajor != 0 || !valid {
				return backupHandshakeEvent{}, false
			}
			seen |= diagKeyDLMajor
			ev.dlMajor = major
		case "dl_minor":
			minor, valid := parseDiagUint64(v)
			if seen&diagKeyDLMinor != 0 || !valid {
				return backupHandshakeEvent{}, false
			}
			seen |= diagKeyDLMinor
			ev.dlMinor = minor
		case "elapsed_ms":
			ms, valid := parseDiagUint64(v)
			if seen&diagKeyElapsedMS != 0 || !valid {
				return backupHandshakeEvent{}, false
			}
			seen |= diagKeyElapsedMS
			ev.hasElapsedMS = true
			ev.elapsedMS = ms
		default:
			return backupHandshakeEvent{}, false
		}
	}

	if seen&diagRequiredKeys != diagRequiredKeys {
		return backupHandshakeEvent{}, false
	}

	hasMajor := seen&diagKeyDLMajor != 0
	hasMinor := seen&diagKeyDLMinor != 0
	if hasMajor != hasMinor {
		return backupHandshakeEvent{}, false
	}
	if hasMajor {
		if ev.stage != "device_link_version" {
			return backupHandshakeEvent{}, false
		}
		ev.hasDLVersion = true
	}

	if ev.result == "begin" && (ev.code != 0 || ev.hasElapsedMS || ev.hasDLVersion) {
		return backupHandshakeEvent{}, false
	}
	if ev.result == "ok" && ev.code != 0 {
		return backupHandshakeEvent{}, false
	}
	return ev, true
}

func canonicalHandshakeStage(raw string) (string, bool) {
	switch raw {
	case "lockdown_session":
		return "lockdown_session", true
	case "notification_proxy":
		return "notification_proxy", true
	case "afc_init":
		return "afc_init", true
	case "start_service":
		return "start_service", true
	case "lockdown_release":
		return "lockdown_release", true
	case "service_connect":
		return "service_connect", true
	case "service_tls":
		return "service_tls", true
	case "device_link_initial_receive":
		return "device_link_initial_receive", true
	case "device_link_version":
		return "device_link_version", true
	case "device_link_reply_send":
		return "device_link_reply_send", true
	case "device_link_ready_receive":
		return "device_link_ready_receive", true
	case "mobilebackup2_client_new":
		return "mobilebackup2_client_new", true
	case "mobilebackup2_hello_send":
		return "mobilebackup2_hello_send", true
	case "mobilebackup2_hello_receive":
		return "mobilebackup2_hello_receive", true
	case "mobilebackup2_hello":
		return "mobilebackup2_hello", true
	default:
		return "", false
	}
}

func canonicalHandshakeDomain(raw string) (string, bool) {
	switch raw {
	case "idevice":
		return "idevice", true
	case "lockdown":
		return "lockdown", true
	case "service":
		return "service", true
	case "plist":
		return "plist", true
	case "dl":
		return "dl", true
	case "mb2":
		return "mb2", true
	case "np":
		return "np", true
	case "afc":
		return "afc", true
	default:
		return "", false
	}
}

func canonicalHandshakeResult(raw string) (string, bool) {
	switch raw {
	case "begin":
		return "begin", true
	case "ok":
		return "ok", true
	case "error":
		return "error", true
	default:
		return "", false
	}
}

func isHandshakeWrapperStage(stage string) bool {
	return stage == "mobilebackup2_client_new" || stage == "mobilebackup2_hello"
}

func isHandshakeAdvisoryStage(stage string) bool {
	return stage == "lockdown_release"
}

func parseDiagInt32(raw string) (int32, bool) {
	if raw == "" || raw[0] == '+' {
		return 0, false
	}
	v, err := strconv.ParseInt(raw, 10, 32)
	if err != nil {
		return 0, false
	}
	return int32(v), true
}

func parseDiagUint64(raw string) (uint64, bool) {
	if raw == "" || raw[0] == '+' {
		return 0, false
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}
