package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	"iosbackup/internal/buildinfo"
	"iosbackup/internal/config"
	"iosbackup/internal/persistence"
)

// loadConfigs 仅负责专用配置根目录与 backup_configs.json 读取（严格 Fail-Closed）；
// BackupsRoot 的创建与可写性降级由 ensureBackupsRootDir 独立处理，不与核心配置加载混为一谈。
func (app *application) loadConfigs() error {
	if err := persistence.EnsurePrivateDirectory(app.paths.ConfigsRoot); err != nil {
		return err
	}
	configs, err := app.configStore.Load()
	if err != nil {
		return err
	}
	app.mu.Lock()
	defer app.mu.Unlock()
	app.configs = make(map[string]*backupConfig, len(configs))
	for udid, cfg := range configs {
		cfgCopy := cfg
		app.configs[udid] = &cfgCopy
	}
	return nil
}

func (app *application) ensureBackupsRootDir() {
	if err := os.MkdirAll(app.paths.BackupsRoot, 0o755); err != nil {
		log.Printf("event=preflight.backups_root_unavailable path=%s error=%v", app.paths.BackupsRoot, err)
	}
}

// saveConfigs 保存配置
func (app *application) saveConfigs() error {
	app.configPersistMu.Lock()
	defer app.configPersistMu.Unlock()
	app.mu.RLock()
	configs := app.backupConfigsSnapshotUnsafe()
	app.mu.RUnlock()
	return app.configStore.Replace(configs)
}

func handleCLIArgs(args []string, stdout io.Writer) (bool, error) {
	if len(args) == 2 && args[1] == "--version" {
		_, err := fmt.Fprintln(stdout, buildinfo.Version)
		return true, err
	}
	return false, nil
}

// Run loads the runtime configuration and runs the application until ctx is
// cancelled or the HTTP server exits.
func Run(ctx context.Context) error {
	if handled, err := handleCLIArgs(os.Args, os.Stdout); handled {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	cfg, err := loadRuntimeConfig(os.Getenv)
	if err != nil {
		return newRuntimeConfigExitError(err)
	}
	if err := run(ctx, cfg); err != nil {
		return newApplicationExitError(err)
	}
	return nil
}

type exitError struct {
	prefix string
	err    error
}

func (e *exitError) Error() string { return e.prefix + e.err.Error() }
func (e *exitError) Unwrap() error { return e.err }

func newRuntimeConfigExitError(err error) error {
	if errors.Is(err, config.ErrInvalidWiFiBackend) {
		return &exitError{prefix: "event=config.invalid_wifi_backend Invalid runtime configuration: ", err: err}
	}
	return &exitError{prefix: "event=config.invalid Invalid runtime configuration: ", err: err}
}

func newApplicationExitError(err error) error {
	return &exitError{prefix: "event=application.failed Application failed: ", err: err}
}

func run(ctx context.Context, cfg runtimeConfig) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	ctx, cancelWorkers := context.WithCancel(ctx)
	defer cancelWorkers()

	// 日志时间跟随部署时区，写入标准输出。
	app := newApplicationWithRuntime(ctx, cfg)
	// 在任何预检或后台协程启动前一次性冻结不可变有效 USB 模式，彻底规避 app.mu 重入死锁。
	app.usbMode = resolveEffectiveUSBMode(cfg.USBMode, os.Stat)
	log.SetFlags(0)
	log.SetOutput(deploymentLogWriter{output: os.Stdout, now: app.nowTime})
	initLogLevel()
	paths := applyRuntimeConfig(cfg)
	log.Printf("event=usb.mode_resolved configured=%s effective=%s", cfg.USBMode, app.usbMode)

	if err := app.runStartupStoragePreflight(); err != nil {
		return fmt.Errorf("startup preflight blocked: %w", err)
	}

	if err := app.initializeSecurity(); err != nil {
		return err
	}
	app.notificationConfigStore = newNotificationConfigStore(paths.NotificationConfigFile, app.secretStore)
	app.autoAuth = newAutoAuthManager(paths.AutoAuthConfigFile, app.secretStore, cfg.EffectiveAutoAuthAllowCIDRs(), app.nowTime)
	if err := app.autoAuth.load(); err != nil {
		log.Printf("event=autoauth.load_failed error=%v", err)
	}

	// 初始化通知管理器
	notificationManager, err := initNotificationManagerFromStore(app.notificationConfigStore, cfg.WebhookAllowCIDRs, app.nowTime)
	if err != nil {
		log.Printf("event=notification.init_failed error=%v", err)
		// 创建一个空的通知管理器，但禁用通知功能
		notificationManager = newNotificationManager(app.nowTime)
		notificationManager.Disable()
	}
	app.replaceNotificationManager(notificationManager)
	defer func() {
		if nm := app.notificationManagerSnapshot(); nm != nil {
			nm.Close()
		}
	}()
	// 先发布事件总线，再启动任何可能广播状态的后台任务。
	app.hub = newEventHub()

	// 加载配置：任何非“双文件皆不存在（合法首次空卷）”的错误均必须 Fail-Closed 终止启动，
	// 严禁吞错后以空配置覆写原有 backup_configs.json 与 .last-good。
	if err := app.loadConfigs(); err != nil {
		return fmt.Errorf("load backup configuration: %w", err)
	}
	app.ensureBackupsRootDir()
	if err := app.cleanupBackupIndexTmpDir(); err != nil {
		log.Printf("event=backup.index_tmp_cleanup_failed error=%v", err)
	}
	if err := app.loadSLAAlerts(); err != nil {
		log.Printf("event=sla.load_failed error=%v", err)
	}

	// 在设备调度和写入服务启动前核对已登记历史事务；不自动认领未知目录。
	if err := app.recoverBackupStorage(ctx); err != nil {
		return fmt.Errorf("recover backup storage: %w", err)
	}
	defer app.backupStorage.close()
	defer app.closeHistoryHTTP()

	jobs, err := openBackupJobStore(app.paths.BackupJobsDir, app.nowTime, defaultBackupJobLimits(), app.broadcastStatus)
	if err != nil {
		app.addErrorLog("SYSTEM", fmt.Sprintf("event=backup.records_unavailable error=%v", err))
	} else {
		app.mu.Lock()
		app.backupJobRecords = jobs
		app.mu.Unlock()
		app.backfillStartupRecoveredPoints()
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = jobs.close(ctx)
		}()
	}

	// 启动 usbmuxd（USB 设备）
	if err := app.StartUSBMuxD(); err != nil {
		log.Printf("event=usb.start_failed error=%v", err)
	}

	// 启动 netmuxd（Wi-Fi 设备）
	if err := app.StartNetmuxd(); err != nil {
		log.Printf("event=network.netmuxd_start_failed error=%v", err)
	} else {
		// netmuxd 启动后重放 add_device（异步，不阻塞启动流程）
		go app.replayAddDevice()
	}

	// 初始刷新设备列表
	if err := app.RefreshDevices(); err != nil {
		log.Printf("event=device.initial_refresh_failed error=%v", err)
	}

	// 每条退出路径均先取消 worker，避免 HTTP 意外退出后后台再次重启进程。
	var workers sync.WaitGroup
	startWorker := func(work func(context.Context)) { workers.Add(1); go func() { defer workers.Done(); work(ctx) }() }
	defer func() {
		cancelWorkers()
		app.mu.Lock()
		app.connectionClosed = true
		app.mu.Unlock()
		app.closeBackupIndex()
		workers.Wait()
		app.sealingWorkers.Wait()
		app.connectionRecoveryWorkers.Wait()
		app.StopNetmuxd()
		app.StopUSBMuxD()
	}()
	startWorker(app.autoBackupScheduler)
	startWorker(app.historySealingResumeLoop)
	startWorker(app.historyWarmupLoop)

	// 启动 SSE 事件总线 + 中央状态轮询（实时推送设备状态给浏览器）
	startWorker(app.statusPoller)
	startWorker(app.networkRecoveryLoop)
	startWorker(app.connectionRecoveryLoop)

	// 设置路由并启动服务器
	mux := app.setupRoutes()

	addr := cfg.ServerAddress()

	server := newHTTPServer(addr, mux)

	log.Printf("event=server.started iOS Backup version=%s description=%s address=%s", buildinfo.Version, buildinfo.Description, addr)
	log.Printf("event=build.date date=%s", buildinfo.BuildDate)
	serverErr := make(chan error, 1)
	go func() {
		err := server.ListenAndServe()
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serverErr <- err
	}()

	select {
	case err := <-serverErr:
		cancelWorkers()
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		shutdownErr := server.Shutdown(shutdownCtx)
		if shutdownErr != nil {
			return fmt.Errorf("shut down HTTP server: %w", shutdownErr)
		}
		return nil
	}
}

// initializeSecurity 完成持久化与校验后才允许启动外部服务。
func (app *application) initializeSecurity() error {
	cfg, paths := app.runtimeConfig, app.paths
	store, err := initSecretStore(cfg, paths)
	if err != nil {
		return fmt.Errorf("initialize encrypted storage: %w", err)
	}
	auth, generatedPassword, err := newAuthManager(cfg, paths)
	if err != nil {
		return fmt.Errorf("initialize administrator authentication: %w", err)
	}
	csrf, err := newCSRFManager(paths.CSRFSecretFile)
	if err != nil {
		return fmt.Errorf("initialize CSRF protection: %w", err)
	}
	app.authManager, app.csrfManager, app.secretStore = auth, csrf, store
	if !cfg.AuthEnabled {
		log.Printf("event=auth.disabled WARN: Administrator authentication is disabled; enable IOSBK_AUTH_ENABLED=true for NAS deployments")
	} else if generatedPassword != "" {
		log.Printf("event=auth.password_generated Initial administrator password (shown once): password=%s; saved to %s", generatedPassword, paths.AdminPasswordFile)
	} else if cfg.AdminPasswordFile != "" {
		log.Printf("event=auth.enabled Administrator password source=%s", cfg.AdminPasswordFile)
	} else if _, err := os.Lstat(paths.AdminPasswordFile); err == nil {
		log.Printf("event=auth.enabled Administrator password file=%s", paths.AdminPasswordFile)
	} else {
		log.Printf("event=auth.enabled Using existing password digest; no replacement password generated")
	}
	if auth.deviceTrustEnabled() {
		log.Printf("event=auth.device_trust_enabled days=%d devices=%d", cfg.TrustDeviceDays, auth.trustedDeviceCount())
	}
	return nil
}

// backupConfigsSnapshotUnsafe 调用者必须持有 app.mu。
func (app *application) backupConfigsSnapshotUnsafe() map[string]backupConfig {
	configs := make(map[string]backupConfig, len(app.configs))
	for udid, cfg := range app.configs {
		if cfg != nil {
			candidate := *cfg
			app.overlayBackupHoldUnsafe(&candidate)
			configs[udid] = candidate
		}
	}
	return configs
}
