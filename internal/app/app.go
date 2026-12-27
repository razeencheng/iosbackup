package app

import (
	"context"
	"embed"
	"html/template"
	"iosbackup/internal/backupstore"
	"iosbackup/internal/connector"
	"sync"
	"time"
)

const (
	cmdIdeviceID       = "/usr/local/bin/idevice_id"
	cmdIdevicePair     = "/usr/local/bin/idevicepair"
	cmdIdeviceInfo     = "/usr/local/bin/ideviceinfo"
	cmdIdevicebackup2  = "/usr/local/bin/idevicebackup2"
	cmdIdeviceWiFiSync = "/usr/local/bin/idevice_wifi_sync"
	cmdUSBMuxd         = "/usr/local/bin/usbmuxd"

	dirLockdown = "/var/lib/lockdown"
	dirRun      = "/var/run"
)

const (
	connectTypeUSB     = "usb"
	connectTypeNetwork = "network"
)

//go:embed templates/* static/*
var templateFS embed.FS

// Device 设备信息结构
type device struct {
	UDID            string    `json:"udid"`
	Name            string    `json:"name"`
	DeviceType      string    `json:"device_type"`
	Connection      string    `json:"connection"`
	LastBackup      time.Time `json:"last_backup"`
	IsOnline        bool      `json:"is_online"`
	PresenceUnknown bool      `json:"presence_unknown"`
	LastSeen        time.Time `json:"last_seen"`
	BatteryLevel    int       `json:"battery_level"`
	IsCharging      bool      `json:"is_charging"`
	// 仅标记显示用的 UDID 兜底，不序列化；不能根据名称文本猜测来源。
	nameIsFallback   bool
	remoteConnection bool
}

// BackupConfig 备份配置结构
type backupConfig struct {
	HistoryPolicyPending  bool               `json:"history_policy_pending,omitempty"`
	History               backupstore.Policy `json:"history"`
	UDID                  string             `json:"udid"`
	Name                  string             `json:"name"`
	DeviceType            string             `json:"device_type,omitempty"` // 移除设备后保留型号，供恢复面板展示
	StartTime             string             `json:"start_time"`
	EndTime               string             `json:"end_time"`
	BackupInterval        int                `json:"backup_interval"` // 小时
	MinBatteryLevel       int                `json:"min_battery_level"`
	OnlyWhenCharging      bool               `json:"only_when_charging"`
	BackupDirectory       string             `json:"backup_directory"`
	AutoBackupEnabled     bool               `json:"auto_backup_enabled"`
	AutoBackupHold        bool               `json:"auto_backup_hold,omitempty"`
	AutoBackupHoldVersion string             `json:"auto_backup_hold_version,omitempty"`
	LastBackup            time.Time          `json:"last_backup"`
	NetworkAddress        string             `json:"network_address,omitempty"`        // 可选：Wi-Fi/Tailscale IP（跨子网用）；零值安全
	LastBackupConnection  string             `json:"last_backup_connection,omitempty"` // 上次备份的连接类型（usb/network）；零值安全
	RestoreEnabled        bool               `json:"restore_enabled,omitempty"`        // 每设备恢复开关，默认 false（关时 restore 端点 403）
	RemovedAt             *time.Time         `json:"removed_at,omitempty"`             // 可恢复移除时间；非空时不发现、不展示、不执行任务

	// 启动加载因权限降级暂未完成符号链接严格校验时置 true，首次实际读写前强制重验。
	backupDirValidationDeferred bool
}

// BackupLog 备份日志结构
type backupLogEntry struct {
	UDID      string    `json:"udid"`
	Timestamp time.Time `json:"timestamp"`
	Status    string    `json:"status"`
	Message   string    `json:"message"`
}

const (
	pairingStateUnknown         = "unknown"
	pairingStateChecking        = "checking"
	pairingStateWaitingForTrust = "waiting_for_trust"
	pairingStatePaired          = "paired"
	pairingStateFailed          = "failed"

	backupStateIdle        = "idle"
	backupStateStarting    = "starting"
	backupStateRunning     = "running"
	backupStateSucceeded   = "succeeded"
	backupStateFailed      = "failed"
	backupStateInterrupted = "interrupted"
	backupStateStopping    = "stopping"
	backupStateStopped     = "stopped"
)

// deviceOperationState 是配对与备份操作的内存态。它通过 /api/events 发布，
// 不写入配置文件；已有成功备份可由 LastBackup 恢复，瞬时错误在进程重启后清空。
type deviceOperationState struct {
	PairingState            string
	PairingErrorCode        string
	PairingError            string
	BackupState             string
	BackupErrorCode         string
	LastBackupError         string
	LastBackupMessageCode   string
	LastBackupMessageParams map[string]any
	pairingAlert            pairingAlertState
	pairingCheck            uint64
}

type muxLifecycleState uint8

const (
	muxStopped muxLifecycleState = iota
	muxStarting
	muxRunning
	muxStopping
)

// App 应用结构
type application struct {
	// 状态发布和订阅首帧共用顺序；锁内不做客户端网络写入。
	statusPublishMu sync.Mutex

	historyHTTP         *historyService
	backupIndex         *backupIndexCoordinator
	backupIndexStatuses map[string]backupIndexBrief
	backupIndexClosed   bool
	devices             map[string]*device
	configs             map[string]*backupConfig
	// configPersistMu 串行化“快照 -> 落盘 -> 发布”事务，避免并发保存丢失更新。
	configPersistMu sync.Mutex
	configStore     *backupConfigStore
	slaStore        *slaAlertStore
	slaEvalMu       sync.Mutex
	slaLastEval     time.Time
	slaEvalInterval time.Duration
	authManager     *authManager
	csrfManager     *csrfManager
	sseLimiter      *sseLimiter
	// rootCtx 是所有后台 worker 与进程 supervisor 的共同父生命周期。
	rootCtx                      context.Context
	runtimeConfig                runtimeConfig
	usbMode                      string // 启动期一次性冻结的不可变有效 USB 模式（local | external | disabled）
	enableExperimentalOperations bool
	paths                        appPaths
	// usbmuxd / netmuxd 进程监督句柄（均由 superviseMux 管理，单 goroutine + 单 cancel）
	usbMuxLifecycleMu          sync.Mutex
	usbMuxState                muxLifecycleState
	usbMuxGeneration           uint64
	usbStopTimeout             time.Duration      // 可由测试覆写；默认 8s
	usbmuxdCancel              context.CancelFunc // usbmuxd supervisor 取消
	usbmuxdDone                chan struct{}      // usbmuxd supervisor 退出信号
	usbMuxManaged              bool               // app.mu 保护：已由 StartUSBMuxD 接管本地 USB 守护进程生命周期
	usbMuxProcessUp            bool               // app.mu 保护：当前受监督的本地 USB 守护进程处于运行态
	usbMuxChildPID             int                // app.mu 保护：当前受监督（或停止超时残留）的自家 usbmuxd 子进程 PID
	usbMuxConflict             bool               // app.mu 保护：外部占用 /var/run/usbmuxd 时本地 USB 进入降级
	usbMuxConflictKind         usbSocketConflictKind
	netMuxLifecycleMu          sync.Mutex
	netMuxState                muxLifecycleState
	netMuxGeneration           uint64
	netmuxdCancel              context.CancelFunc // netmuxd supervisor 取消
	netmuxdDone                chan struct{}      // netmuxd supervisor 退出信号
	muxRestartMu               sync.Mutex
	connectionClosed           bool
	connectionRecoveryWorkers  sync.WaitGroup
	connectionRefreshPending   bool
	connectionRefreshRevision  uint64
	connectionPublishMu        sync.Mutex
	connectionServices         [3]connectionService
	connectionFlights          [3]*connectionFlight
	connectionRevision         uint64
	connectionRecoveryActive   bool
	connectionTasks            int
	detailRefreshMu            sync.Mutex
	mu                         sync.RWMutex
	htmlTemplate               *template.Template
	loginTemplate              *template.Template
	onboardingTemplate         *template.Template
	backupInProgress           map[string]bool // 备份及其他互斥操作共用的占用标志
	sealingInProgress          map[string]bool // 后台历史封存/兜底清理独占标志（不显示为正在连接设备备份）
	historyReviewInProgress    map[string]bool // 仅用于区分历史检查的界面状态
	backupStorage              *backupStorage
	sealing                    *sealingCoordinator
	sealingWorkers             sync.WaitGroup
	sealingBusyRetryDelay      time.Duration
	warmOnce                   sync.Once
	warm                       *historyWarmCoordinator
	warmReflinkMinFreeOverride uint64
	warmCloneProbe             func(context.Context, *backupstore.Store) (bool, error)
	backupGenerations          *generationStore
	backupJobRecords           *backupJobStore
	backupCheckResults         map[string]backupCheckResult
	backupChecks               map[string]*backupCheckRun
	backupJobs                 map[string]*backupJob
	backupHolds                map[string]backupHold
	checkInProgress            map[string]bool // 跟踪正在检查备份条件的设备
	deviceOperationStates      map[string]deviceOperationState
	pairingCheckSequence       uint64
	backupProgress             map[string]backupProgress
	backupProgressBroadcast    map[string]time.Time
	// currentSizes 缓存历史未开启时的当前备份集大小，测量在后台进行（见 backup_current_size.go）。
	currentSizes            backupCurrentSizeCache
	notificationManager     *notificationManager // 通知管理器
	notificationConfigStore *notificationConfigStore
	autoAuth                *autoAuthManager // 解锁伴侣自动授权管理器
	secretStore             secretStore      // 备份密码加密存储（缺密钥时为降级 store；测试中可能为 nil）
	hookMu                  sync.Mutex       // 串行化快捷指令触发凭据的读写与变更
	hookGuard               *hookGuard       // 快捷指令触发接口的失败限速（nil 时不做限制）
	// cmdRunner 可注入的 exec runner（nil 时使用 defaultCmdRunner）；测试时注入 mock
	cmdRunner cmdRunner
	// streamCmdRunner 用于长时间/大输出命令；nil 时使用真实流式 exec。
	streamCmdRunner streamCmdRunner
	// backupCommand 是外部备份工具的构造边界；nil 时执行固定路径的真实工具。
	backupCommand func(context.Context, string, ...string) *execCmd
	// reachProbe 可注入的 IP 可达性探测（nil 时使用真实 wifiReachable）；测试时注入避免真实拨号
	reachProbe func(ip string) (bool, string)
	// networkIPLookup 测试可注入 netmuxd 的地址快照；生产读取 ListDevices。
	networkIPLookup      func(context.Context) (map[string]string, error)
	networkRecoveryMu    sync.Mutex                      // 单次恢复循环串行，网络 I/O 不占用 app.mu
	networkRecovery      map[string]networkRecoveryState // app.mu 保护；仅内存缓存
	networkRegistrations map[string]bool                 // app.mu 保护；同一设备禁止重复注册
	// muxProcFactory 可注入的进程工厂（nil 时使用真实 exec）；测试时注入 fake
	muxProcFactory func(ctx context.Context, name string, args ...string) muxProcess
	// usbSocketPath / usbPIDFilePath / usbPrivatePIDFilePath / readMountInfo / usbSocketGuard 允许测试替换 USB socket 与锁探测路径；
	// 生产默认检查 /var/run/usbmuxd、/var/run/usbmuxd.pid、/var/run/iosbk-usb-<euid>/usbmuxd.pid 与 /proc/self/mountinfo。
	usbSocketPath         string
	usbPIDFilePath        string
	usbPrivatePIDFilePath string
	usbEUID               func() int
	readMountInfo         func() ([]byte, error)
	usbSocketGuard        func(ctx context.Context, path string) usbSocketProbeResult
	// powerAssertionStarter 启动 Wi-Fi WirelessSync assertion helper；测试时注入 fake。
	powerAssertionStarter       powerAssertionStarter
	powerAssertionRenewInterval time.Duration
	// watchdogBaseDelay 看门狗退避基数（0 时使用 watchdogInitDelay）；测试时调小以加速
	watchdogBaseDelay time.Duration
	// hub SSE 广播总线；lastSnapshotJSON 上次广播的快照（用于 diff，仅变化时推）
	hub                        *eventHub
	lastSnapshotJSON           string
	deviceRefreshGeneration    uint64
	backupSem                  *backupSem // 全局备份并发闸：限制同时运行的 idevicebackup2 数量
	connectorExchangeGuard     *hookGuard
	activeDeviceCommands       map[string]*activeDeviceCommand
	deviceOfflineSince         map[string]time.Time
	devicePresenceMissingSince map[string]time.Time
	deviceRemovalPending       map[string]bool
	// manifestRows 可注入，生产默认使用 sqlite3 流式读取 Manifest.db。
	manifestRows               backupManifestRowStreamer
	backupIndexTmpCapacity     func(string) (backupstore.Capacity, error)
	connector                  *connector.Manager
	wifiSyncAttempted          map[string]bool
	lockdownDir                string
	remoteSocketPath           string
	connectorHeartbeatInterval time.Duration
	remotePairingMu            sync.Mutex
	usbPairingInFlight         map[string]bool                 // app.mu 保护：按 UDID 单飞执行本地 USB 配对/校验
	usbTrustRetryInFlight      map[string]bool                 // app.mu 保护：按 UDID 标记 waiting_for_trust 重试在途
	usbPairingCheckedGen       map[string]uint64               // app.mu 保护：已完成首次配对尝试的 USB 通道代次
	usbPairingRetry            map[string]usbPairingRetryState // app.mu 保护：本地 USB 瞬时错误的有界退避重试状态
	usbPairingRetryBackoffs    []time.Duration                 // 可由测试覆写；默认 [10s, 30s, 120s]
}

// NewApp 创建新的应用实例（单元测试默认 local 模式，以免破坏 macOS/无 USB CI 的既有单测）。
func newApplication() *application {
	cfg := defaultRuntimeConfig()
	cfg.USBMode = usbModeLocal
	return newApplicationWithRuntime(context.Background(), cfg)
}

// NewAppWithRuntime 构造使用已校验配置和明确根生命周期的应用实例。
func newApplicationWithRuntime(ctx context.Context, cfg runtimeConfig) *application {
	if ctx == nil {
		ctx = context.Background()
	}
	effectiveUSBMode := cfg.USBMode
	if effectiveUSBMode == "" || effectiveUSBMode == usbModeAuto {
		// 测试辅助直接调用 newApplicationWithRuntime(ctx, defaultRuntimeConfig()) 时保持 local；
		// 生产启动入口 run() 会在任何协程启动前经 resolveEffectiveUSBMode() 一次性冻结。
		effectiveUSBMode = usbModeLocal
	}
	paths := newAppPaths(cfg)
	return &application{
		backupIndexStatuses:          make(map[string]backupIndexBrief),
		devices:                      make(map[string]*device),
		configs:                      make(map[string]*backupConfig),
		rootCtx:                      ctx,
		runtimeConfig:                cfg,
		usbMode:                      effectiveUSBMode,
		enableExperimentalOperations: cfg.EnableExperimentalOperations,
		paths:                        paths,
		configStore:                  newBackupConfigStore(paths.BackupConfigFile, []string{paths.BackupsRoot}),
		slaStore:                     newSLAAlertStore(paths.SLAAlertsFile),
		notificationConfigStore:      newNotificationConfigStore(paths.NotificationConfigFile, nil),
		autoAuth:                     newAutoAuthManager(paths.AutoAuthConfigFile, nil, cfg.EffectiveAutoAuthAllowCIDRs(), nil),
		authManager:                  newBootstrapAuthManager(cfg),
		csrfManager:                  newEphemeralCSRFManager(),
		sseLimiter:                   newSSELimiter(defaultSSEGlobalLimit, defaultSSEPerIPLimit),
		backupInProgress:             make(map[string]bool),
		sealingInProgress:            make(map[string]bool),
		historyReviewInProgress:      make(map[string]bool),
		sealing:                      newSealingCoordinator(),
		warm:                         newHistoryWarmCoordinator(),
		backupCheckResults:           make(map[string]backupCheckResult),
		backupChecks:                 make(map[string]*backupCheckRun),
		backupJobs:                   make(map[string]*backupJob),
		backupHolds:                  make(map[string]backupHold),
		checkInProgress:              make(map[string]bool),
		deviceOperationStates:        make(map[string]deviceOperationState),
		backupProgress:               make(map[string]backupProgress),
		backupProgressBroadcast:      make(map[string]time.Time),
		networkRecovery:              make(map[string]networkRecoveryState),
		networkRegistrations:         make(map[string]bool),
		backupSem:                    newBackupSem(cfg.MaxHeavyJobs),
		hookGuard:                    newHookGuard(),
		connectorExchangeGuard:       newHookGuard(),
		activeDeviceCommands:         make(map[string]*activeDeviceCommand),
		deviceOfflineSince:           make(map[string]time.Time),
		devicePresenceMissingSince:   make(map[string]time.Time),
		deviceRemovalPending:         make(map[string]bool),
		usbPairingInFlight:           make(map[string]bool),
		usbTrustRetryInFlight:        make(map[string]bool),
		usbPairingCheckedGen:         make(map[string]uint64),
		usbPairingRetry:              make(map[string]usbPairingRetryState),
		connector:                    connector.NewManager(),
		wifiSyncAttempted:            make(map[string]bool),
	}
}

func cloneDevice(device *device) *device {
	if device == nil {
		return nil
	}
	copy := *device
	return &copy
}

// devicesSnapshot 返回完全由调用方拥有的设备快照，禁止泄露内部可变指针。
func (app *application) devicesSnapshot() map[string]*device {
	app.mu.RLock()
	defer app.mu.RUnlock()
	snapshot := make(map[string]*device, len(app.devices))
	for udid, device := range app.devices {
		snapshot[udid] = cloneDevice(device)
	}
	return snapshot
}

func cloneBackupConfig(config *backupConfig) *backupConfig {
	if config == nil {
		return nil
	}
	copy := *config
	return &copy
}

func (app *application) notificationManagerSnapshot() *notificationManager {
	app.mu.RLock()
	defer app.mu.RUnlock()
	return app.notificationManager
}

func (app *application) replaceNotificationManager(manager *notificationManager) *notificationManager {
	app.mu.Lock()
	defer app.mu.Unlock()
	old := app.notificationManager
	app.notificationManager = manager
	return old
}

// RefreshDevicesStatus 轻量级设备状态刷新（不执行配对操作）
// defaultBackupConfig 返回新设备的默认备份配置（唯一来源，避免多处漂移）。
// 新设备默认开启历史保留：关闭时列表恒为空、合计恒为 0，用户会以为备份丢失；
// 已有配置不受影响（applyBackupConfigDefaults 不会改动 History.Enabled）。
func (app *application) defaultBackupConfig(udid, name string) *backupConfig {
	return &backupConfig{
		History:           backupstore.Policy{Enabled: true, Count: 2},
		UDID:              udid,
		Name:              name,
		StartTime:         "18:00",
		EndTime:           "06:00",
		BackupInterval:    24,
		MinBatteryLevel:   20,
		OnlyWhenCharging:  true,
		BackupDirectory:   app.paths.BackupsRoot,
		AutoBackupEnabled: false,
		LastBackup:        time.Time{},
	}
}

// applyBackupConfigDefaults 补齐旧版或部分配置缺少的必填字段。
func (app *application) applyBackupConfigDefaults(cfg *backupConfig) {
	defaults := app.defaultBackupConfig(cfg.UDID, cfg.Name)
	if cfg.History.Count == 0 {
		cfg.History.Count = 2
	}
	if cfg.StartTime == "" {
		cfg.StartTime = defaults.StartTime
	}
	if cfg.EndTime == "" {
		cfg.EndTime = defaults.EndTime
	}
	if cfg.BackupInterval == 0 {
		cfg.BackupInterval = defaults.BackupInterval
	}
	if cfg.BackupDirectory == "" {
		cfg.BackupDirectory = defaults.BackupDirectory
	}
}

// ensureConfigUnsafe 设备无配置时建默认配置，返回是否新建（幂等，不覆盖已有）。
// 调用者须持有 app.mu（写锁）。设备一被发现就应有配置，否则「立即备份」会报「没有配置」。
func (app *application) ensureConfigUnsafe(udid, name string) bool {
	if _, exists := app.configs[udid]; exists {
		return false
	}
	app.configs[udid] = app.defaultBackupConfig(udid, name)
	return true
}
