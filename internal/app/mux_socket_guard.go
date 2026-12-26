package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

const (
	defaultUSBBusPath           = "/dev/bus/usb"
	defaultUSBMuxdSocketPath    = "/var/run/usbmuxd"
	defaultUSBMuxdPIDFilePath   = "/var/run/usbmuxd.pid"
	connectionErrSocketOccupied = "socket_occupied"
	usbSocketProbeDialTimeout   = 500 * time.Millisecond
)

var errUSBMuxSocketOccupied = errors.New("usb connection socket is occupied by an external mount or daemon")
var errUSBMuxdStopping = errors.New("previous bundled usbmuxd instance is still stopping")
var errUSBDisabled = fmt.Errorf("%w: local USB mode is disabled", errConnectionUnavailable)

// resolveEffectiveUSBMode 在进程启动期一次性固化不可变有效 USB 模式。
// auto 模式严禁隐式切入 external：仅探测 /dev/bus/usb 目录（存在 → local，不存在 → disabled）。
func resolveEffectiveUSBMode(mode string, stat func(string) (os.FileInfo, error)) string {
	switch mode {
	case usbModeLocal, usbModeExternal, usbModeDisabled:
		return mode
	default:
		if stat == nil {
			stat = os.Stat
		}
		if info, err := stat(defaultUSBBusPath); err == nil && info.IsDir() {
			return usbModeLocal
		}
		return usbModeDisabled
	}
}

func (app *application) effectiveUSBMode() string {
	if app == nil || app.usbMode == "" {
		return usbModeLocal
	}
	return app.usbMode
}

type usbSocketConflictKind string

const (
	usbSocketConflictNone           usbSocketConflictKind = ""
	usbSocketConflictMountPoint     usbSocketConflictKind = "mount_point"
	usbSocketConflictActiveListener usbSocketConflictKind = "active_listener"
	usbSocketConflictPIDLock        usbSocketConflictKind = "pid_lock"
	usbSocketConflictUnexpectedType usbSocketConflictKind = "unexpected_file_type"
	usbSocketConflictInspectFailed  usbSocketConflictKind = "inspect_failed"
)

// usbSocketProbeResult 描述启动内置 usbmuxd 前对目标 socket 与 pidfile 锁的归属检查结果。
type usbSocketProbeResult struct {
	Conflict           usbSocketConflictKind
	Detail             string
	RemoveStale        bool
	OwnProcessStopping bool
	staleInfo          os.FileInfo
}

func (app *application) usbMuxSocketPath() string {
	if app.usbSocketPath != "" {
		return app.usbSocketPath
	}
	return defaultUSBMuxdSocketPath
}

func (app *application) usbMuxEUID() int {
	if app != nil && app.usbEUID != nil {
		return app.usbEUID()
	}
	return os.Geteuid()
}

func (app *application) usbMuxPIDFile(socketPath string) string {
	if app.usbPIDFilePath != "" {
		return app.usbPIDFilePath
	}
	if socketPath == defaultUSBMuxdSocketPath {
		return defaultUSBMuxdPIDFilePath
	}
	return filepath.Join(filepath.Dir(socketPath), "usbmuxd.pid")
}

// usbMuxPrivatePIDFile 返回按当前 EUID 隔离的非 sticky 私有 pidfile 路径：
// 默认为 /var/run/iosbk-usb-<euid>/usbmuxd.pid，彻底规避固定单目录在非 tmpfs /var/run 上
// 10001 <-> 0:0 回滚切换时因属主冲突导致自锁。
func (app *application) usbMuxPrivatePIDFile(socketPath string) string {
	if app.usbPrivatePIDFilePath != "" {
		return app.usbPrivatePIDFilePath
	}
	baseDir := filepath.Dir(socketPath)
	if socketPath == defaultUSBMuxdSocketPath {
		baseDir = dirRun
	}
	return filepath.Join(baseDir, fmt.Sprintf("iosbk-usb-%d", app.usbMuxEUID()), "usbmuxd.pid")
}

func (app *application) readUSBMountInfo() ([]byte, error) {
	if app.readMountInfo != nil {
		return app.readMountInfo()
	}
	if runtime.GOOS != "linux" {
		return nil, nil
	}
	return os.ReadFile("/proc/self/mountinfo")
}

func (app *application) shouldGuardUSBMuxSocket() bool {
	return app.usbSocketGuard != nil || app.muxProcFactory == nil || app.usbSocketPath != "" || app.usbPIDFilePath != "" || app.usbPrivatePIDFilePath != "" || app.readMountInfo != nil
}

// probeUSBMuxSocket 是三合一只读探针的唯一收敛入口（被 muxd.go 三处调用点共享）：
//  1. 探测目标 socket（默认 /var/run/usbmuxd）；
//  2. 只读探测默认宿主 pidfile（/var/run/usbmuxd.pid，传 ownChildPID=0）；
//  3. 只读探测当前 EUID 私有 pidfile（/var/run/iosbk-usb-<euid>/usbmuxd.pid，传真实 ownChildPID）。
//
// 任一路命中冲突或自有旧进程仍在退出，均置 RemoveStale=false，绝不触碰磁盘。
func (app *application) probeUSBMuxSocket(ctx context.Context) (string, usbSocketProbeResult, []byte) {
	socketPath := app.usbMuxSocketPath()
	if app.usbSocketGuard != nil {
		return socketPath, app.usbSocketGuard(ctx, socketPath), nil
	}
	mountinfo, err := app.readUSBMountInfo()
	if err != nil {
		return socketPath, usbSocketProbeResult{
			Conflict: usbSocketConflictInspectFailed,
			Detail:   fmt.Sprintf("read mountinfo failed: %v", err),
		}, nil
	}
	app.mu.RLock()
	ownChildPID := app.usbMuxChildPID
	app.mu.RUnlock()
	defaultPIDPath := app.usbMuxPIDFile(socketPath)
	privatePIDPath := app.usbMuxPrivatePIDFile(socketPath)
	return socketPath, inspectUSBMuxdSocketAndPIDs(ctx, socketPath, defaultPIDPath, privatePIDPath, mountinfo, ownChildPID, app.usbMuxEUID()), mountinfo
}

// isExactMountPoint 检查 mountinfo 中是否存在与 target 精确匹配的挂载点，
// 同时兼容父目录为符号链接的场景（例如 /var/run -> /run）。
func isExactMountPoint(mountinfo []byte, target string) bool {
	if len(mountinfo) == 0 || target == "" {
		return false
	}
	clean := filepath.Clean(target)
	resolved := ""
	if dir, err := filepath.EvalSymlinks(filepath.Dir(clean)); err == nil {
		candidate := filepath.Join(dir, filepath.Base(clean))
		if candidate != clean {
			resolved = candidate
		}
	}
	for _, line := range strings.Split(string(mountinfo), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		mnt := filepath.Clean(unescapeMountField(fields[4]))
		if mnt == clean || (resolved != "" && mnt == resolved) {
			return true
		}
	}
	return false
}

// inspectUSBMuxdSocket 在不破坏外部 socket 的前提下判断路径是否可由内置 usbmuxd 接管：
// 1) 单文件精确挂载点 → 绝不 unlink，直接判定冲突；
// 2) 不存在 → 允许创建；非 unix socket 类型（如目录/普通文件/符号链接）→ 判定冲突；
// 3) 已有活跃监听者（Dial 成功）→ 判定冲突；
// 4) 仅当 Dial 返回 ECONNREFUSED 时，才视为本实例残留的陈旧 socket 允许清理；
// 5) 其他未知错误保守判定冲突，避免误删宿主机路径。
func inspectUSBMuxdSocket(ctx context.Context, path string, mountinfo []byte) usbSocketProbeResult {
	if isExactMountPoint(mountinfo, path) {
		return usbSocketProbeResult{
			Conflict: usbSocketConflictMountPoint,
			Detail:   "path is an exact bind mount",
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			parent := filepath.Dir(path)
			parentInfo, parentErr := os.Stat(parent)
			if parentErr != nil && !errors.Is(parentErr, os.ErrNotExist) {
				return usbSocketProbeResult{
					Conflict: usbSocketConflictInspectFailed,
					Detail:   fmt.Sprintf("parent dir stat failed: %v", parentErr),
				}
			}
			if parentErr == nil && !parentInfo.IsDir() {
				return usbSocketProbeResult{
					Conflict: usbSocketConflictUnexpectedType,
					Detail:   "socket parent path is not a directory",
				}
			}
			return usbSocketProbeResult{}
		}
		return usbSocketProbeResult{
			Conflict: usbSocketConflictInspectFailed,
			Detail:   fmt.Sprintf("lstat failed: %v", err),
		}
	}
	if info.Mode()&os.ModeSocket == 0 {
		return usbSocketProbeResult{
			Conflict: usbSocketConflictUnexpectedType,
			Detail:   fmt.Sprintf("unexpected file mode %s", info.Mode().Type().String()),
		}
	}

	probeCtx, cancel := context.WithTimeout(ctx, usbSocketProbeDialTimeout)
	defer cancel()
	dialer := net.Dialer{Timeout: usbSocketProbeDialTimeout}
	conn, dialErr := dialer.DialContext(probeCtx, "unix", path)
	if dialErr == nil {
		_ = conn.Close()
		return usbSocketProbeResult{
			Conflict: usbSocketConflictActiveListener,
			Detail:   "active unix socket listener detected",
		}
	}
	if errors.Is(dialErr, syscall.ECONNREFUSED) {
		return usbSocketProbeResult{RemoveStale: true, staleInfo: info}
	}
	if errors.Is(dialErr, os.ErrNotExist) {
		return usbSocketProbeResult{}
	}
	return usbSocketProbeResult{
		Conflict: usbSocketConflictInspectFailed,
		Detail:   fmt.Sprintf("socket probe failed: %v", dialErr),
	}
}

// inspectUSBMuxdPIDFile 在不修改或删除 pidfile 的前提下，通过 O_NOFOLLOW|O_NONBLOCK|O_CLOEXEC 打开后 fstat，
// 再用标准库 POSIX F_GETLK 检查是否存在其他进程持有的实例写锁：
// - ENOENT 视为无冲突；
// - 精确挂载点或非普通文件（符号链接、目录、FIFO、socket 等）视为冲突；
// - 若持锁 PID 与当前停止超时残留的自家子进程一致，标记为 OwnProcessStopping 而非误入 manual_required。
func inspectUSBMuxdPIDFile(pidPath string, mountinfo []byte, ownChildPID int) usbSocketProbeResult {
	if pidPath == "" {
		return usbSocketProbeResult{}
	}
	if isExactMountPoint(mountinfo, pidPath) {
		return usbSocketProbeResult{
			Conflict: usbSocketConflictMountPoint,
			Detail:   "pidfile is an exact bind mount",
		}
	}
	fd, err := syscall.Open(pidPath, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return usbSocketProbeResult{}
		}
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EMLINK) || errors.Is(err, syscall.EISDIR) ||
			errors.Is(err, syscall.ENXIO) || errors.Is(err, syscall.EOPNOTSUPP) {
			return usbSocketProbeResult{
				Conflict: usbSocketConflictUnexpectedType,
				Detail:   fmt.Sprintf("pidfile has unexpected file type: %v", err),
			}
		}
		return usbSocketProbeResult{
			Conflict: usbSocketConflictInspectFailed,
			Detail:   fmt.Sprintf("open pidfile failed: %v", err),
		}
	}
	defer syscall.Close(fd)

	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return usbSocketProbeResult{
			Conflict: usbSocketConflictInspectFailed,
			Detail:   fmt.Sprintf("fstat pidfile failed: %v", err),
		}
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		return usbSocketProbeResult{
			Conflict: usbSocketConflictUnexpectedType,
			Detail:   fmt.Sprintf("pidfile is not a regular file (mode=%#o)", st.Mode&syscall.S_IFMT),
		}
	}

	flock := syscall.Flock_t{
		Type:   syscall.F_WRLCK,
		Whence: io.SeekStart,
		Start:  0,
		Len:    0,
	}
	if err := syscall.FcntlFlock(uintptr(fd), syscall.F_GETLK, &flock); err != nil {
		return usbSocketProbeResult{
			Conflict: usbSocketConflictInspectFailed,
			Detail:   fmt.Sprintf("fcntl F_GETLK on pidfile failed: %v", err),
		}
	}
	if flock.Type != syscall.F_UNLCK {
		if ownChildPID > 0 && int(flock.Pid) == ownChildPID {
			return usbSocketProbeResult{
				OwnProcessStopping: true,
				Detail:             fmt.Sprintf("previous bundled usbmuxd pid=%d is still stopping", ownChildPID),
			}
		}
		return usbSocketProbeResult{
			Conflict: usbSocketConflictPIDLock,
			Detail:   fmt.Sprintf("pidfile locked by external process pid=%d", flock.Pid),
		}
	}
	return usbSocketProbeResult{}
}

// inspectUSBMuxdPrivatePIDDir 只读检查私有 EUID pidfile 子目录（若已存在）：
// 拒绝符号链接、非目录、sticky 目录或异主预建目录。
func inspectUSBMuxdPrivatePIDDir(dir string, euid int) usbSocketProbeResult {
	if dir == "" {
		return usbSocketProbeResult{}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return usbSocketProbeResult{}
		}
		return usbSocketProbeResult{
			Conflict: usbSocketConflictInspectFailed,
			Detail:   fmt.Sprintf("lstat private pid dir failed: %v", err),
		}
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return usbSocketProbeResult{
			Conflict: usbSocketConflictUnexpectedType,
			Detail:   fmt.Sprintf("private pid dir %s is not a regular directory", dir),
		}
	}
	if info.Mode()&os.ModeSticky != 0 {
		return usbSocketProbeResult{
			Conflict: usbSocketConflictUnexpectedType,
			Detail:   fmt.Sprintf("private pid dir %s must not have sticky bit set", dir),
		}
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != euid {
		return usbSocketProbeResult{
			Conflict: usbSocketConflictInspectFailed,
			Detail:   fmt.Sprintf("private pid dir %s owned by uid %d, expected euid %d", dir, st.Uid, euid),
		}
	}
	return usbSocketProbeResult{}
}

// inspectUSBMuxdSocketAndPID 联合检查 socket 路径与单个 pidfile 锁状态；
// 即使 socket 返回 ECONNREFUSED，只要 pidfile 被外部进程持锁或异常，也绝不允许清理任何文件。
func inspectUSBMuxdSocketAndPID(ctx context.Context, socketPath, pidPath string, mountinfo []byte, ownChildPID int) usbSocketProbeResult {
	sockProbe := inspectUSBMuxdSocket(ctx, socketPath, mountinfo)
	if sockProbe.Conflict != usbSocketConflictNone {
		return sockProbe
	}
	pidProbe := inspectUSBMuxdPIDFile(pidPath, mountinfo, ownChildPID)
	if pidProbe.OwnProcessStopping || pidProbe.Conflict != usbSocketConflictNone {
		pidProbe.RemoveStale = false
		return pidProbe
	}
	return sockProbe
}

// inspectUSBMuxdSocketAndPIDs 执行三合一只读探针：
// 1) 目标 socket；2) 默认宿主 pidfile（ownChildPID=0）；3) EUID 私有 pidfile（真实 ownChildPID）。
func inspectUSBMuxdSocketAndPIDs(ctx context.Context, socketPath, defaultPIDPath, privatePIDPath string, mountinfo []byte, ownChildPID, euid int) usbSocketProbeResult {
	sockProbe := inspectUSBMuxdSocket(ctx, socketPath, mountinfo)
	if sockProbe.Conflict != usbSocketConflictNone {
		return sockProbe
	}
	cleanDefault := ""
	if defaultPIDPath != "" {
		cleanDefault = filepath.Clean(defaultPIDPath)
	}
	cleanPrivate := ""
	if privatePIDPath != "" {
		cleanPrivate = filepath.Clean(privatePIDPath)
	}
	if cleanDefault != "" && cleanDefault != cleanPrivate {
		// 内置 usbmuxd 仅使用 EUID 私有 pidfile，默认 /var/run/usbmuxd.pid 上任何持锁均视为宿主进程。
		defaultProbe := inspectUSBMuxdPIDFile(cleanDefault, mountinfo, 0)
		if defaultProbe.OwnProcessStopping || defaultProbe.Conflict != usbSocketConflictNone {
			defaultProbe.RemoveStale = false
			return defaultProbe
		}
	}
	if cleanPrivate != "" {
		dirProbe := inspectUSBMuxdPrivatePIDDir(filepath.Dir(cleanPrivate), euid)
		if dirProbe.Conflict != usbSocketConflictNone {
			dirProbe.RemoveStale = false
			return dirProbe
		}
		privateProbe := inspectUSBMuxdPIDFile(cleanPrivate, mountinfo, ownChildPID)
		if privateProbe.OwnProcessStopping || privateProbe.Conflict != usbSocketConflictNone {
			privateProbe.RemoveStale = false
			return privateProbe
		}
	}
	return sockProbe
}

func sanitizeSocketGuardDetail(detail string) string {
	cleaned := strings.TrimSpace(strings.NewReplacer("\r", " ", "\n", " ", "\t", " ").Replace(detail))
	if len(cleaned) > 160 {
		cleaned = cleaned[:157] + "..."
	}
	if cleaned == "" {
		return "none"
	}
	return cleaned
}

// markUSBMuxConflict 将本地 USB 服务切入降级状态：不清理外部 socket、不拉起内置 usbmuxd、
// 不做无意义自动重启；Wi-Fi（netmuxd）与远程连接器继续独立工作。
func (app *application) markUSBMuxConflict(socketPath string, probe usbSocketProbeResult) {
	now := app.nowTime()
	app.mu.Lock()
	app.usbMuxConflict = true
	app.usbMuxConflictKind = probe.Conflict
	s := &app.connectionServices[connectionUSB]
	// 递增代次以作废任何在途扫描或恢复验证结果，防止旧观测覆盖降级状态。
	s.generation++
	s.health = "unhealthy"
	s.phase = "manual_required"
	s.code = connectionErrSocketOccupied
	if s.failures < 3 {
		s.failures = 3
	}
	s.healthySince = time.Time{}
	s.nextAttempt = time.Time{}
	s.sequence++
	s.scan = connectionScan{
		err:        errUSBMuxSocketOccupied,
		code:       connectionErrSocketOccupied,
		sequence:   s.sequence,
		generation: s.generation,
		completed:  now,
	}
	app.connectionRevision++
	for udid, d := range app.devices {
		if !d.remoteConnection && !isNetworkConnection(d.Connection) {
			d.PresenceUnknown = true
			delete(app.devicePresenceMissingSince, udid)
			delete(app.deviceOfflineSince, udid)
		}
	}
	app.mu.Unlock()

	app.addErrorLog("SYSTEM", fmt.Sprintf(
		"event=usb.socket_occupied path=%s kind=%s detail=%q action=\"usb degraded; remove external %s mount or stop host usbmuxd to use bundled usbmuxd\"",
		socketPath, probe.Conflict, sanitizeSocketGuardDetail(probe.Detail), defaultUSBMuxdSocketPath,
	))
	app.broadcastStatus()
}

func (app *application) clearUSBMuxConflict() {
	app.mu.Lock()
	wasConflict := app.usbMuxConflict
	app.usbMuxConflict = false
	app.usbMuxConflictKind = usbSocketConflictNone
	if s := &app.connectionServices[connectionUSB]; s.code == connectionErrSocketOccupied {
		s.code = ""
		if s.phase == "manual_required" {
			s.phase = "idle"
		}
	}
	if wasConflict {
		app.connectionRevision++
	}
	app.mu.Unlock()
}

// prepareUSBMuxDWithProbe 创建必要目录并仅清理经探测确认可安全移除的陈旧文件。
// 绝不盲删单文件挂载点、活跃 socket 或未知文件类型；删除前再次校验 inode 一致性以收缩竞态窗口。
func (app *application) prepareUSBMuxDWithProbe(ctx context.Context, socketPath string, probe usbSocketProbeResult, mountinfo []byte) (usbSocketProbeResult, error) {
	parentDir := filepath.Dir(socketPath)
	if socketPath == defaultUSBMuxdSocketPath {
		parentDir = dirRun
		if err := os.MkdirAll(dirLockdown, 0700); err != nil {
			app.addWarnLog("SYSTEM", fmt.Sprintf("event=usb.lockdown_dir_prepare_failed error=%v", err))
		}
	}
	if err := os.MkdirAll(parentDir, 0755); err != nil {
		return usbSocketProbeResult{
			Conflict: usbSocketConflictInspectFailed,
			Detail:   fmt.Sprintf("prepare socket dir failed: %v", err),
		}, errUSBMuxSocketOccupied
	}
	if parentInfo, err := os.Stat(parentDir); err != nil || !parentInfo.IsDir() {
		detail := "socket parent path is not a directory"
		if err != nil {
			detail = fmt.Sprintf("socket parent stat failed: %v", err)
		}
		return usbSocketProbeResult{
			Conflict: usbSocketConflictInspectFailed,
			Detail:   detail,
		}, errUSBMuxSocketOccupied
	}

	privatePIDDir := filepath.Dir(app.usbMuxPrivatePIDFile(socketPath))
	if err := prepareUSBMuxPrivatePIDDir(privatePIDDir, app.usbMuxEUID()); err != nil {
		return usbSocketProbeResult{
			Conflict: usbSocketConflictInspectFailed,
			Detail:   fmt.Sprintf("prepare private pid dir failed: %v", err),
		}, errUSBMuxSocketOccupied
	}

	if probe.RemoveStale {
		curInfo, statErr := os.Lstat(socketPath)
		if statErr == nil {
			if curInfo.Mode()&os.ModeSocket == 0 {
				return usbSocketProbeResult{
					Conflict: usbSocketConflictUnexpectedType,
					Detail:   "socket path changed to non-socket before cleanup",
				}, errUSBMuxSocketOccupied
			}
			if probe.staleInfo != nil && !os.SameFile(probe.staleInfo, curInfo) {
				return usbSocketProbeResult{
					Conflict: usbSocketConflictActiveListener,
					Detail:   "socket inode changed before cleanup",
				}, errUSBMuxSocketOccupied
			}
			if err := os.Remove(socketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				kind := usbSocketConflictInspectFailed
				if errors.Is(err, syscall.EBUSY) {
					kind = usbSocketConflictMountPoint
				}
				return usbSocketProbeResult{
					Conflict: kind,
					Detail:   fmt.Sprintf("remove stale socket failed: %v", err),
				}, errUSBMuxSocketOccupied
			}
			app.addDebugLog("SYSTEM", fmt.Sprintf("event=service.stale_file_removed path=%s", socketPath))
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return usbSocketProbeResult{
				Conflict: usbSocketConflictInspectFailed,
				Detail:   fmt.Sprintf("re-stat stale socket failed: %v", statErr),
			}, errUSBMuxSocketOccupied
		}
	}

	// 不删除 /var/run/usbmuxd.pid 或私有 pidfile（由 usbmuxd 自身经 POSIX fcntl 实例锁管理，避免破坏已有锁的 inode）。
	return usbSocketProbeResult{}, nil
}

// prepareUSBMuxPrivatePIDDir 确保 EUID 隔离的 pidfile 子目录存在且严格为非 sticky 0700、属主匹配当前 EUID。
func prepareUSBMuxPrivatePIDDir(dir string, euid int) error {
	dir = filepath.Clean(dir)
	if !filepath.IsAbs(dir) || dir == string(filepath.Separator) {
		return fmt.Errorf("private pid dir must be a dedicated absolute path: %q", dir)
	}
	if info, err := os.Lstat(dir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("private pid dir %s is not a regular directory", dir)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	} else {
		return err
	}
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("private pid dir %s is not a directory", dir)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != euid {
		return fmt.Errorf("private pid dir %s owned by uid %d, expected euid %d", dir, st.Uid, euid)
	}
	if info.Mode()&os.ModeSticky != 0 {
		return fmt.Errorf("private pid dir %s must not have sticky bit set", dir)
	}
	if info.Mode().Perm() != 0o700 || info.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
		if err := f.Chmod(0o700); err != nil {
			return err
		}
	}
	return nil
}
