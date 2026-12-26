package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"

	"iosbackup/internal/i18n"
)

// RestoreOptions 恢复选项（映射 idevicebackup2 restore 的 --flag）。
type restoreOptions struct {
	System   bool `json:"system"`    // --system  恢复系统文件
	Settings bool `json:"settings"`  // --settings 恢复设备设置
	Reboot   bool `json:"reboot"`    // 默认 true；false → --no-reboot
	Remove   bool `json:"remove"`    // --remove  移除未恢复项
	SkipApps bool `json:"skip_apps"` // --skip-apps 不重装 App
	Copy     bool `json:"copy"`      // --copy    恢复前复制备份目录
}

// acquireDeviceOp 校验设备可用并占用备份槽（防与自动备份/其它设备操作并发）。
// 返回设备副本、备份目录、释放函数。调用方务必 defer release()。
func (app *application) acquireDeviceOp(udid string) (device *device, dir string, release func(), err error) {
	app.mu.Lock()
	defer app.mu.Unlock()

	if err := app.deviceRemovalBlockedUnsafe(udid); err != nil {
		return nil, "", nil, err
	}
	if app.backupInProgress[udid] || app.sealingInProgress[udid] {
		return nil, "", nil, i18n.NewError(i18n.Busy, nil)
	}
	dev, ok := app.devices[udid]
	if !ok {
		return nil, "", nil, i18n.NewError(i18n.DeviceNotFound, nil)
	}
	if !dev.IsOnline {
		return nil, "", nil, i18n.NewError(i18n.DeviceOffline, nil)
	}

	if err := app.connectionAdmissionUnsafe(dev); err != nil {
		return nil, "", nil, err
	}
	dir = dirBackups
	if cfg, ok := app.configs[udid]; ok && cfg.BackupDirectory != "" {
		dir = cfg.BackupDirectory
	}

	app.backupInProgress[udid] = true
	devCopy := *dev
	release = func() {
		app.mu.Lock()
		delete(app.backupInProgress, udid)
		app.mu.Unlock()
		app.wakeBackupIndex()
		app.warmController().wakeIfPending()
	}
	return &devCopy, dir, release, nil
}

// SetBackupEncryption 开/关设备备份加密。密码经 env BACKUP_PASSWORD（绝不进 argv/日志）。
// 变更前保留版本化凭据；关闭成功后仅删除当前密码别名。
func (app *application) SetBackupEncryption(ctx context.Context, udid string, enable bool, password string) error {
	if password == "" {
		return i18n.NewError(i18n.EncryptionPasswordRequired, nil)
	}
	// 开启加密要存密码 → 必须有可用 secretStore（否则密码无处安全保存）
	if enable && (app.secretStore == nil || !app.secretStore.Available()) {
		return errEncryptionUnavailable
	}
	if err := app.checkDeviceSealingAdmission(ctx, udid, false, true); err != nil {
		return err
	}

	device, _, release, err := app.acquireDeviceOp(udid)
	if err != nil {
		return err
	}
	defer release()
	// 占槽后即抢占并失效旧代热副本，避免在途预热占租约/opMu 或命令失败后残留不可复用副本。
	releaseWarm, err := app.invalidateAndPreemptWarmWork(ctx, udid)
	if err != nil {
		return operationError(i18n.EncryptionFailed, err, "")
	}
	defer releaseWarm()
	// 占槽后再复核一次待封存准入，消除预检与占槽之间被并发备份插入的 TOCTOU 窗口。
	if err := app.checkDeviceSealingAdmission(ctx, udid, false, true); err != nil {
		return err
	}

	state := "off"
	if enable {
		state = "on"
	}
	app.addWarnLog(udid, fmt.Sprintf("event=encryption.started state=%s", state))

	action, oldPW, newPW := "enable", "", password
	if !enable {
		action, oldPW, newPW = "disable", password, ""
	}
	generations := app.generationRegistry()
	changeID, err := generations.begin(udid, action, oldPW, newPW)
	if err != nil {
		return operationError(i18n.EncryptionFailed, err, "")
	}

	env := []string{"BACKUP_PASSWORD=" + password}
	out, err := app.runIdeviceCmdBoundedEnv(ctx, cmdKindLong, device, env, cmdIdevicebackup2, "encryption", state)
	if err != nil {
		app.reconcileUnstartedEncryption(udid, changeID, err)
		return operationError(i18n.EncryptionFailed, err, cleanBackupOutput(out))
	}

	// 手机已成功时，元数据失败保留此前写入的待核对意图和旧密码。
	if e := generations.finish(udid, changeID); e != nil {
		message := fmt.Sprintf("event=encryption.password_store_failed Encryption changed but local generation needs reconciliation error=%v", e)
		app.addErrorLog(udid, message)
		app.notifySystemEvent("encryption_password_store_failed", map[string]string{"device_name": device.Name, "diagnostics": message})
	}
	app.addInfoLog(udid, fmt.Sprintf("event=encryption.completed state=%s", map[bool]string{true: "on", false: "off"}[enable]))
	return nil
}

// ChangeBackupPassword 修改设备备份密码。旧/新密码经 env（BACKUP_PASSWORD/BACKUP_PASSWORD_NEW），不进 argv。
func (app *application) ChangeBackupPassword(ctx context.Context, udid, oldPw, newPw string) error {
	if oldPw == "" || newPw == "" {
		return i18n.NewError(i18n.PasswordsRequired, nil)
	}
	if app.secretStore == nil || !app.secretStore.Available() {
		return errEncryptionUnavailable
	}
	if err := app.checkDeviceSealingAdmission(ctx, udid, false, true); err != nil {
		return err
	}

	device, _, release, err := app.acquireDeviceOp(udid)
	if err != nil {
		return err
	}
	defer release()
	// 占槽后即抢占并失效旧代热副本，避免在途预热占租约/opMu 或改密失败后残留不可复用副本。
	releaseWarm, err := app.invalidateAndPreemptWarmWork(ctx, udid)
	if err != nil {
		return operationError(i18n.PasswordChangeFailed, err, "")
	}
	defer releaseWarm()
	// 占槽后再复核一次待封存准入，消除预检与占槽之间被并发备份插入的 TOCTOU 窗口。
	if err := app.checkDeviceSealingAdmission(ctx, udid, false, true); err != nil {
		return err
	}

	app.addWarnLog(udid, "event=encryption.password_change_started")
	generations := app.generationRegistry()
	changeID, err := generations.begin(udid, "change", oldPw, newPw)
	if err != nil {
		return operationError(i18n.PasswordChangeFailed, err, "")
	}
	env := []string{"BACKUP_PASSWORD=" + oldPw, "BACKUP_PASSWORD_NEW=" + newPw}
	out, err := app.runIdeviceCmdBoundedEnv(ctx, cmdKindLong, device, env, cmdIdevicebackup2, "changepw")
	if err != nil {
		app.reconcileUnstartedEncryption(udid, changeID, err)
		return operationError(i18n.PasswordChangeFailed, err, cleanBackupOutput(out))
	}

	if e := generations.finish(udid, changeID); e != nil {
		message := fmt.Sprintf("event=encryption.password_store_failed Password changed but new password could not be stored error=%v", e)
		app.addErrorLog(udid, message)
		app.notifySystemEvent("password_store_failed", map[string]string{"device_name": device.Name, "diagnostics": message})
	}
	app.addInfoLog(udid, "event=encryption.password_changed")
	return nil
}

func (app *application) reconcileUnstartedEncryption(udid, changeID string, commandErr error) {
	var executableErr *exec.Error
	var pathErr *os.PathError
	if !errors.As(commandErr, &executableErr) && !(errors.As(commandErr, &pathErr) && pathErr.Op == "fork/exec") {
		return
	}
	if err := app.generationRegistry().cancelUnstarted(udid, changeID); err != nil {
		app.addErrorLog(udid, fmt.Sprintf("event=encryption.unstarted_reconcile_failed error=%v", err))
	}
}

// Restore 把备份恢复到设备（**破坏性**，长操作）。password 经 env（加密备份需要）。
// 注意：调用前必须已通过多重确认与 RestoreEnabled 检查（见 handleRestore）。
func (app *application) Restore(ctx context.Context, udid, password string, opts restoreOptions) error {
	device, dir, release, err := app.acquireDeviceOp(udid)
	if err != nil {
		return err
	}
	defer release()

	restoreCtx, cancelRestore := context.WithTimeout(ctx, historyIOTimeout)
	defer cancelRestore()
	dir, cleanupSource, err := app.prepareHistoryRestore(restoreCtx, udid, dir)
	if err != nil {
		return err
	}
	defer cleanupSource()
	// 六小时上限仅约束本地准备，设备恢复继续沿用调用方的取消与截止时间。
	restoreCtx, releaseWriter, err := app.historyWorkWriterContext(ctx, udid, dir)
	if err != nil {
		return err
	}
	defer releaseWriter()
	args := []string{"restore", dir}
	if opts.System {
		args = append(args, "--system")
	}
	if opts.Settings {
		args = append(args, "--settings")
	}
	if !opts.Reboot {
		args = append(args, "--no-reboot")
	}
	if opts.Remove {
		args = append(args, "--remove")
	}
	if opts.SkipApps {
		args = append(args, "--skip-apps")
	}
	if opts.Copy {
		args = append(args, "--copy")
	}

	var env []string
	if password != "" {
		env = append(env, "BACKUP_PASSWORD="+password)
	}

	app.addWarnLog(udid, fmt.Sprintf("event=restore.started Destructive restore directory=%s system=%v settings=%v reboot=%v",
		dir, opts.System, opts.Settings, opts.Reboot))
	out, err := app.runIdeviceCmdBoundedEnv(restoreCtx, cmdKindLong, device, env, cmdIdevicebackup2, args...)
	if err != nil {
		return operationError(i18n.RestoreFailed, err, cleanBackupOutput(out))
	}
	app.addWarnLog(udid, "event=restore.completed")
	return nil
}
