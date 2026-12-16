package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	defaultUSBMuxdSocketPath    = "/var/run/usbmuxd"
	connectionErrSocketOccupied = "socket_occupied"
	usbSocketProbeDialTimeout   = 500 * time.Millisecond
)

var errUSBMuxSocketOccupied = errors.New("usb connection socket is occupied by an external mount or daemon")

type usbSocketConflictKind string

const (
	usbSocketConflictNone           usbSocketConflictKind = ""
	usbSocketConflictMountPoint     usbSocketConflictKind = "mount_point"
	usbSocketConflictActiveListener usbSocketConflictKind = "active_listener"
	usbSocketConflictUnexpectedType usbSocketConflictKind = "unexpected_file_type"
	usbSocketConflictInspectFailed  usbSocketConflictKind = "inspect_failed"
)

// usbSocketProbeResult 描述启动内置 usbmuxd2 前对目标 socket 路径的归属检查结果。
type usbSocketProbeResult struct {
	Conflict    usbSocketConflictKind
	Detail      string
	RemoveStale bool
	staleInfo   os.FileInfo
}

func (app *application) usbMuxSocketPath() string {
	if app.usbSocketPath != "" {
		return app.usbSocketPath
	}
	return defaultUSBMuxdSocketPath
}

func (app *application) shouldGuardUSBMuxSocket() bool {
	return app.usbSocketGuard != nil || app.muxProcFactory == nil || app.usbSocketPath != ""
}

func (app *application) probeUSBMuxSocket(ctx context.Context) (string, usbSocketProbeResult, []byte) {
	socketPath := app.usbMuxSocketPath()
	if app.usbSocketGuard != nil {
		return socketPath, app.usbSocketGuard(ctx, socketPath), nil
	}
	mountinfo, _ := os.ReadFile("/proc/self/mountinfo")
	return socketPath, inspectUSBMuxdSocket(ctx, socketPath, mountinfo), mountinfo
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

// inspectUSBMuxdSocket 在不破坏外部 socket 的前提下判断路径是否可由内置 usbmuxd2 接管：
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

// markUSBMuxConflict 将本地 USB 服务切入降级状态：不清理外部 socket、不拉起内置 usbmuxd2、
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
		logical := connectionUSB
		if d.remoteConnection {
			logical = connectionRemote
		} else if isNetworkConnection(d.Connection) {
			logical = connectionWiFi
		}
		if app.connectionBackend(logical) == connectionUSB {
			d.PresenceUnknown = true
			delete(app.devicePresenceMissingSince, udid)
			delete(app.deviceOfflineSince, udid)
		}
	}
	app.mu.Unlock()

	app.addErrorLog("SYSTEM", fmt.Sprintf(
		"event=usb.socket_occupied path=%s kind=%s detail=%q action=\"usb degraded; remove external %s mount or stop host usbmuxd to use bundled usbmuxd2\"",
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
		if err := os.MkdirAll(dirLockdown, 0755); err != nil {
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

	if socketPath != defaultUSBMuxdSocketPath {
		return usbSocketProbeResult{}, nil
	}

	// 仅在默认容器路径下谨慎清理历史遗留的 pid 与辅助 socket 文件。
	const pidFile = "/var/run/usbmuxd.pid"
	if !isExactMountPoint(mountinfo, pidFile) {
		if info, err := os.Lstat(pidFile); err == nil && info.Mode().IsRegular() {
			if err := os.Remove(pidFile); err == nil {
				app.addDebugLog("SYSTEM", fmt.Sprintf("event=service.stale_file_removed path=%s", pidFile))
			}
		}
	}
	for _, legacySock := range []string{"/var/run/usbmuxd.sock", "/tmp/usbmuxd.sock"} {
		legacyProbe := inspectUSBMuxdSocket(ctx, legacySock, mountinfo)
		if legacyProbe.Conflict == usbSocketConflictNone && legacyProbe.RemoveStale {
			if err := os.Remove(legacySock); err == nil {
				app.addDebugLog("SYSTEM", fmt.Sprintf("event=service.stale_file_removed path=%s", legacySock))
			}
		}
	}
	return usbSocketProbeResult{}, nil
}
