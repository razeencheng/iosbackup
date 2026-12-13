package app

// 提前触发设备解锁。
//
// 背景：一次手动备份的固定顺序是「本地准备（扫描上一代 + 克隆工作区）→ 启动
// idevicebackup2 → 设备要求输入锁屏密码」。上一代备份越大，准备越久（55GB
// 实测约 4 分半），用户要在手机边上干等这么久才会看到密码提示。
//
// iOS 的解锁要求由「访问备份服务」触发，而不是由 idevicebackup2 本身触发。
// 因此这里在请求受理后立刻对 com.apple.mobile.backup 做一次只读访问，让手机
// 尽早弹提示；本地准备照常并行进行，两者互不等待。
//
// 边界：
//   - 只针对手动备份。自动备份通常在夜间无人值守，主动点亮屏幕没有意义。
//   - 只读查询，不启动、不修改任何备份会话；失败一律忽略，绝不影响备份本身。
//   - 与备份命令共享设备会话时要串行：准备结束后 runBackupJob 会等这次探测收尾。

import (
	"context"
	"strings"
	"time"
)

// backupUnlockWarmupTimeout 比 12s 的短命令超时更宽，覆盖无线连接建立会话的耗时；
// 探测本身很快，超时只用于兜底，避免准备早已完成却被一次卡住的连接拖住。
const backupUnlockWarmupTimeout = 20 * time.Second

// beginUnlockWarmup 异步触发一次解锁提示，返回的 channel 在探测收尾后关闭。
// 调用方在启动备份命令前等待它，避免两个会话同时占用设备。
func (app *application) beginUnlockWarmup(job *backupJob) <-chan struct{} {
	done := make(chan struct{})
	if job == nil || job.automatic || job.device == nil {
		close(done)
		return done
	}
	dev := cloneDevice(job.device)
	if dev == nil || !dev.IsOnline {
		close(done)
		return done
	}
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(job.ctx, backupUnlockWarmupTimeout)
		defer cancel()
		// 备份服务是受保护服务：锁屏时访问它，iOS 才会提示解锁。
		out, err := app.runIdeviceCmd(ctx, cmdKindShort, dev, cmdIdeviceInfo, "-q", "com.apple.mobile.backup", "-k", "WillEncrypt")
		if err == nil {
			return
		}
		if ctx.Err() != nil && job.ctx.Err() != nil {
			return
		}
		detail := strings.TrimSpace(string(out))
		if detail == "" {
			detail = err.Error()
		}
		if !backupUnlockRequired(detail) {
			return
		}
		app.addInfoLog(job.udid, "event=backup.unlock_warmup detail="+detail)
		app.markBackupWaitingAuthorization(job)
	}()
	return done
}

// backupUnlockRequired 只认设备明确报告的锁定状态，避免把网络抖动误报成「请解锁」。
func backupUnlockRequired(detail string) bool {
	lowered := strings.ToLower(detail)
	for _, marker := range []string{"device is locked", "device locked", "passcode", "please unlock", "passwordprotected"} {
		if strings.Contains(lowered, marker) {
			return true
		}
	}
	return false
}

// markBackupWaitingAuthorization 让页面在本地准备期间就显示「等待手机授权」，
// 而不是等 idevicebackup2 启动后才提示。
func (app *application) markBackupWaitingAuthorization(job *backupJob) {
	if job == nil {
		return
	}
	at := app.nowTime()
	app.mu.Lock()
	if app.backupJobs[job.udid] != job || job.finished {
		app.mu.Unlock()
		return
	}
	progress := app.backupProgress[job.udid]
	progress.State = backupProgressPreparing
	progress.Phase = "waiting_authorization"
	progress.UnlockPending = true
	progress.UpdatedAt = at
	app.backupProgress[job.udid] = progress
	app.mu.Unlock()
	app.recordBackupActivity(job.id, backupProgressUpdate{Phase: "waiting_authorization"})
	app.broadcastStatus()
}

// clearBackupUnlockPending 在备份命令接管后取消提示：
// 之后是否等待解锁由命令自身的 waiting_authorization 阶段决定。
func (app *application) clearBackupUnlockPending(udid, jobID string) {
	app.mu.Lock()
	if job := app.backupJobs[udid]; job != nil && job.id != jobID {
		app.mu.Unlock()
		return
	}
	progress := app.backupProgress[udid]
	if !progress.UnlockPending {
		app.mu.Unlock()
		return
	}
	progress.UnlockPending = false
	app.backupProgress[udid] = progress
	app.mu.Unlock()
	app.broadcastStatus()
}
