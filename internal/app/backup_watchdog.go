package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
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
	lastFile        string
	lastProgress    backupProgressUpdate
	success         bool
	deviceLocked    bool
	sawUnknownError bool
	// awaitingAuth 仅在非原生（无 IOSBK_ACTIVITY）模式下跟踪是否仍停在授权等待阶段；
	// 原生模式以 stderr 的权威协议阶段 a.phase 为准，不受延迟到达的 stdout 文本影响。
	awaitingAuth bool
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

func (a *backupActivity) observe(line, stream string, at time.Time) (backupProgressUpdate, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	line = strings.TrimSpace(ansiRE.ReplaceAllString(line, ""))
	// Keep only a known terminal diagnostic; never persist raw tool output.
	if line == "ErrorCode 208: Device locked (MBErrorDomain/208)" {
		a.deviceLocked = true
	}
	if line == mobilebackup2UnknownErrorLine {
		a.sawUnknownError = true
	}
	if stream == "STDERR" && strings.HasPrefix(line, "IOSBK_ACTIVITY ") {
		parts := strings.Fields(line)
		if len(parts) != 3 {
			return backupProgressUpdate{}, true
		}
		seq, err := strconv.ParseUint(parts[1], 10, 64)
		if err != nil {
			return backupProgressUpdate{}, true
		}
		switch parts[2] {
		case "preparing", "waiting_authorization", "waiting_device", "sending", "receiving":
		default:
			return backupProgressUpdate{}, true
		}
		if seq < a.sequence {
			return backupProgressUpdate{}, true
		}
		a.native = true
		if a.phase != parts[2] {
			a.phaseStarted = at
		}
		a.phase = parts[2]
		update := backupProgressUpdate{Phase: a.phase}
		if seq > a.sequence {
			a.sequence = seq
			a.last = at
			update.LastActivityAt = at
		}
		return update, true
	}
	if stream != "STDOUT" {
		return backupProgressUpdate{}, false
	}
	if line == "Backup Successful." {
		a.success = true
	}
	update, ok := parseBackupProgressLine(line)
	if a.native {
		update.Phase = "" // stderr 的协议阶段优先；延迟的显示刷新不能覆盖它。
		return update, false
	}
	if isAuthorizationPromptLine(line) {
		a.awaitingAuth = true
		update.Phase = "waiting_authorization"
		ok = true
	} else if update.Phase == "sending" || update.Phase == "receiving" || update.OverallPercent != nil || update.CurrentBytes != nil {
		// 非原生模式下，方向行或进度行出现即代表授权已经完成。
		a.awaitingAuth = false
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
	return update, false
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
	return fmt.Errorf("%w (phase %s, inactive for %s)", errBackupStalled, a.phase, limit)
}

// backupCommandEnv 返回 idevicebackup2 的完整环境。
// 设备连接类型决定 socket：Wi-Fi 走 netmuxd，远端隧道走 remote-mux-bridge，
// 本地 USB 用默认 socket。远端标记优先于网络判断（两者互斥）。
func (app *application) backupCommandEnv(device *device) []string {
	env := withoutEnv(os.Environ(), "IOSBK_BACKUP_DIAG")
	env = withoutEnv(env, "IOSBK_BACKUP_ACTIVITY")
	env = append(env, "IOSBK_BACKUP_ACTIVITY=1", "IOSBK_BACKUP_DIAG=1")
	switch {
	case device != nil && device.remoteConnection:
		env = withoutEnv(env, "USBMUXD_SOCKET_ADDRESS")
		env = append(env, app.remoteIdeviceEnvVars()...)
	case device != nil && isNetworkConnection(device.Connection):
		env = append(env, app.networkIdeviceEnvVars()...)
	}
	return env
}

func (app *application) runBackupCommand(ctx context.Context, cancel context.CancelCauseFunc, device *device, sessionID, directory string, requests ...backupRequest) error {
	udid := device.UDID
	network := isNetworkConnection(device.Connection) && !device.remoteConnection
	ctx, releaseWriter, err := app.historyWorkWriterContext(ctx, udid, directory)
	if err != nil {
		return err
	}
	defer releaseWriter()
	request := backupRequest{Mode: "auto"}
	if len(requests) > 0 {
		var err error
		request, err = requests[0].normalized()
		if err != nil {
			return err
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
			app.readBackupOutput(udid, sessionID, r, stream, func(line, kind string) bool {
				if handshake.observe(line, kind) {
					return true
				}
				at := time.Now()
				app.observeBackupMode(udid, sessionID, line, kind)
				update, internal := activity.observe(line, kind, at)
				if update.Phase != "" || update.OverallPercent != nil || update.CurrentBytes != nil || !update.LastActivityAt.IsZero() {
					app.applyBackupProgressUpdate(udid, update, at, sessionID)
					app.recordBackupActivity(sessionID, update)
				}
				return internal
			})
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
	var commandErr error
	_ = cmd.runWithCompletion(func(err error) {
		// 与停止准入共用锁。命令退出后只暂缓计划，不让迟到的取消覆盖退出结果。
		app.mu.Lock()
		defer app.mu.Unlock()
		commandErr = err
		if cause := context.Cause(ctx); cause != nil {
			commandErr = cause
		}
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
	if commandErr != nil {
		var exitErr *exec.ExitError
		if activity.diagnosedDeviceLocked() && errors.As(commandErr, &exitErr) {
			return fmt.Errorf("device locked: %w", commandErr)
		}
		return commandErr
	}
	if !activity.success {
		return errors.New("backup tool exited without confirming backup completion")
	}
	return nil
}
