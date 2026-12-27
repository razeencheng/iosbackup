package app

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"iosbackup/internal/persistence"
)

type preflightFinding struct {
	Path  string
	Audit persistence.PathAudit
	Err   error
}

type startupPreflightError struct {
	UID         int
	GID         int
	ConfigsRoot string
	Findings    []preflightFinding
}

func (e *startupPreflightError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "storage preflight failed for uid=%d gid=%d (refusing to start or overwrite existing data):", e.UID, e.GID)
	for _, f := range e.Findings {
		if f.Audit.Exists && f.Audit.OwnerKnown {
			fmt.Fprintf(&b, "\n  - %s (owner=%d:%d mode=%#o): %v", f.Path, f.Audit.UID, f.Audit.GID, f.Audit.Mode.Perm(), f.Err)
		} else {
			fmt.Fprintf(&b, "\n  - %s: %v", f.Path, f.Err)
		}
	}
	fmt.Fprintf(&b, "\nremediation: image-built directory permissions do not transfer to host bind mounts; ensure the host directory and existing files under %s are granted to container UID:GID %d:%d (for example: chown -R %d:%d <host-configs-dir>)", e.ConfigsRoot, e.UID, e.GID, e.UID, e.GID)
	return b.String()
}

func (e *startupPreflightError) Unwrap() error {
	if len(e.Findings) == 0 {
		return nil
	}
	errs := make([]error, 0, len(e.Findings))
	for _, f := range e.Findings {
		if f.Err != nil {
			errs = append(errs, f.Err)
		}
	}
	return errors.Join(errs...)
}

// runStartupStoragePreflight 在 initializeSecurity() 与 loadConfigs() 之前执行：
//  1. 阶段一（纯只读审计，绝不 mkdir/chmod/写盘）：以 internal/config/paths.go 为单一事实源，
//     审计 ConfigsRoot 及全部既有持久化文件/状态目录与外部只读 :ro 凭据；任一核心既有路径不可读/异主即 Fail-Closed 退出，
//     杜绝空配置覆写原有 backup_configs.json 与 .last-good。
//  2. 阶段二（最小可写性准备）：仅当阶段一零异常时，收紧 ConfigsRoot 并通过 os.OpenRoot 探测可写性，
//     同时验证 os.TempDir() 可写；对 BackupsRoot 仅记录结构化告警，保留 PR #86 按历史库降级语义。
func (app *application) runStartupStoragePreflight() error {
	uid, gid := os.Geteuid(), os.Getegid()
	cfg, paths := app.runtimeConfig, app.paths
	var findings []preflightFinding

	rootAudit, rootErr := persistence.AuditPrivateDirectory(paths.ConfigsRoot)
	if rootErr != nil {
		findings = append(findings, preflightFinding{Path: paths.ConfigsRoot, Audit: rootAudit, Err: rootErr})
	} else if rootAudit.Exists {
		externalSecretKey := cfg.SecretKey == "" && cfg.SecretKeyFile != "" &&
			filepath.Clean(cfg.SecretKeyFile) == filepath.Clean(paths.SecretKeyFile)
		externalAdminPass := cfg.AuthEnabled && cfg.AdminPasswordFile != "" &&
			filepath.Clean(cfg.AdminPasswordFile) == filepath.Clean(paths.AdminPasswordFile)

		managedFiles := []string{
			paths.BackupConfigFile,
			paths.BackupConfigLastGoodFile,
			paths.SLAAlertsFile,
			paths.NotificationConfigFile,
			paths.AutoAuthConfigFile,
			paths.SecretsFile,
			paths.AuthCredentialsFile,
			paths.CSRFSecretFile,
			paths.TrustedDevicesFile,
			paths.HistoryStoresFile,
		}
		if !externalAdminPass {
			managedFiles = append(managedFiles, paths.AdminPasswordFile)
		}
		if !externalSecretKey {
			managedFiles = append(managedFiles, paths.SecretKeyFile)
		}
		for _, filePath := range managedFiles {
			if filePath == "" {
				continue
			}
			audit, err := persistence.AuditPrivateFile(filePath)
			if err != nil {
				findings = append(findings, preflightFinding{Path: filePath, Audit: audit, Err: err})
			}
		}

		// 审计 backup-{generations,jobs,index}/v1 及其父目录与既有状态文件（纯只读）。
		stateDirs := []string{
			paths.BackupGenerationsDir,
			paths.BackupJobsDir,
			paths.BackupIndexDir,
		}
		for _, dirPath := range stateDirs {
			if dirPath == "" {
				continue
			}
			parentDir := filepath.Dir(dirPath)
			if parentDir != paths.ConfigsRoot {
				parentAudit, parentErr := persistence.AuditPrivateDirectory(parentDir)
				if parentErr != nil {
					findings = append(findings, preflightFinding{Path: parentDir, Audit: parentAudit, Err: parentErr})
					continue
				}
				if !parentAudit.Exists {
					continue
				}
			}
			auditPrivateTreeReadOnly(dirPath, &findings)
		}
	}

	// 显式配置的外部主密钥与管理员密码允许单文件 :ro 与 0444 只读挂载，绝不要求写权限或非单文件挂载。
	if cfg.SecretKey == "" && cfg.SecretKeyFile != "" {
		audit, err := persistence.AuditReadableFile(cfg.SecretKeyFile)
		if err != nil {
			findings = append(findings, preflightFinding{Path: cfg.SecretKeyFile, Audit: audit, Err: err})
		} else if !audit.Exists {
			findings = append(findings, preflightFinding{
				Path:  cfg.SecretKeyFile,
				Audit: audit,
				Err:   fmt.Errorf("configured IOSBK_SECRET_KEY_FILE does not exist: %w", os.ErrNotExist),
			})
		}
	}
	if cfg.AuthEnabled && cfg.AdminPasswordFile != "" {
		audit, err := persistence.AuditReadableFile(cfg.AdminPasswordFile)
		if err != nil {
			findings = append(findings, preflightFinding{Path: cfg.AdminPasswordFile, Audit: audit, Err: err})
		} else if !audit.Exists {
			findings = append(findings, preflightFinding{
				Path:  cfg.AdminPasswordFile,
				Audit: audit,
				Err:   fmt.Errorf("configured IOSBK_ADMIN_PASSWORD_FILE does not exist: %w", os.ErrNotExist),
			})
		}
	}

	if len(findings) > 0 {
		return &startupPreflightError{
			UID:         uid,
			GID:         gid,
			ConfigsRoot: paths.ConfigsRoot,
			Findings:    findings,
		}
	}

	// 阶段二：只读审计全部通过后，准备 ConfigsRoot 并做最小写探针。
	if err := persistence.PrepareConfigsRoot(paths.ConfigsRoot); err != nil {
		return &startupPreflightError{
			UID:         uid,
			GID:         gid,
			ConfigsRoot: paths.ConfigsRoot,
			Findings:    []preflightFinding{{Path: paths.ConfigsRoot, Audit: rootAudit, Err: err}},
		}
	}
	tmpDir := os.TempDir()
	if err := probeTempDirWritable(tmpDir); err != nil {
		return &startupPreflightError{
			UID:         uid,
			GID:         gid,
			ConfigsRoot: paths.ConfigsRoot,
			Findings:    []preflightFinding{{Path: tmpDir, Err: fmt.Errorf("temporary directory %s is not writable (mount a writable tmpfs on /tmp for read-only containers): %w", tmpDir, err)}},
		}
	}

	// BackupsRoot 若已存在但不可写，仅输出结构化告警，不阻断启动（保留 PR #86 按设备历史库降级与只读浏览能力）。
	if info, err := os.Stat(paths.BackupsRoot); err == nil && info.IsDir() {
		if writeErr := probeDirWritableNonFatal(paths.BackupsRoot); writeErr != nil {
			log.Printf("event=preflight.backups_root_not_writable path=%s uid=%d gid=%d error=%v hint=\"ensure host backup mount grants write access to container UID:GID %d:%d\"", paths.BackupsRoot, uid, gid, writeErr, uid, gid)
		}
	}

	return nil
}

func auditPrivateTreeReadOnly(rootDir string, findings *[]preflightFinding) {
	audit, err := persistence.AuditPrivateDirectory(rootDir)
	if err != nil {
		*findings = append(*findings, preflightFinding{Path: rootDir, Audit: audit, Err: err})
		return
	}
	if !audit.Exists {
		return
	}
	entries, err := os.ReadDir(rootDir)
	if err != nil {
		*findings = append(*findings, preflightFinding{Path: rootDir, Audit: audit, Err: err})
		return
	}
	for _, entry := range entries {
		child := filepath.Join(rootDir, entry.Name())
		info, lstatErr := os.Lstat(child)
		if lstatErr != nil {
			*findings = append(*findings, preflightFinding{Path: child, Err: lstatErr})
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			*findings = append(*findings, preflightFinding{Path: child, Err: fmt.Errorf("state path %s must not be a symlink", child)})
			continue
		}
		if info.IsDir() {
			auditPrivateTreeReadOnly(child, findings)
			continue
		}
		fileAudit, fileErr := persistence.AuditPrivateFile(child)
		if fileErr != nil {
			*findings = append(*findings, preflightFinding{Path: child, Audit: fileAudit, Err: fileErr})
		}
	}
}

func probeTempDirWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".iosbk-preflight-*")
	if err != nil {
		return err
	}
	name := f.Name()
	closeErr := f.Close()
	removeErr := os.Remove(name)
	if closeErr != nil {
		return closeErr
	}
	return removeErr
}

func probeDirWritableNonFatal(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	name := ".iosbk-backup-probe-" + hex.EncodeToString(suffix[:])
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	closeErr := f.Close()
	removeErr := root.Remove(name)
	if closeErr != nil {
		return closeErr
	}
	return removeErr
}
