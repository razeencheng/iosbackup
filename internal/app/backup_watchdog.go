package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
)

var errBackupStalled = errors.New("backup stalled and was stopped; check device authorization and network before retrying")

// backupActivity 只属于一次命令。设备发现、防休眠续租、普通日志都不能续期。
// 配套工具报告实际协议字节/消息计数；旧工具仅以可确认的输出进度变化为后备。
type backupActivity struct {
	mu              sync.Mutex
	last            time.Time
	phase           string
	phaseStarted    time.Time
	native          bool
	sequence        uint64
	sampleAt        time.Time
	sampleSeq       uint64
	lastOverallLine string
	lastFile        string
	lastProgress    backupProgressUpdate
	success         bool
	deviceLocked    bool
	sawUnknownError bool
	timedOutPhase   string
	// awaitingAuth 仅在非原生（无 IOSBK_ACTIVITY）模式下跟踪是否仍停在授权等待阶段；
	// 原生模式以 stderr 的权威协议阶段 a.phase 为准，不受延迟到达的 stdout 文本影响。
	awaitingAuth bool
	// diagnostics 按白名单保存脱敏后的受控错误行，供失败时写入 WARN 摘要。
	diagnostics []string
}

const (
	backupDiagMaxLines = 4
	backupDiagMaxBytes = 200
)

var (
	diagSingleQuotedPathRE = regexp.MustCompile(`'[^']*[\\/][^']*'`)
	diagDoubleQuotedPathRE = regexp.MustCompile(`"[^"]*[\\/][^"]*"`)
	diagAnySingleQuotedRE  = regexp.MustCompile(`'[^']*'`)
	diagAnyDoubleQuotedRE  = regexp.MustCompile(`"[^"]*"`)
	diagUnixAbsPathRE      = regexp.MustCompile(`(^|[\s=:(])/[^\s,;:)'"]+`)
	diagErrorDomainTokenRE = regexp.MustCompile(`\(([A-Za-z][A-Za-z0-9._-]{1,63}/-?[0-9]+)\)`)
)

// backupFailureDiagnostic 保存一次备份命令失败后的受控脱敏摘要，
// 仅供 WARN 级运维日志排障，不写入 *.events.jsonl、SSE 或外部通知。
type backupFailureDiagnostic struct {
	commandRan     bool
	effectiveMode  string
	phase          string
	nativeActivity bool
	hasExitCode    bool
	exitCode       int
	signal         string
	lines          []string
}

// formatStructuredDeviceErrorCode 只保留显式数值错误码、受控 (Domain/Code) 标记及固定已知说明，
// 不透传设备侧自由文本 ErrorDescription，防止相对路径、文件名或应用名泄露到 WARN 日志。
func formatStructuredDeviceErrorCode(code int, line string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "ErrorCode %d", code)
	if match := diagErrorDomainTokenRE.FindStringSubmatch(line); len(match) == 2 {
		fmt.Fprintf(&b, " (%s)", match[1])
	}
	switch code {
	case errCodeEncryptedBackup:
		b.WriteString(": Invalid backup password")
	case 208:
		b.WriteString(": Device locked")
	}
	return b.String()
}

// matchBackupDiagnosticLine 仅接受已知工具/设备错误前缀，并跳过文件传输与进度行，
// 防止备份内容伪造诊断或泄露用户文件路径。
func matchBackupDiagnosticLine(line string) (string, bool) {
	if line == "" || strings.HasPrefix(line, "IOSBK_ACTIVITY ") || strings.HasPrefix(line, "IOSBK_PAYLOAD ") {
		return "", false
	}
	if backupDirectionRE.MatchString(line) || backupOverallProgressRE.MatchString(line) || backupFileProgressRE.MatchString(line) {
		return "", false
	}
	if code, ok := parseExplicitDeviceErrorCode(line); ok {
		return formatStructuredDeviceErrorCode(code, line), true
	}
	redactAllQuotes := false
	matched := false
	switch {
	case strings.HasPrefix(line, "Error opening "),
		strings.HasPrefix(line, "Could not remove "),
		strings.HasPrefix(line, "ERROR: Source directory does not exist "),
		strings.HasPrefix(line, "ERROR: Unable to create destination directory "),
		strings.HasPrefix(line, "ERROR: Backup directory "),
		strings.Contains(line, ": Error opening local file "):
		matched = true
		redactAllQuotes = true
	case strings.HasPrefix(line, "ERROR: Could not "),
		strings.HasPrefix(line, "ERROR: Backup "),
		strings.HasPrefix(line, "ERROR: No "),
		strings.HasPrefix(line, "ERROR: Invalid "),
		strings.HasPrefix(line, "ERROR: Unsupported "),
		strings.HasPrefix(line, "ERROR: Malformed "),
		strings.HasPrefix(line, "ERROR: Cannot "),
		strings.HasPrefix(line, "ERROR: Can't "),
		strings.HasPrefix(line, "ERROR: a backup password "),
		strings.HasPrefix(line, "ERROR: passwords "),
		strings.HasPrefix(line, "ERROR: could not "),
		strings.HasPrefix(line, "ERROR: timeout "),
		strings.HasPrefix(line, "Error: sent only "),
		strings.HasPrefix(line, "Backup Failed"),
		line == "Backup Aborted.",
		strings.HasPrefix(line, "No device found"),
		strings.HasPrefix(line, "Could not "),
		strings.HasPrefix(line, "Failed to "),
		strings.HasPrefix(line, "Error closing "),
		strings.Contains(line, ": ERROR "):
		matched = true
	}
	if !matched {
		return "", false
	}
	sanitized := sanitizeBackupDiagnosticLine(line, redactAllQuotes)
	if sanitized == "" {
		return "", false
	}
	return sanitized, true
}

func sanitizeBackupDiagnosticLine(line string, redactAllQuotes bool) string {
	var b strings.Builder
	b.Grow(len(line))
	prevSpace := false
	for _, r := range line {
		if r < 0x20 || r == 0x7f {
			r = ' '
		}
		if r == ' ' {
			if prevSpace {
				continue
			}
			prevSpace = true
			b.WriteByte(' ')
			continue
		}
		prevSpace = false
		b.WriteRune(r)
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" {
		return ""
	}
	if redactAllQuotes {
		cleaned = diagAnySingleQuotedRE.ReplaceAllString(cleaned, "'<path>'")
		cleaned = diagAnyDoubleQuotedRE.ReplaceAllString(cleaned, `"<path>"`)
	} else {
		cleaned = diagSingleQuotedPathRE.ReplaceAllString(cleaned, "'<path>'")
		cleaned = diagDoubleQuotedPathRE.ReplaceAllString(cleaned, `"<path>"`)
	}
	cleaned = diagUnixAbsPathRE.ReplaceAllString(cleaned, "${1}<path>")
	return truncateUTF8(cleaned, backupDiagMaxBytes)
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 3 {
		return s[:maxBytes]
	}
	limit := maxBytes - 3
	n := 0
	for i := range s {
		if i > limit {
			break
		}
		n = i
	}
	if n == 0 {
		for n < limit && n < len(s) {
			_, size := utf8.DecodeRuneInString(s[n:])
			if n+size > limit {
				break
			}
			n += size
		}
	}
	return s[:n] + "..."
}

func (a *backupActivity) appendDiagnosticUnsafe(line string) {
	for _, existing := range a.diagnostics {
		if existing == line {
			return
		}
	}
	if len(a.diagnostics) < backupDiagMaxLines {
		a.diagnostics = append(a.diagnostics, line)
		return
	}
	// 超过上限时保留首两条（首个根因）与末两条（终态结论）。
	a.diagnostics[2] = a.diagnostics[3]
	a.diagnostics[3] = line
}

func (a *backupActivity) failureDiagnostic(effectiveMode string, commandErr, finalErr error) *backupFailureDiagnostic {
	a.mu.Lock()
	defer a.mu.Unlock()
	diag := &backupFailureDiagnostic{
		commandRan:     true,
		effectiveMode:  effectiveMode,
		phase:          a.phase,
		nativeActivity: a.native,
		lines:          append([]string(nil), a.diagnostics...),
	}
	var exitErr *exec.ExitError
	if errors.As(finalErr, &exitErr) {
		diag.hasExitCode = true
		diag.exitCode = exitErr.ExitCode()
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			diag.signal = ws.Signal().String()
		}
	} else if commandErr == nil && !a.success {
		diag.hasExitCode = true
		diag.exitCode = 0
	}
	return diag
}

// mobilebackup2UnknownErrorLine 是设备未发送 DLMessageProcessMessage（例如直接关闭通道/EOF）
// 时，libimobiledevice 可能打印的未知接收错误行。上游 idevicebackup2.c 本身会打印 ErrorCode %d
// （含 208），而 (-256) 本身不携带具体根因，必须结合最终阶段是否仍停在授权等待来判断。
// 整行匹配，避免备份内容伪造诊断。
const mobilebackup2UnknownErrorLine = "ERROR: Could not receive from mobilebackup2 (-256)"

// isAuthorizationPromptLine 只认工具打印的授权提示。文件传输行里出现同样的文字属于备份
// 内容，不是诊断（见 backup_failure_diagnostic_test.go 的 file text is not a diagnostic）。
func isAuthorizationPromptLine(line string) bool {
	if backupDirectionRE.MatchString(line) {
		return false
	}
	return strings.Contains(line, "Waiting for passcode") || strings.Contains(line, "entering the passcode on the device")
}

// diagnosedDeviceLocked 在 stdout/stderr 两个读取协程均结束后（readers.Wait 之后）汇总诊断，
// 避免跨流读取顺序影响锁屏判定：明确的 ErrorCode 208 始终优先；(-256) 仅在最终阶段仍停在
// 授权等待时才归为设备锁定。
func (a *backupActivity) diagnosedDeviceLocked() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.deviceLocked {
		return true
	}
	if !a.sawUnknownError {
		return false
	}
	if a.native {
		return a.phase == "waiting_authorization"
	}
	return a.awaitingAuth
}

func (a *backupActivity) timedOutInPhase(phase string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.timedOutPhase == phase
}

func (a *backupActivity) observe(line, stream string, at time.Time) (backupProgressUpdate, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if strings.ContainsRune(line, '\x1b') {
		line = ansiRE.ReplaceAllString(line, "")
	}
	line = strings.TrimSpace(line)
	// Native activity on stderr is authoritative. Avoid regex parsing, locks
	// downstream and logging a private path for every small file.
	if stream == "STDOUT" && a.native {
		if strings.HasPrefix(line, "Receiving ") || strings.HasPrefix(line, "Sending ") {
			return backupProgressUpdate{}, true
		}
		if line != "" && line == a.lastOverallLine {
			return backupProgressUpdate{}, true
		}
	}
	terminal := a.success || a.deviceLocked || a.sawUnknownError
	// Keep only a known terminal diagnostic; never persist raw tool output.
	if !backupDirectionRE.MatchString(line) {
		if code, ok := parseExplicitDeviceErrorCode(line); ok && code == 208 {
			a.deviceLocked = true
			a.awaitingAuth = false
			terminal = true
		}
	}
	if line == mobilebackup2UnknownErrorLine {
		a.sawUnknownError = true
		terminal = true
	}
	if diagLine, ok := matchBackupDiagnosticLine(line); ok {
		a.appendDiagnosticUnsafe(diagLine)
	}
	if stream == "STDERR" && strings.HasPrefix(line, "IOSBK_PAYLOAD ") {
		parts := strings.Fields(line)
		if len(parts) != 2 {
			return backupProgressUpdate{Terminal: terminal}, true
		}
		n, err := strconv.ParseUint(parts[1], 10, 64)
		if err != nil || n == 0 {
			return backupProgressUpdate{Terminal: terminal}, true
		}
		a.native = true
		a.last = at
		return backupProgressUpdate{
			NativeTransfer:   true,
			TransferObserved: true,
			Terminal:         terminal,
			LastActivityAt:   at,
		}, true
	}
	if stream == "STDERR" && strings.HasPrefix(line, "IOSBK_ACTIVITY ") {
		parts := strings.Fields(line)
		if len(parts) != 3 {
			return backupProgressUpdate{Terminal: terminal}, true
		}
		seq, err := strconv.ParseUint(parts[1], 10, 64)
		if err != nil {
			return backupProgressUpdate{Terminal: terminal}, true
		}
		switch parts[2] {
		case "preparing", "waiting_authorization", "waiting_device", "sending", "receiving":
		default:
			return backupProgressUpdate{Terminal: terminal}, true
		}
		if seq < a.sequence {
			return backupProgressUpdate{Terminal: terminal}, true
		}
		a.native = true
		prevPhase := a.phase
		phaseChanged := prevPhase != parts[2]
		// The native sequence advances for protocol bytes and control events.
		// Estimate receive throughput only within one continuous receive phase.
		var rate int64
		if parts[2] != "receiving" {
			a.sampleAt = time.Time{}
		} else if a.sampleAt.IsZero() {
			a.sampleAt, a.sampleSeq = at, seq
		} else if at.Sub(a.sampleAt) > backupReceiveRateQuietWindow {
			rate = -1 // Clear the previous sample after a long quiet period.
			a.sampleAt, a.sampleSeq = at, seq
		} else if elapsed := at.Sub(a.sampleAt); elapsed >= 2*time.Second && seq > a.sampleSeq {
			rate = int64(float64(seq-a.sampleSeq) / elapsed.Seconds())
			a.sampleAt, a.sampleSeq = at, seq
		}
		if phaseChanged {
			a.phaseStarted = at
		}
		a.phase = parts[2]
		update := backupProgressUpdate{Phase: a.phase, ReceiveRate: rate, Terminal: terminal}
		if terminal && update.Phase == "waiting_authorization" {
			update.Phase = ""
		}
		if seq > a.sequence {
			a.sequence = seq
			a.last = at
			update.LastActivityAt = at
			// A short transfer batch completed within one monotonic second flushes its
			// byte delta on the transition back to waiting_device; pure control frames
			// advance while already in waiting_device and do not count as transfer.
			update.NativeTransfer = a.phase == "receiving" || a.phase == "sending" ||
				(a.phase == "waiting_device" && (prevPhase == "receiving" || prevPhase == "sending"))
		} else if phaseChanged {
			// 同阶段重复 seq==0 不会续期；实际发生阶段切换时刷新对外展示活动时间与 phaseStarted（由 timeout() 取 max(a.last, a.phaseStarted)）。
			update.LastActivityAt = at
		}
		return update, true
	}
	if stream != "STDOUT" {
		return backupProgressUpdate{Terminal: terminal}, false
	}
	if line == "Backup Successful." {
		a.success = true
		a.awaitingAuth = false
		terminal = true
	}
	update, ok := parseBackupProgressLine(line)
	update.Terminal = terminal
	if a.native {
		update.Phase = "" // stderr 的协议阶段优先；延迟的显示刷新不能覆盖它。
		if update.OverallPercent != nil && strings.HasPrefix(line, "Backup ") && len(line) <= 128 {
			a.lastOverallLine = line
		}
		return update, ok
	}
	wasAwaiting := a.awaitingAuth
	if !terminal && isAuthorizationPromptLine(line) {
		a.awaitingAuth = true
		update.Phase = "waiting_authorization"
		ok = true
	} else if update.Phase == "sending" || update.Phase == "receiving" || update.OverallPercent != nil || update.CurrentBytes != nil {
		// 非原生模式下，方向行或进度行出现即代表授权已经完成。
		a.awaitingAuth = false
		if wasAwaiting {
			update.LeftWaitingAuth = true
		}
	}
	if !ok {
		return update, false
	}
	moved := false
	if backupDirectionRE.MatchString(line) && line == a.lastFile {
		update.Phase = ""
	}
	if update.Phase != "" && update.Phase != a.phase {
		a.phase = update.Phase
		a.phaseStarted = at
		moved = true
	}
	if backupDirectionRE.MatchString(line) && line != a.lastFile {
		a.lastFile = line
		moved = true
	}
	if update.OverallPercent != nil && (a.lastProgress.OverallPercent == nil || *update.OverallPercent > *a.lastProgress.OverallPercent) {
		moved = true
	}
	if update.CurrentBytes != nil && (a.lastProgress.CurrentBytes == nil || *update.CurrentBytes != *a.lastProgress.CurrentBytes) {
		moved = true
	}
	if update.OverallPercent != nil {
		if a.lastProgress.OverallPercent == nil || *update.OverallPercent > *a.lastProgress.OverallPercent {
			a.lastProgress.OverallPercent = cloneOptionalFloat64(update.OverallPercent)
		}
	}
	if update.CurrentBytes != nil {
		if (a.phase == "sending" || a.phase == "receiving") && *update.CurrentBytes > 0 {
			update.TransferObserved = true
		}
		a.lastProgress.CurrentBytes = cloneOptionalInt64(update.CurrentBytes)
	}
	if update.CurrentBytes != nil && update.CurrentTotalBytes != nil && *update.CurrentBytes == *update.CurrentTotalBytes {
		a.phase = "waiting_device"
		update.Phase = a.phase
	}
	if moved {
		a.last = at
		update.LastActivityAt = at
	}
	return update, backupDirectionRE.MatchString(line)
}

func (a *backupActivity) timeout(cfg runtimeConfig, at time.Time) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	limit := cfg.BackupPreparationTimeout
	switch a.phase {
	case "waiting_authorization":
		limit = cfg.BackupAuthorizationTimeout
	case "sending", "receiving":
		limit = cfg.BackupInactivityTimeout
	}
	since := a.last
	if a.phaseStarted.After(since) {
		since = a.phaseStarted
	}
	if at.Sub(since) < limit {
		return nil
	}
	a.timedOutPhase = a.phase
	return fmt.Errorf("%w (phase %s, inactive for %s)", errBackupStalled, a.phase, limit)
}

// backupCommandEnv 返回 idevicebackup2 的完整环境。
// 设备连接类型决定 socket：Wi-Fi 走 netmuxd，远端隧道走 remote-mux-bridge，
// 本地 USB 剥离继承的 USBMUXD_SOCKET_ADDRESS 后走默认 socket。远端标记优先于网络判断（两者互斥）。
func (app *application) backupCommandEnv(device *device) []string {
	env := baseSubprocessEnv()
	env = append(env, "IOSBK_BACKUP_ACTIVITY=1", "IOSBK_BACKUP_DIAG=1")
	switch {
	case device != nil && device.remoteConnection:
		env = append(env, app.remoteIdeviceEnvVars()...)
	case device != nil && isNetworkConnection(device.Connection):
		env = append(env, netmuxdEnvVars()...)
	default:
		env = append(env, app.usbIdeviceEnvVars()...)
	}
	return env
}

type backupCommandOutcome struct {
	Err              error
	ExitedZero       bool
	ConfirmedSuccess bool
	OutputDamaged    bool
	finalizeAutoAuth func()
}

func (app *application) runBackupCommand(ctx context.Context, cancel context.CancelCauseFunc, device *device, sessionID, directory string, requests ...backupRequest) error {
	outcome := app.runBackupCommandOutcome(ctx, cancel, device, sessionID, directory, requests...)
	if outcome.finalizeAutoAuth != nil {
		outcome.finalizeAutoAuth()
	}
	return outcome.Err
}

func (app *application) runBackupCommandOutcome(ctx context.Context, cancel context.CancelCauseFunc, device *device, sessionID, directory string, requests ...backupRequest) backupCommandOutcome {
	if blockErr := app.usbMuxBlockError(device); blockErr != nil {
		return backupCommandOutcome{Err: blockErr}
	}
	udid := device.UDID
	network := isNetworkConnection(device.Connection) && !device.remoteConnection
	ctx, releaseWriter, err := app.historyWorkWriterContext(ctx, udid, directory)
	if err != nil {
		return backupCommandOutcome{Err: err}
	}
	defer releaseWriter()
	request := backupRequest{Mode: "auto"}
	if len(requests) > 0 {
		var err error
		request, err = requests[0].normalized()
		if err != nil {
			return backupCommandOutcome{Err: err}
		}
	}
	args := []string{"-u", udid}
	if request.Mode == "full" {
		args = append(args, "--full")
	}
	args = append(args, "backup", directory)
	if network {
		args = append([]string{"-n"}, args...)
	}
	factory := app.backupCommand
	if factory == nil {
		factory = newExecCmd
	}
	cmd := factory(ctx, cmdIdevicebackup2, args...)
	// 注入的命令工厂也沿用同一写入锁。
	if writer := historyWorkWriter(ctx); writer != nil {
		cmd.cmd.ExtraFiles = []*os.File{writer}
	}
	cmd.SetGracefulCancel(3 * time.Second)
	cmd.cmd.Dir = app.paths.BackupBase
	cmd.SetEnv(app.backupCommandEnv(device))
	if network {
		defer app.registerActiveDeviceCommand(udid, connectTypeNetwork, cancel)()
	}

	activity := &backupActivity{last: time.Now(), phase: "preparing"}
	handshake := newBackupHandshakeDiagnostics()
	authSession := app.newAutoAuthSession(device, sessionID)
	var stdoutDamaged atomic.Bool
	var authNotified atomic.Bool
	var readers sync.WaitGroup
	var writers []*io.PipeWriter
	for _, stream := range []string{"STDOUT", "STDERR"} {
		r, w := io.Pipe()
		writers = append(writers, w)
		if stream == "STDOUT" {
			cmd.SetStdout(w)
		} else {
			cmd.SetStderr(w)
		}
		readers.Add(1)
		go func(stream string) {
			defer readers.Done()
			damaged := app.readBackupOutput(udid, sessionID, r, stream, func(line, kind string) bool {
				if handshake.observe(line, kind) {
					return true
				}
				at := time.Now()
				app.observeBackupMode(udid, sessionID, line, kind)
				update, internal := activity.observe(line, kind, at)
				if update.Terminal {
					authSession.onTerminalObserved()
				} else if update.Phase == "waiting_authorization" && ctx.Err() == nil {
					if authNotified.CompareAndSwap(false, true) {
						app.sendBackupWaitingAuthorization(device, sessionID)
					}
					authSession.onWaitingAuthorization(ctx)
				} else if (update.Phase != "" && update.Phase != "waiting_authorization") || update.LeftWaitingAuth {
					authSession.onPhaseLeaveWaitingAuth()
				}
				if update.TransferObserved {
					authSession.onTransferObserved()
				}
				if update.Phase != "" || update.OverallPercent != nil || update.CurrentBytes != nil || !update.LastActivityAt.IsZero() {
					app.applyBackupProgressUpdate(udid, update, at, sessionID)
					app.recordBackupActivity(sessionID, update)
				}
				return internal
			})
			if damaged && stream == "STDOUT" {
				stdoutDamaged.Store(true)
			}
		}(stream)
	}
	interval := time.Second
	for _, d := range []time.Duration{app.runtimeConfig.BackupPreparationTimeout, app.runtimeConfig.BackupInactivityTimeout, app.runtimeConfig.BackupAuthorizationTimeout} {
		if d/4 < interval {
			interval = d / 4
		}
	}
	if interval <= 0 {
		interval = time.Millisecond
	}
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case at := <-ticker.C:
				if err := activity.timeout(app.runtimeConfig, at); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	var runErr, cancelCause error
	var exitedZero bool
	_ = cmd.runWithCompletion(func(err error) {
		// 与停止准入共用锁。命令退出后只暂缓计划，不让迟到的取消覆盖退出结果。
		app.mu.Lock()
		defer app.mu.Unlock()
		runErr = err
		cancelCause = context.Cause(ctx)
		exitedZero = cmd.cmd != nil && cmd.cmd.ProcessState != nil && cmd.cmd.ProcessState.Success()
		if job := app.backupJobs[udid]; job != nil && job.id == sessionID {
			job.commandFinished = true
		}
	})
	close(done)
	<-stopped
	for _, w := range writers {
		_ = w.Close()
	}
	readers.Wait() // 旧输出必须在终态与下一任务前全部收束。
	authSession.onPhaseLeaveWaitingAuth()
	// 主进程以 0 退出但 Cmd.Wait 返回非空错误（如 exec.ErrWaitDelay，或取消信号掩盖了 WaitDelay 管道截断）时，
	// stdout 可能已被提前关闭导致完成行丢失，视作输出不完整以避免误删已完成副本。
	damaged := stdoutDamaged.Load() || (exitedZero && runErr != nil)
	if exitedZero && activity.success {
		var finalize func()
		if authSession != nil {
			finalize = authSession.onBackupCompleted
		}
		// 进程已以退出码 0 结束且确认输出完成行：即使取消信号同窗到达也不覆写为失败，避免误删已完成副本。
		return backupCommandOutcome{
			Err:              nil,
			ExitedZero:       true,
			ConfirmedSuccess: true,
			OutputDamaged:    damaged,
			finalizeAutoAuth: finalize,
		}
	}
	commandErr := runErr
	if cancelCause != nil {
		commandErr = cancelCause
	}
	handshakeFailed := (commandErr != nil &&
		!errors.Is(commandErr, errBackupStoppedByUser) &&
		!errors.Is(commandErr, context.Canceled) &&
		!errors.Is(commandErr, errDeviceDisconnected)) ||
		(commandErr == nil && !activity.success)
	if handshakeFailed {
		if msg, ok := handshake.failureLogLine(); ok {
			app.addWarnLog("SYSTEM", backupSessionLog(sessionID, msg))
		}
	}
	var finalErr error
	if commandErr != nil {
		var exitErr *exec.ExitError
		if activity.diagnosedDeviceLocked() && errors.As(commandErr, &exitErr) {
			finalErr = fmt.Errorf("device locked: %w", commandErr)
		} else {
			finalErr = commandErr
		}
	} else if !activity.success {
		finalErr = errors.New("backup tool exited without confirming backup completion")
	}
	if finalErr != nil && !errors.Is(finalErr, errBackupStoppedByUser) {
		app.recordBackupFailureDiagnostic(udid, sessionID, activity.failureDiagnostic(request.Mode, commandErr, finalErr))
	}
	abortReason := "backup_failed"
	switch {
	case errors.Is(finalErr, errBackupStoppedByUser):
		abortReason = "user_stopped"
	case activity.diagnosedDeviceLocked():
		abortReason = "device_locked"
	case errors.Is(finalErr, errBackupStalled) && activity.timedOutInPhase("waiting_authorization"):
		abortReason = "authorization_timeout"
	}
	locked := activity.diagnosedDeviceLocked()
	var finalize func()
	if authSession != nil {
		finalize = func() { authSession.onBackupFailed(abortReason, locked) }
	}
	return backupCommandOutcome{
		Err:              finalErr,
		ExitedZero:       exitedZero,
		ConfirmedSuccess: false,
		OutputDamaged:    damaged,
		finalizeAutoAuth: finalize,
	}
}

func (app *application) recordBackupFailureDiagnostic(udid, sessionID string, diag *backupFailureDiagnostic) {
	if diag == nil {
		return
	}
	app.mu.Lock()
	if job := app.backupJobs[udid]; job != nil && job.id == sessionID {
		job.failureDiag = diag
	}
	app.mu.Unlock()
}
