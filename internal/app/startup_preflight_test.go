package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sha256File(t *testing.T, path string) [32]byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return sha256.Sum256(data)
}

func TestStartupPreflightFreshEmptyVolumeAndExternalROCredentials(t *testing.T) {
	base := t.TempDir()
	configsDir := filepath.Join(base, "configs")
	backupsDir := filepath.Join(base, "backups")
	if err := os.MkdirAll(backupsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 外部 :ro 0444 单文件主密钥与管理员密码必须被放行，且权限不被篡改。
	extKeyFile := filepath.Join(base, "ext_secret_key")
	keyBytes := bytes.Repeat([]byte{0x42}, 32)
	if err := os.WriteFile(extKeyFile, []byte(base64.StdEncoding.EncodeToString(keyBytes)+"\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	extPassFile := filepath.Join(base, "ext_admin_password")
	if err := os.WriteFile(extPassFile, []byte("very-strong-external-password-123456\n"), 0o444); err != nil {
		t.Fatal(err)
	}

	cfg := defaultRuntimeConfig()
	cfg.ConfigsRoot = configsDir
	cfg.BackupsRoot = backupsDir
	cfg.AuthEnabled = true
	cfg.SecretKeyFile = extKeyFile
	cfg.AdminPasswordFile = extPassFile

	app := newApplicationWithRuntime(context.Background(), cfg)
	if err := app.runStartupStoragePreflight(); err != nil {
		t.Fatalf("preflight failed on fresh empty volume + external :ro credentials: %v", err)
	}

	// 验证 ConfigsRoot 被收紧至 0700，外部 0444 凭据原样保留。
	info, err := os.Stat(configsDir)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("configsDir mode = %v err=%v, want 0700", info, err)
	}
	for _, ext := range []string{extKeyFile, extPassFile} {
		fi, err := os.Stat(ext)
		if err != nil || fi.Mode().Perm() != 0o444 {
			t.Fatalf("external :ro credential %s perm changed: %v %v", ext, fi, err)
		}
	}

	// 随后的 initializeSecurity() 也必须正常通过。
	if err := app.initializeSecurity(); err != nil {
		t.Fatalf("initializeSecurity with external :ro credentials failed: %v", err)
	}
}

func TestStartupPreflightAuditsAllPersistentFilesAndNeverOverwrites(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses DAC read restrictions")
	}

	cases := []struct {
		name    string
		relPath string
		isDir   bool
	}{
		{name: "backup_configs", relPath: "backup_configs.json"},
		{name: "backup_configs_last_good", relPath: "backup_configs.json.last-good"},
		{name: "sla_alerts", relPath: "sla_alerts.json"},
		{name: "notification_configs", relPath: "notification_configs.json"},
		{name: "auto_auth_configs", relPath: "auto_auth_configs.json"},
		{name: "admin_password", relPath: "admin_password"},
		{name: "secret_key", relPath: "secret_key"},
		{name: "secrets_enc", relPath: "secrets.enc"},
		{name: "auth_credentials", relPath: "auth_credentials.json"},
		{name: "csrf_secret", relPath: "csrf_secret.json"},
		{name: "trusted_devices", relPath: "trusted_devices.json"},
		{name: "history_stores", relPath: "history-stores.json"},
		{name: "backup_generations_file", relPath: filepath.Join("backup-generations", "v1", "PHONE.json")},
		{name: "backup_jobs_file", relPath: filepath.Join("backup-jobs", "v1", "bkp-1234567890ab.summary.json")},
		{name: "backup_index_file", relPath: filepath.Join("backup-index", "v1", "state.json")},
		{name: "backup_generations_dir", relPath: filepath.Join("backup-generations", "v1"), isDir: true},
		{name: "backup_jobs_dir", relPath: filepath.Join("backup-jobs", "v1"), isDir: true},
		{name: "backup_index_dir", relPath: filepath.Join("backup-index", "v1"), isDir: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			configsDir := filepath.Join(base, "configs")
			backupsDir := filepath.Join(base, "backups")
			if err := os.MkdirAll(configsDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(backupsDir, 0o755); err != nil {
				t.Fatal(err)
			}

			// 写入受保护的原配置与 .last-good，用于验证字节哈希零变化。
			primaryPath := filepath.Join(configsDir, "backup_configs.json")
			lastGoodPath := filepath.Join(configsDir, "backup_configs.json.last-good")
			origPayload := []byte(`{"schema_version":1,"configs":{"PHONE":{"udid":"PHONE","name":"MyPhone","backup_directory":"` + backupsDir + `","start_time":"18:00","end_time":"06:00","backup_interval":24,"min_battery_level":20,"history":{"enabled":true,"count":2}}}}`)
			if err := os.WriteFile(primaryPath, origPayload, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(lastGoodPath, origPayload, 0o600); err != nil {
				t.Fatal(err)
			}
			primaryHashBefore := sha256File(t, primaryPath)
			lastGoodHashBefore := sha256File(t, lastGoodPath)

			target := filepath.Join(configsDir, tc.relPath)
			var targetHashBefore [32]byte
			if tc.isDir {
				if err := os.MkdirAll(target, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(target, 0o000); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(target, 0o700) })
			} else {
				if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
					t.Fatal(err)
				}
				if target != primaryPath && target != lastGoodPath {
					if err := os.WriteFile(target, []byte("protected-data"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				targetHashBefore = sha256File(t, target)
				if err := os.Chmod(target, 0o000); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(target, 0o600) })
			}

			cfg := defaultRuntimeConfig()
			cfg.ConfigsRoot = configsDir
			cfg.BackupsRoot = backupsDir
			err := run(context.Background(), cfg)
			if err == nil {
				t.Fatalf("run() must fail closed when %s is unreadable", tc.relPath)
			}
			if !strings.Contains(err.Error(), "startup preflight blocked") || !strings.Contains(err.Error(), "chown -R") {
				t.Fatalf("unexpected preflight error text: %v", err)
			}
			if !strings.Contains(err.Error(), target) {
				t.Fatalf("preflight error must report blocked path %s, got: %v", target, err)
			}

			// 恢复权限后核验目标文件、原配置与 .last-good 字节哈希完全未变，且未提前生成 secret_key/csrf_secret。
			if !tc.isDir {
				_ = os.Chmod(target, 0o600)
				if sha256File(t, target) != targetHashBefore {
					t.Fatalf("%s was modified despite preflight block", tc.relPath)
				}
			}
			if sha256File(t, primaryPath) != primaryHashBefore {
				t.Fatal("backup_configs.json was modified despite preflight block")
			}
			if sha256File(t, lastGoodPath) != lastGoodHashBefore {
				t.Fatal("backup_configs.json.last-good was modified despite preflight block")
			}
			if tc.relPath != "csrf_secret.json" {
				if _, statErr := os.Lstat(filepath.Join(configsDir, "csrf_secret.json")); !os.IsNotExist(statErr) {
					t.Fatalf("preflight failure must abort before initializeSecurity creates csrf_secret.json: %v", statErr)
				}
			}
		})
	}
}

func TestRunFailsClosedOnCorruptConfigAndMissingPrimaryWithLastGood(t *testing.T) {
	t.Run("missing primary with existing last-good aborts run without overwriting", func(t *testing.T) {
		base := t.TempDir()
		configsDir := filepath.Join(base, "configs")
		backupsDir := filepath.Join(base, "backups")
		if err := os.MkdirAll(configsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(backupsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		lastGoodPath := filepath.Join(configsDir, "backup_configs.json.last-good")
		orig := []byte(`{"schema_version":1,"configs":{}}`)
		if err := os.WriteFile(lastGoodPath, orig, 0o600); err != nil {
			t.Fatal(err)
		}
		before := sha256File(t, lastGoodPath)

		cfg := defaultRuntimeConfig()
		cfg.ConfigsRoot = configsDir
		cfg.BackupsRoot = backupsDir
		err := run(context.Background(), cfg)
		if err == nil || !strings.Contains(err.Error(), "load backup configuration") {
			t.Fatalf("run() = %v, want fail-closed config load error", err)
		}
		if sha256File(t, lastGoodPath) != before {
			t.Fatal("last-good file must not be overwritten on fail-closed exit")
		}
	})

	t.Run("corrupt primary with missing last-good aborts run", func(t *testing.T) {
		base := t.TempDir()
		configsDir := filepath.Join(base, "configs")
		backupsDir := filepath.Join(base, "backups")
		if err := os.MkdirAll(configsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(backupsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		primaryPath := filepath.Join(configsDir, "backup_configs.json")
		if err := os.WriteFile(primaryPath, []byte(`{"broken`), 0o600); err != nil {
			t.Fatal(err)
		}
		before := sha256File(t, primaryPath)

		cfg := defaultRuntimeConfig()
		cfg.ConfigsRoot = configsDir
		cfg.BackupsRoot = backupsDir
		err := run(context.Background(), cfg)
		if err == nil || !strings.Contains(err.Error(), "load backup configuration") {
			t.Fatalf("run() = %v, want fail-closed config load error", err)
		}
		if sha256File(t, primaryPath) != before {
			t.Fatal("corrupt primary must not be overwritten on fail-closed exit")
		}
	})
}

func TestStartupPreflightAllowsUnwritableBackupsRootAsNonFatal(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses DAC write restrictions")
	}
	base := t.TempDir()
	configsDir := filepath.Join(base, "configs")
	backupsDir := filepath.Join(base, "backups")
	if err := os.MkdirAll(backupsDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(backupsDir, 0o755) })

	cfg := defaultRuntimeConfig()
	cfg.ConfigsRoot = configsDir
	cfg.BackupsRoot = backupsDir
	app := newApplicationWithRuntime(context.Background(), cfg)
	// 核心 /configs 可读写但单个 /backups 只读时，启动预检不全局阻断（保留 PR #86 按设备降级与只读浏览）。
	if err := app.runStartupStoragePreflight(); err != nil {
		t.Fatalf("unwritable BackupsRoot must not globally fail startup preflight: %v", err)
	}
	if err := app.loadConfigs(); err != nil {
		t.Fatalf("unwritable BackupsRoot must not fail loadConfigs: %v", err)
	}

	// 当 BackupsRoot 尚不存在且父目录只读时，预检与 loadConfigs 均不应把备份根目录不可创建误判为配置加载失败。
	roParent := filepath.Join(base, "ro-parent")
	if err := os.MkdirAll(roParent, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(roParent, 0o700) })
	cfg2 := defaultRuntimeConfig()
	cfg2.ConfigsRoot = filepath.Join(base, "configs2")
	cfg2.BackupsRoot = filepath.Join(roParent, "missing-backups")
	app2 := newApplicationWithRuntime(context.Background(), cfg2)
	if err := app2.runStartupStoragePreflight(); err != nil {
		t.Fatalf("missing BackupsRoot under read-only parent must not fail preflight: %v", err)
	}
	if err := app2.loadConfigs(); err != nil {
		t.Fatalf("missing BackupsRoot under read-only parent must not fail loadConfigs: %v", err)
	}
	app2.ensureBackupsRootDir()
}
