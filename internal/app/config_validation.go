package app

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"iosbackup/internal/i18n"
)

var udidPattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,128}$`)

func validateBackupConfig(cfg backupConfig, allowedRoots []string) error {
	return validateBackupConfigWithOptions(cfg, allowedRoots, false)
}

// validateBackupConfigForLoad 用于启动加载既有持久化配置：
// 当 /backups 或单个设备目录因权限收紧/尚未授权给当前 UID 而返回 EACCES 时，
// 退回到最近可访问祖先解析符号链接并校验词法包含关系，避免把合法配置误判为损坏而阻断启动；
// 但若路径本身是符号链接或逃逸 allowedRoots，仍严格拒绝。写入路径（Put/Replace/API）始终走严格的 validateBackupConfig。
func validateBackupConfigForLoad(cfg backupConfig, allowedRoots []string) error {
	return validateBackupConfigWithOptions(cfg, allowedRoots, true)
}

// ensureBackupDirectoryVerified 对启动阶段因权限不足而走降级校验的备份目录执行严格重验，
// 防止挂载权限恢复后经由未解析的符号链接写入或读取 allowedRoots 之外的路径。
func (app *application) ensureBackupDirectoryVerified(udid string, cfg backupConfig) error {
	if !cfg.backupDirValidationDeferred {
		return nil
	}
	allowedRoots := []string{app.paths.BackupsRoot}
	if app.configStore != nil && len(app.configStore.allowedRoots) > 0 {
		allowedRoots = app.configStore.allowedRoots
	}
	if err := validateBackupConfig(cfg, allowedRoots); err != nil {
		return err
	}
	app.mu.Lock()
	if cur := app.configs[udid]; cur != nil && cur.BackupDirectory == cfg.BackupDirectory {
		cur.backupDirValidationDeferred = false
	}
	app.mu.Unlock()
	return nil
}

func validateBackupConfigWithOptions(cfg backupConfig, allowedRoots []string, allowPermissionFallback bool) error {
	if _, err := cfg.History.Normalize(); err != nil {
		return i18n.NewError(i18n.ConfigInvalid, nil)
	}
	if !udidPattern.MatchString(cfg.UDID) {
		return i18n.NewError(i18n.InvalidUDID, nil)
	}
	if err := validateClock("start_time", cfg.StartTime); err != nil {
		return err
	}
	if err := validateClock("end_time", cfg.EndTime); err != nil {
		return err
	}
	if cfg.BackupInterval < 1 || cfg.BackupInterval > 720 {
		return i18n.NewError(i18n.BackupIntervalRange, map[string]any{"min": 1, "max": 720})
	}
	if cfg.MinBatteryLevel < 0 || cfg.MinBatteryLevel > 100 {
		return i18n.NewError(i18n.BatteryLevelRange, map[string]any{"min": 0, "max": 100})
	}
	if cfg.BackupDirectory == "" || !safeBackupRootWithOptions(cfg.BackupDirectory, allowPermissionFallback) || !pathWithinRootsWithOptions(cfg.BackupDirectory, allowedRoots, allowPermissionFallback) {
		return i18n.NewError(i18n.BackupDirectoryNotAllowed, nil)
	}
	if cfg.NetworkAddress != "" {
		if _, err := parseDeviceNetworkAddress(cfg.NetworkAddress); err != nil {
			return fmt.Errorf("network_address %w", err)
		}
	}
	return nil
}

// parseDeviceNetworkAddress 只接受可作为远端 iOS 设备地址的 IP 字面量。
// 必须在任何 Dial/DNS 前调用，避免把管理 API 变成主机名解析器或特殊地址探针。
func parseDeviceNetworkAddress(value string) (netip.Addr, error) {
	addr, err := netip.ParseAddr(strings.TrimSpace(value))
	if err != nil {
		return netip.Addr{}, &i18n.Error{Code: i18n.IPInvalid, Detail: err.Error(), Cause: err}
	}
	addr = addr.Unmap()
	if addr.IsUnspecified() || addr.IsLoopback() || addr.IsMulticast() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.String() == "255.255.255.255" {
		return netip.Addr{}, i18n.NewError(i18n.IPNotAllowed, nil)
	}
	return addr, nil
}

func validateClock(field, value string) error {
	parsed, err := time.Parse("15:04", value)
	if err != nil || parsed.Format("15:04") != value {
		return i18n.NewError(i18n.InvalidClock, map[string]any{"field": field})
	}
	return nil
}

func pathWithinRoots(path string, roots []string) bool {
	return pathWithinRootsWithOptions(path, roots, false)
}

func pathWithinRootsWithOptions(path string, roots []string, allowPermissionFallback bool) bool {
	path, err := resolvePathForContainmentWithOptions(path, allowPermissionFallback)
	if err != nil {
		return false
	}
	for _, root := range roots {
		root, err = resolvePathForContainmentWithOptions(root, allowPermissionFallback)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(root, path)
		if err == nil && rel != ".." && !filepath.IsAbs(rel) && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// resolvePathForContainment 解析已存在路径段中的符号链接，同时允许最终目录尚未创建。
func resolvePathForContainment(path string) (string, error) {
	return resolvePathForContainmentWithOptions(path, false)
}

func resolvePathForContainmentWithOptions(path string, allowPermissionFallback bool) (string, error) {
	current, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return "", err
	}
	var missing []string
	for {
		resolved, err := filepath.EvalSymlinks(current)
		if err == nil {
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return filepath.Clean(resolved), nil
		}
		if errors.Is(err, os.ErrNotExist) {
			// 允许目标目录尚未创建，继续向上解析。
		} else if allowPermissionFallback && errors.Is(err, os.ErrPermission) {
			// 若 current 本身是符号链接（例如指向不可遍历的外部目录），绝不能跳过它。
			if info, lerr := os.Lstat(current); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
				return "", err
			}
		} else {
			return "", err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", err
		}
		missing = append(missing, filepath.Base(current))
		current = parent
	}
}

// Managed object namespaces must never be selected as an ordinary writable root.
func safeBackupRoot(path string) bool {
	return safeBackupRootWithOptions(path, false)
}

func safeBackupRootWithOptions(path string, allowPermissionFallback bool) bool {
	resolved, err := resolvePathForContainmentWithOptions(path, allowPermissionFallback)
	if err != nil {
		return false
	}
	for _, part := range strings.Split(resolved, string(filepath.Separator)) {
		if part == ".iosbackup-history" || part == ".iosbackup-unpacked" {
			return false
		}
	}
	return true
}
