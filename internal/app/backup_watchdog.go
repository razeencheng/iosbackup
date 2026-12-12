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
	mu           sync.Mutex
	last         time.Time
	phase        string
	phaseStarted time.Time
	native       bool
	sequence     uint64
	lastFile     string
	lastProgress backupProgressUpdate
	success      bool
	deviceLocked bool
	// awaitingAuth 表示本次会话「仍在等设备授权」。它只在授权提示出现后成立，
	// 一旦观察到真正的传输活动就失效：这样传输中途掉线报出的 (-256) 不会被误判成锁屏。
	awaitingAuth bool
}

// mobilebackup2UnknownErrorLine 是设备在未发送 DLMessageProcessMessage 的情况下中止会话时
// 工具打印的整行。上游 idevicebackup2.c 本身会打印 ErrorCode %d（含 208），只有设备直接
// 关闭通道时才落到 MOBILEBACKUP2_E_UNKNOWN_ERROR(-256)，所以这一行不携带根因，必须结合
// 会话是否停在授权等待来判断。整行匹配，避免备份内容伪造诊断。
const mobilebackup2UnknownErrorLine = "ERROR: Could not receive from mobilebackup2 (-256)"

// isAuthorizationPromptLine 只认工具打印的授权提示。文件传输行里出现同样的文字属于备份
// 内容，不是诊断（见 backup_failure_diagnostic_test.go 的 file text is not a diagnostic）。
func isAuthorizationPromptLine(line string) bool {
	if backupDirectionRE.MatchString(line) {
		return false
	}
	return strings.Contains(line, "Waiting for passcode") || strings.Contains(line, "entering the passcode on the device")
}

func (a *backupActivity) observe(line, stream string, at time.Time) (backupProgressUpdate, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	line = strings.TrimSpace(ansiRE.ReplaceAllString(line, ""))
	// Keep only a known terminal diagnostic; never persist raw tool output.
	if line == "ErrorCode 208: Device locked (MBErrorDomain/208)" {
		a.deviceLocked = true
	}
	// 随镜像分发的 libimobiledevice 工具没有 ErrorCode 208：设备在授权请求后中止会话时
	// 只报 mobilebackup2 (-256)（MOBILEBACKUP2_E_UNKNOWN_ERROR，本就不是具体根因）。
	// 只有会话仍停在授权等待时出现这一行，才说明设备没完成授权；一旦传输已经真正开始，
	// 后续的 (-256) 属于通道/传输失败，仍按通用失败处理。
	if isAuthorizationPromptLine(line) {
		a.awaitingAuth = true
	}
	if a.awaitingAuth && line == mobilebackup2UnknownErrorLine {
		a.deviceLocked = true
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
		// 协议阶段是权威信号：停在 waiting_authorization 才可能在授权上失败，
		// 一旦进入 waiting_device / sending / receiving，授权就已经完成。
		a.awaitingAuth = parts[2] == "waiting_authorization"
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
	env := append(os.Environ(), "IOSBK_BACKUP_ACTIVITY=1")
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
	network := isNetworkConnection(device.Connection)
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
	if commandErr != nil {
		var exitErr *exec.ExitError
		if activity.deviceLocked && errors.As(commandErr, &exitErr) {
			return fmt.Errorf("device locked: %w", commandErr)
		}
		return commandErr
	}
	if !activity.success {
		return errors.New("backup tool exited without confirming backup completion")
	}
	return nil
}
