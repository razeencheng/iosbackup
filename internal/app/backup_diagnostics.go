package app

import (
	"context"
	"errors"
	"os/exec"
	"strconv"
	"strings"

	"iosbackup/internal/i18n"
)

// errCodeEncryptedBackup 设备在"加密备份缺/错密码"时返回的 ErrorCode（MBErrorDomain 207）。
const errCodeEncryptedBackup = 207

// toolDiagnosticState 汇总同一输出流上的设备诊断证据：
// hasExplicitCode/explicitCode 记录首个显式有符号 "ErrorCode <N>:"，explicitCode207 标记显式 207；
// token207/textEncrypted 记录无显式错误码时的 "MBErrorDomain/207"/"Invalid password" 文本线索；
// genericError 记录普通 stdout 错误行（如 "Error requesting..."/"ERROR: ..."）以保留 detail。
type toolDiagnosticState struct {
	hasExplicitCode bool
	explicitCode    int
	explicitCode207 bool
	token207        bool
	textEncrypted   bool
	genericError    bool
}

func (s toolDiagnosticState) isEncrypted() bool {
	if s.explicitCode207 {
		return true
	}
	if s.hasExplicitCode {
		return false
	}
	return s.token207 || s.textEncrypted
}

func (s toolDiagnosticState) hasExplicitNon207() bool {
	return !s.explicitCode207 && s.hasExplicitCode && s.explicitCode != errCodeEncryptedBackup
}

func (s toolDiagnosticState) hasSignal() bool {
	return s.hasExplicitCode || s.explicitCode207 || s.token207 || s.textEncrypted || s.genericError
}

func (s *toolDiagnosticState) merge(other toolDiagnosticState) {
	// 同一条 idevicebackup2 命令只报告一次最终设备 ErrorCode，锁定首个显式错误码以防续行覆盖。
	if !s.hasExplicitCode && other.hasExplicitCode {
		s.hasExplicitCode = true
		s.explicitCode = other.explicitCode
		s.explicitCode207 = other.explicitCode207
	}
	s.token207 = s.token207 || other.token207
	s.textEncrypted = s.textEncrypted || other.textEncrypted
	s.genericError = s.genericError || other.genericError
}

// stripToolStatusPrefix 去掉 idevicebackup2 诊断行可能带有的 ANSI 转义与 "Status " 前缀。
func stripToolStatusPrefix(line string) string {
	if strings.ContainsRune(line, '\x1b') {
		line = ansiRE.ReplaceAllString(line, "")
	}
	clean := strings.TrimSpace(line)
	if strings.HasPrefix(clean, "Status") {
		rest := clean[len("Status"):]
		if rest != "" && (rest[0] == ' ' || rest[0] == '\t') {
			clean = strings.TrimSpace(rest)
		}
	}
	return clean
}

// stripErrorLabelPrefix 剥离常见错误级别前缀（"ERROR:" / "Error:"），便于检查句首短语。
func stripErrorLabelPrefix(clean string) string {
	for _, prefix := range []string{"ERROR:", "Error:"} {
		if strings.HasPrefix(clean, prefix) {
			return strings.TrimSpace(clean[len(prefix):])
		}
	}
	return clean
}

// parseExplicitDeviceErrorCode 解析诊断行开头的有符号 "ErrorCode <N>:" 或独立行 "ErrorCode <N>"
// （与 idevicebackup2 的 printf("ErrorCode %d: ...") 一致），数字后须紧跟冒号或行尾。
func parseExplicitDeviceErrorCode(clean string) (int, bool) {
	const prefix = "ErrorCode "
	if !strings.HasPrefix(clean, prefix) {
		return 0, false
	}
	rest := clean[len(prefix):]
	pos := 0
	if pos < len(rest) && rest[pos] == '-' {
		pos++
	}
	startDigits := pos
	for pos < len(rest) && rest[pos] >= '0' && rest[pos] <= '9' {
		pos++
	}
	if pos == startDigits || (pos < len(rest) && rest[pos] != ':') {
		return 0, false
	}
	n, err := strconv.Atoi(rest[:pos])
	if err != nil || n == 0 {
		return 0, false
	}
	return n, true
}

func isASCIIUnsignedDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isInvalidPasswordPrefix 匹配以独立短语 "Invalid password" 开头的诊断文本，
// 避免匹配 "Invalid password.txt" 或目录路径中的同名片段。
func isInvalidPasswordPrefix(clean string) bool {
	const prefix = "Invalid password"
	if !strings.HasPrefix(clean, prefix) {
		return false
	}
	if len(clean) == len(prefix) {
		return true
	}
	switch clean[len(prefix)] {
	case ':', ',', ' ', '\t':
		return true
	default:
		return false
	}
}

// containsMBError207 匹配双引号路径外、带左右边界的 "MBErrorDomain/207" 标记，
// 避免误匹配 "MBErrorDomain/2070"、文件扩展名或目录路径（如 "/backups/MBErrorDomain/207"）。
func containsMBError207(s string) bool {
	const token = "MBErrorDomain/207"
	firstQuote, lastQuote := strings.IndexByte(s, '"'), strings.LastIndexByte(s, '"')
	hasQuoteSpan := firstQuote >= 0 && lastQuote > firstQuote
	for offset := 0; offset < len(s); {
		rel := strings.Index(s[offset:], token)
		if rel < 0 {
			return false
		}
		idx := offset + rel
		if hasQuoteSpan && idx >= firstQuote && idx <= lastQuote {
			offset = lastQuote + 1
			continue
		}
		leftOK := idx == 0 || strings.ContainsRune("([ \t:", rune(s[idx-1]))
		rest := s[idx+len(token):]
		rightOK := rest == "" || strings.ContainsRune(")] \t,;", rune(rest[0])) ||
			(rest[0] == '.' && (len(rest) == 1 || rest[1] == ' ' || rest[1] == '\t'))
		if leftOK && rightOK {
			return true
		}
		offset = idx + len(token)
	}
	return false
}

// looksLikeCSVLine 判断含逗号的记录是否符合常见 CSV 清单形态（如 "ok,1"、"file.db,HomeDomain,64"
// 或真机 15 列格式 "deadbeef, cafebabe, 100644, ..., {}"），避免把文件行误判为密码诊断。
func looksLikeCSVLine(clean string) bool {
	if !strings.Contains(clean, ",") {
		return false
	}
	parts := strings.Split(clean, ",")
	last := strings.TrimSpace(parts[len(parts)-1])
	if len(parts) == 2 {
		return !strings.HasPrefix(parts[1], " ") && isASCIIUnsignedDigits(last)
	}
	second := strings.TrimSpace(parts[1])
	if second == "" || strings.ContainsAny(second, " \t") {
		return false
	}
	return isASCIIUnsignedDigits(last) || isASCIIUnsignedDigits(strings.TrimSpace(parts[2]))
}

// isCSVDataRecord 判断一条记录是否具备 CSV 清单数据形态；纯文本警告或 ErrorCode 行返回 false
// 以触发 64 KiB 无损暂存，既不在失败时过早提交 CSV HTTP 200，也不在成功时丢行。
func isCSVDataRecord(record string) bool {
	trimmed := strings.TrimSpace(record)
	if trimmed == "" {
		return false
	}
	if strings.HasPrefix(trimmed, "\"") || strings.ContainsAny(record, "\r\n") {
		return true
	}
	clean := stripToolStatusPrefix(record)
	if _, ok := parseExplicitDeviceErrorCode(clean); ok {
		return false
	}
	return looksLikeCSVLine(clean)
}

// isSkippableProgressRecord 统一判定可跳过的进度/状态行（解析器与在线索引审计共用同一规则）。
func isSkippableProgressRecord(record string) bool {
	clean := strings.TrimSpace(record)
	if clean == "" || strings.Contains(record, ",") {
		return false
	}
	return !classifyStdoutDiagnosticRecord(record).hasSignal() && isProgressLine(clean)
}

// classifyStdoutRecord 按单条记录判断是否为工具诊断行。
// csvMode=true 用于 list 的 CSV stdout；csvMode=false 用于 info 等纯文本 stdout。
func classifyStdoutRecord(record string, csvMode bool) toolDiagnosticState {
	trimmed := strings.TrimSpace(record)
	if trimmed == "" {
		return toolDiagnosticState{}
	}
	if csvMode && (strings.HasPrefix(trimmed, "\"") || strings.ContainsAny(record, "\r\n")) {
		return toolDiagnosticState{}
	}
	clean := stripToolStatusPrefix(record)
	if clean == "" {
		return toolDiagnosticState{}
	}
	if code, ok := parseExplicitDeviceErrorCode(clean); ok {
		if code == errCodeEncryptedBackup && csvMode && looksLikeCSVLine(clean) {
			return toolDiagnosticState{}
		}
		return toolDiagnosticState{
			hasExplicitCode: true,
			explicitCode:    code,
			explicitCode207: code == errCodeEncryptedBackup,
		}
	}
	if csvMode && looksLikeCSVLine(clean) {
		return toolDiagnosticState{}
	}
	if isInvalidPasswordPrefix(clean) {
		return toolDiagnosticState{textEncrypted: true}
	}
	if strings.HasPrefix(clean, "ERROR:") || strings.HasPrefix(clean, "Error:") || strings.HasPrefix(clean, "Error ") {
		return toolDiagnosticState{
			token207:      containsMBError207(clean),
			textEncrypted: isInvalidPasswordPrefix(stripErrorLabelPrefix(clean)),
			genericError:  true,
		}
	}
	if !csvMode || !strings.Contains(clean, ",") {
		return toolDiagnosticState{token207: containsMBError207(clean)}
	}
	return toolDiagnosticState{}
}

func classifyStdoutDiagnosticRecord(record string) toolDiagnosticState {
	return classifyStdoutRecord(record, true)
}

func classifyStdoutLines(out []byte) toolDiagnosticState {
	return scanStdoutLines(out, true)
}

func classifyPlainStdoutLines(out []byte) toolDiagnosticState {
	return scanStdoutLines(out, false)
}

func scanStdoutLines(out []byte, csvMode bool) toolDiagnosticState {
	var state toolDiagnosticState
	for _, raw := range strings.Split(string(out), "\n") {
		raw = strings.TrimRight(raw, "\r")
		for _, segment := range strings.Split(raw, "\r") {
			state.merge(classifyStdoutRecord(segment, csvMode))
		}
	}
	return state
}

// classifyStderrDiagnostics 按纯诊断文本扫描 stderr（允许含逗号的诊断描述）。
func classifyStderrDiagnostics(stderr []byte) toolDiagnosticState {
	var state toolDiagnosticState
	for _, raw := range strings.Split(string(stderr), "\n") {
		raw = strings.TrimRight(raw, "\r")
		for _, segment := range strings.Split(raw, "\r") {
			clean := stripToolStatusPrefix(segment)
			if clean == "" {
				continue
			}
			if code, ok := parseExplicitDeviceErrorCode(clean); ok {
				if !state.hasExplicitCode {
					state.hasExplicitCode = true
					state.explicitCode = code
					state.explicitCode207 = code == errCodeEncryptedBackup
				}
				continue
			}
			if containsMBError207(clean) {
				state.token207 = true
			}
			if isInvalidPasswordPrefix(stripErrorLabelPrefix(clean)) {
				state.textEncrypted = true
			}
		}
	}
	return state
}

// mobilebackup2ErrorCode 把 idevicebackup2 进程退出码还原成设备 ErrorCode（return -ErrorCode 取低 8 位，
// 207 表现为 49）。只解码 1..127：≥128 与"128+信号"混杂，仅作缺少显式 ErrorCode 时的回退线索。
func mobilebackup2ErrorCode(err error) int {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return 0
	}
	code := exitErr.ExitCode()
	if code <= 0 || code >= 128 {
		return 0
	}
	return 256 - code
}

func isEncryptedBackupError(out []byte) bool {
	return classifyStdoutLines(out).isEncrypted()
}

func isEncryptedBackupFailure(out []byte, err error) bool {
	return encryptedBackupPasswordError(err, false, out, nil) != nil
}

// encryptedBackupPasswordError 合并 stdout/stderr 与退出码判断是否为加密备份 207 失败。
// 未保存密码时返回 BackupPasswordMissing；已保存密码时，因锁定版 idevicebackup2 的 info/list
// 不会向设备提交 BACKUP_PASSWORD（opts 为 NULL），返回诚实的 BackupEncryptedQueryUnsupported。
func encryptedBackupPasswordError(err error, hasPassword bool, stdout, stderr []byte) error {
	return encryptedBackupQueryResult(err, hasPassword, classifyStdoutLines(stdout), stderr)
}

func encryptedBackupQueryResult(err error, hasPassword bool, stdoutDiag toolDiagnosticState, stderr []byte) error {
	// 命令取消、超时或被信号终止必须保留原始原因，不得被此前缓冲的密码文本覆盖成 409。
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() < 0 {
		return nil
	}
	combined := stdoutDiag
	combined.merge(classifyStderrDiagnostics(stderr))
	matched := combined.isEncrypted()
	if !matched {
		if combined.hasExplicitNon207() {
			return nil
		}
		matched = mobilebackup2ErrorCode(err) == errCodeEncryptedBackup
	}
	if !matched {
		return nil
	}
	if !hasPassword {
		return i18n.NewError(i18n.BackupPasswordMissing, nil)
	}
	return i18n.NewError(i18n.BackupEncryptedQueryUnsupported, nil)
}

// isEncryptedBackupQueryError 判断错误是否为加密备份查询相关的明确错误码（供 HTTP 层返回 409）。
func isEncryptedBackupQueryError(err error) bool {
	var coded *i18n.Error
	if !errors.As(err, &coded) {
		return false
	}
	return coded.Code == i18n.BackupPasswordMissing ||
		coded.Code == i18n.BackupPasswordIncorrect ||
		coded.Code == i18n.BackupEncryptedQueryUnsupported
}

// combineCommandDiagnosticDetail 合并已捕获的 stdout 诊断与 stderr，保留两路错误信息。
func combineCommandDiagnosticDetail(stderrText, stdoutDiagText string) string {
	stderrText = strings.TrimSpace(stderrText)
	stdoutDiagText = strings.TrimSpace(stdoutDiagText)
	switch {
	case stdoutDiagText == "":
		return stderrText
	case stderrText == "":
		return stdoutDiagText
	case strings.Contains(stderrText, stdoutDiagText):
		return stderrText
	default:
		return stdoutDiagText + "\n" + stderrText
	}
}

// backupManifestEncrypted 读取备份目录 <dir>/<udid>/Manifest.plist 的 IsEncrypted。
// 复用 locateBackupIndexSourceAt 确保 UDID 校验、父目录规范化与符号链接防护；读不到时返回 false。
func (app *application) backupManifestEncrypted(ctx context.Context, udid, dir string) bool {
	source, err := locateBackupIndexSourceAt(ctx, udid, dir)
	if err != nil {
		return false
	}
	root, err := openBackupIndexRoot(source)
	if err != nil {
		return false
	}
	defer root.Close()
	values, err := app.plistLimit().readPlist(ctx, root, "Manifest.plist", nil)
	if err != nil {
		return false
	}
	encrypted, ok := values["IsEncrypted"].(bool)
	return ok && encrypted
}
