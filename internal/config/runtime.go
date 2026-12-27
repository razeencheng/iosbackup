// Package config parses and validates immutable process configuration.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"iosbackup/internal/netguard"
)

const (
	defaultListenAddr        = "127.0.0.1"
	defaultPort              = 8080
	defaultConfigsRoot       = "/configs"
	defaultBackupsRoot       = "/backups"
	defaultMaxHeavyJobs      = 1
	maxHeavyJobs             = 2
	defaultPresenceInterval  = 4 * time.Second
	defaultDisconnectGrace   = 30 * time.Second
	defaultSchedulerInterval = 30 * time.Second
	defaultNetmuxdLogLevel   = "warn"
	defaultTrustDeviceDays   = 90
	maxTrustDeviceDays       = 365
	defaultWarmWorkdirMode   = "auto"
	defaultWarmMinFreeBytes  = uint64(20 << 30)
	minWarmMinFreeBytes      = uint64(4 << 30)
	maxWarmMinFreeBytes      = uint64(1 << 40)
	// 设备信任属于可选能力：默认关闭，必须由部署者显式开启。
	// 关闭时登录仍然只签发会话 cookie，行为与未引入该能力前完全一致。
	defaultTrustDeviceEnabled = false
)

const (
	WiFiBackendNetmuxd = "netmuxd"

	// USBMode* 定义不可变的 IOSBK_USB_MODE 四态：
	//   - auto（默认）：启动期仅探测 /dev/bus/usb（存在 → local，不存在 → disabled），严禁隐式切 external；
	//   - local：内置 usbmuxd 托管本地 USB（Tier 1 需 device_cgroup_rules: ["c 189:* rw"] 与 /run/udev:ro）；
	//   - external：使用显式 IOSBK_EXTERNAL_USBMUXD_SOCKET 外部 usbmuxd Unix socket；
	//   - disabled：彻底停用本地 USB 通道（仅保留 Wi-Fi netmuxd 与远程 iosbk-connector）。
	USBModeAuto     = "auto"
	USBModeLocal    = "local"
	USBModeExternal = "external"
	USBModeDisabled = "disabled"
)

// ErrInvalidWiFiBackend 表示 IOSBK_WIFI_BACKEND 包含已移除或不支持的后端值。
var ErrInvalidWiFiBackend = errors.New("invalid Wi-Fi backend")

// Runtime 是进程启动时一次性解析并校验的运行配置。
// 运行期间不得重新读取环境变量；后续模块只接收该不可变值。
type Runtime struct {
	Timezone                     string
	Location                     *time.Location
	ListenAddr                   string
	Port                         int
	ConfigsRoot                  string
	BackupsRoot                  string
	AuthEnabled                  bool
	TrustDeviceEnabled           bool
	TrustDeviceDays              int
	EnableExperimentalOperations bool
	InsecureAllowRemote          bool
	AdminPasswordFile            string
	SecretKey                    string
	SecretKeyFile                string
	MaxHeavyJobs                 int
	PlistMaxMiB                  int
	PresenceInterval             time.Duration
	DeviceDisconnectGrace        time.Duration
	BackupPreparationTimeout     time.Duration
	BackupInactivityTimeout      time.Duration
	BackupAuthorizationTimeout   time.Duration
	SchedulerInterval            time.Duration
	NetmuxdLogLevel              string
	USBMuxdVerbose               bool
	USBMode                      string
	ExternalUSBMuxdSocket        string
	WiFiBackend                  string
	WiFiPowerAssertion           bool
	MinFreeBytes                 uint64
	CopyConcurrency              int
	WarmWorkdirMode              string
	WarmMinFreeBytes             uint64
	WebhookAllowCIDRs            []netip.Prefix
	AutoAuthAllowCIDRs           []netip.Prefix
	ConnectorEnabled             bool
	ConnectorDownloadBaseURL     string
}

// Default 返回一份独立的默认运行配置。
func Default() Runtime {
	location, _ := time.LoadLocation("Asia/Shanghai")
	return Runtime{
		Timezone:                     "Asia/Shanghai",
		Location:                     location,
		ListenAddr:                   defaultListenAddr,
		Port:                         defaultPort,
		ConfigsRoot:                  defaultConfigsRoot,
		BackupsRoot:                  defaultBackupsRoot,
		AuthEnabled:                  false,
		TrustDeviceEnabled:           defaultTrustDeviceEnabled,
		TrustDeviceDays:              defaultTrustDeviceDays,
		EnableExperimentalOperations: false,
		MaxHeavyJobs:                 defaultMaxHeavyJobs,
		PlistMaxMiB:                  64,
		PresenceInterval:             defaultPresenceInterval,
		DeviceDisconnectGrace:        defaultDisconnectGrace,
		BackupPreparationTimeout:     30 * time.Minute,
		BackupInactivityTimeout:      10 * time.Minute,
		BackupAuthorizationTimeout:   5 * time.Minute,
		SchedulerInterval:            defaultSchedulerInterval,
		NetmuxdLogLevel:              defaultNetmuxdLogLevel,
		USBMode:                      USBModeAuto,
		WiFiBackend:                  WiFiBackendNetmuxd,
		WiFiPowerAssertion:           true,
		ConnectorEnabled:             true,
		WarmWorkdirMode:              defaultWarmWorkdirMode,
		WarmMinFreeBytes:             defaultWarmMinFreeBytes,
	}
}

// Load 从给定的环境读取函数加载并校验运行配置。
func Load(getenv func(string) string) (Runtime, error) {
	cfg := Default()
	var err error

	if value := strings.TrimSpace(getenv("TZ")); value != "" {
		// 只接受明确的 IANA 名称，避免 Local 或文件路径依赖宿主机配置。
		if value == "Local" || strings.Contains(value, "..") || strings.HasPrefix(value, "/") || strings.Contains(value, "\\") {
			return Runtime{}, fmt.Errorf("TZ: expected an IANA timezone name, got %q", value)
		}
		cfg.Location, err = time.LoadLocation(value)
		if err != nil {
			return Runtime{}, fmt.Errorf("TZ: %w", err)
		}
		cfg.Timezone = value
	}

	if value := strings.TrimSpace(getenv("IOSBK_LISTEN_ADDR")); value != "" {
		addr, parseErr := netip.ParseAddr(value)
		if parseErr != nil {
			return Runtime{}, fmt.Errorf("IOSBK_LISTEN_ADDR: %w", parseErr)
		}
		cfg.ListenAddr = addr.String()
	}

	if value := strings.TrimSpace(getenv("PORT")); value != "" {
		cfg.Port, err = parseIntRange("PORT", value, 1, 65535)
		if err != nil {
			return Runtime{}, err
		}
	}

	if value := strings.TrimSpace(getenv("IOSBK_CONFIGS_DIR")); value != "" {
		cfg.ConfigsRoot, err = cleanAbsolutePath("IOSBK_CONFIGS_DIR", value, false)
		if err != nil {
			return Runtime{}, err
		}
	}
	if value := strings.TrimSpace(getenv("IOSBK_BACKUPS_DIR")); value != "" {
		cfg.BackupsRoot, err = cleanAbsolutePath("IOSBK_BACKUPS_DIR", value, false)
		if err != nil {
			return Runtime{}, err
		}
	}

	if value := strings.TrimSpace(getenv("IOSBK_AUTH_ENABLED")); value != "" {
		cfg.AuthEnabled, err = parseStrictBool("IOSBK_AUTH_ENABLED", value)
		if err != nil {
			return Runtime{}, err
		}
	}
	if value := strings.TrimSpace(getenv("IOSBK_TRUST_DEVICE_ENABLED")); value != "" {
		cfg.TrustDeviceEnabled, err = parseStrictBool("IOSBK_TRUST_DEVICE_ENABLED", value)
		if err != nil {
			return Runtime{}, err
		}
	}
	if value := strings.TrimSpace(getenv("IOSBK_TRUST_DEVICE_DAYS")); value != "" {
		cfg.TrustDeviceDays, err = parseIntRange("IOSBK_TRUST_DEVICE_DAYS", value, 1, maxTrustDeviceDays)
		if err != nil {
			return Runtime{}, err
		}
	}
	if value := strings.TrimSpace(getenv("IOSBK_ENABLE_EXPERIMENTAL_OPERATIONS")); value != "" {
		cfg.EnableExperimentalOperations, err = parseStrictBool("IOSBK_ENABLE_EXPERIMENTAL_OPERATIONS", value)
		if err != nil {
			return Runtime{}, err
		}
	}
	if value := strings.TrimSpace(getenv("IOSBK_INSECURE_ALLOW_REMOTE")); value != "" {
		cfg.InsecureAllowRemote, err = parseStrictBool("IOSBK_INSECURE_ALLOW_REMOTE", value)
		if err != nil {
			return Runtime{}, err
		}
	}

	if raw := getenv("IOSBK_ADMIN_PASSWORD_FILE"); raw != "" {
		value := strings.TrimSpace(raw)
		cfg.AdminPasswordFile, err = cleanAbsolutePath("IOSBK_ADMIN_PASSWORD_FILE", value, true)
		if err != nil {
			return Runtime{}, err
		}
	}

	cfg.SecretKey = getenv("IOSBK_SECRET_KEY")
	if raw := getenv("IOSBK_SECRET_KEY_FILE"); raw != "" {
		value := strings.TrimSpace(raw)
		cfg.SecretKeyFile, err = cleanAbsolutePath("IOSBK_SECRET_KEY_FILE", value, true)
		if err != nil {
			return Runtime{}, err
		}
	}
	if cfg.SecretKey != "" && cfg.SecretKeyFile != "" {
		return Runtime{}, errors.New("IOSBK_SECRET_KEY and IOSBK_SECRET_KEY_FILE cannot both be configured")
	}

	if value := strings.TrimSpace(getenv("IOSBK_MAX_HEAVY_JOBS")); value != "" {
		cfg.MaxHeavyJobs, err = parseIntRange("IOSBK_MAX_HEAVY_JOBS", value, 1, maxHeavyJobs)
		if err != nil {
			return Runtime{}, err
		}
	}

	if value := strings.TrimSpace(getenv("IOSBK_PLIST_MAX_MIB")); value != "" {
		cfg.PlistMaxMiB, err = parseIntRange("IOSBK_PLIST_MAX_MIB", value, 1, 256)
		if err != nil {
			return Runtime{}, err
		}
	}

	if value := strings.TrimSpace(getenv("IOSBK_PRESENCE_INTERVAL")); value != "" {
		cfg.PresenceInterval, err = parseDurationRange("IOSBK_PRESENCE_INTERVAL", value, time.Second, 10*time.Minute)
		if err != nil {
			return Runtime{}, err
		}
	}
	if value := strings.TrimSpace(getenv("IOSBK_DEVICE_DISCONNECT_GRACE")); value != "" {
		cfg.DeviceDisconnectGrace, err = parseDurationRange("IOSBK_DEVICE_DISCONNECT_GRACE", value, 5*time.Second, 10*time.Minute)
		if err != nil {
			return Runtime{}, err
		}
	}
	for _, item := range []struct {
		name   string
		target *time.Duration
	}{
		{"IOSBK_BACKUP_PREPARATION_TIMEOUT", &cfg.BackupPreparationTimeout},
		{"IOSBK_BACKUP_INACTIVITY_TIMEOUT", &cfg.BackupInactivityTimeout},
		{"IOSBK_BACKUP_AUTHORIZATION_TIMEOUT", &cfg.BackupAuthorizationTimeout},
	} {
		if value := strings.TrimSpace(getenv(item.name)); value != "" {
			*item.target, err = parseDurationRange(item.name, value, time.Second, 24*time.Hour)
			if err != nil {
				return Runtime{}, err
			}
		}
	}
	if value := strings.TrimSpace(getenv("IOSBK_SCHEDULER_INTERVAL")); value != "" {
		cfg.SchedulerInterval, err = parseDurationRange("IOSBK_SCHEDULER_INTERVAL", value, time.Second, 24*time.Hour)
		if err != nil {
			return Runtime{}, err
		}
	}
	if value := strings.ToLower(strings.TrimSpace(getenv("IOSBK_NETMUXD_LOG_LEVEL"))); value != "" {
		switch value {
		case "error", "warn", "info", "debug", "trace":
			cfg.NetmuxdLogLevel = value
		default:
			return Runtime{}, fmt.Errorf("IOSBK_NETMUXD_LOG_LEVEL must be error/warn/info/debug/trace: %q", value)
		}
	}
	if strings.EqualFold(strings.TrimSpace(getenv("LOG_LEVEL")), "DEBUG") {
		cfg.USBMuxdVerbose = true
	}
	if value := strings.ToLower(strings.TrimSpace(getenv("IOSBK_USB_MODE"))); value != "" {
		switch value {
		case USBModeAuto, USBModeLocal, USBModeExternal, USBModeDisabled:
			cfg.USBMode = value
		default:
			return Runtime{}, fmt.Errorf("IOSBK_USB_MODE must be auto/local/external/disabled: %q", value)
		}
	}
	if raw := getenv("IOSBK_EXTERNAL_USBMUXD_SOCKET"); raw != "" {
		if cfg.USBMode != USBModeExternal {
			return Runtime{}, errors.New("IOSBK_EXTERNAL_USBMUXD_SOCKET is only allowed when IOSBK_USB_MODE=external")
		}
		cfg.ExternalUSBMuxdSocket, err = parseExternalUSBMuxdSocket("IOSBK_EXTERNAL_USBMUXD_SOCKET", strings.TrimSpace(raw))
		if err != nil {
			return Runtime{}, err
		}
	}
	if cfg.USBMode == USBModeExternal && cfg.ExternalUSBMuxdSocket == "" {
		return Runtime{}, errors.New("IOSBK_EXTERNAL_USBMUXD_SOCKET is required when IOSBK_USB_MODE=external")
	}
	if value := strings.ToLower(strings.TrimSpace(getenv("IOSBK_WIFI_BACKEND"))); value != "" {
		switch value {
		case WiFiBackendNetmuxd:
			cfg.WiFiBackend = value
		case "usbmuxd2":
			return Runtime{}, fmt.Errorf("%w: IOSBK_WIFI_BACKEND=usbmuxd2 is no longer supported; unset IOSBK_WIFI_BACKEND or set IOSBK_WIFI_BACKEND=netmuxd", ErrInvalidWiFiBackend)
		default:
			return Runtime{}, fmt.Errorf("%w: IOSBK_WIFI_BACKEND must be netmuxd: %q", ErrInvalidWiFiBackend, value)
		}
	}
	if value := strings.TrimSpace(getenv("IOSBK_WIFI_POWER_ASSERTION")); value != "" {
		cfg.WiFiPowerAssertion, err = parseStrictBool("IOSBK_WIFI_POWER_ASSERTION", value)
		if err != nil {
			return Runtime{}, err
		}
	}

	if value := strings.TrimSpace(getenv("IOSBK_MIN_FREE_BYTES")); value != "" {
		cfg.MinFreeBytes, err = strconv.ParseUint(value, 10, 64)
		if err != nil {
			return Runtime{}, fmt.Errorf("IOSBK_MIN_FREE_BYTES: %w", err)
		}
	}
	if value := strings.ToLower(strings.TrimSpace(getenv("IOSBK_COPY_CONCURRENCY"))); value != "" && value != "auto" {
		cfg.CopyConcurrency, err = parseIntRange("IOSBK_COPY_CONCURRENCY", value, 1, 4)
		if err != nil {
			return Runtime{}, err
		}
	}
	if value := strings.ToLower(strings.TrimSpace(getenv("IOSBK_WARM_WORKDIR_MODE"))); value != "" {
		switch value {
		case "auto", "always", "off":
			cfg.WarmWorkdirMode = value
		default:
			return Runtime{}, fmt.Errorf("IOSBK_WARM_WORKDIR_MODE must be auto/always/off: %q", value)
		}
	}
	if value := strings.TrimSpace(getenv("IOSBK_WARM_MIN_FREE_BYTES")); value != "" {
		parsed, parseErr := strconv.ParseUint(value, 10, 64)
		if parseErr != nil {
			return Runtime{}, fmt.Errorf("IOSBK_WARM_MIN_FREE_BYTES: %w", parseErr)
		}
		if parsed < minWarmMinFreeBytes || parsed > maxWarmMinFreeBytes {
			return Runtime{}, fmt.Errorf("IOSBK_WARM_MIN_FREE_BYTES must be between %d and %d: %d", minWarmMinFreeBytes, maxWarmMinFreeBytes, parsed)
		}
		cfg.WarmMinFreeBytes = parsed
	}
	if value := strings.TrimSpace(getenv("IOSBK_CONNECTOR_ENABLED")); value != "" {
		cfg.ConnectorEnabled, err = parseStrictBool("IOSBK_CONNECTOR_ENABLED", value)
		if err != nil {
			return Runtime{}, err
		}
	}
	if value := strings.TrimSpace(getenv("IOSBK_CONNECTOR_DOWNLOAD_BASE_URL")); value != "" {
		cfg.ConnectorDownloadBaseURL, err = parseConnectorDownloadBaseURL("IOSBK_CONNECTOR_DOWNLOAD_BASE_URL", value)
		if err != nil {
			return Runtime{}, err
		}
	}
	if value := strings.TrimSpace(getenv("IOSBK_WEBHOOK_ALLOW_CIDRS")); value != "" {
		cfg.WebhookAllowCIDRs, err = parsePrivateCIDRList("IOSBK_WEBHOOK_ALLOW_CIDRS", value)
		if err != nil {
			return Runtime{}, err
		}
	}
	if value := strings.TrimSpace(getenv("IOSBK_AUTOAUTH_ALLOW_CIDRS")); value != "" {
		cfg.AutoAuthAllowCIDRs, err = parsePrivateCIDRList("IOSBK_AUTOAUTH_ALLOW_CIDRS", value)
		if err != nil {
			return Runtime{}, err
		}
	}

	listenAddr, _ := netip.ParseAddr(cfg.ListenAddr)
	if !cfg.AuthEnabled && !listenAddr.IsLoopback() && !cfg.InsecureAllowRemote {
		return Runtime{}, errors.New("Listening on a non-loopback address with authentication disabled requires IOSBK_INSECURE_ALLOW_REMOTE=true")
	}
	return cfg, nil
}

// EffectiveAutoAuthAllowCIDRs returns AutoAuthAllowCIDRs when configured,
// otherwise falling back to WebhookAllowCIDRs.
func (cfg Runtime) EffectiveAutoAuthAllowCIDRs() []netip.Prefix {
	if len(cfg.AutoAuthAllowCIDRs) > 0 {
		return netguard.ClonePrefixes(cfg.AutoAuthAllowCIDRs)
	}
	return netguard.ClonePrefixes(cfg.WebhookAllowCIDRs)
}

func parsePrivateCIDRList(envName, raw string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, item := range strings.Split(raw, ",") {
		prefix, parseErr := netip.ParsePrefix(strings.TrimSpace(item))
		normalized, ok := netguard.NormalizePrivatePrefix(prefix)
		if parseErr != nil || !ok {
			return nil, fmt.Errorf("%s must contain only private CIDRs: %q", envName, item)
		}
		out = append(out, normalized)
	}
	return out, nil
}

// ServerAddress 返回适用于 net/http 的监听地址。
func (cfg Runtime) ServerAddress() string {
	return net.JoinHostPort(cfg.ListenAddr, strconv.Itoa(cfg.Port))
}

func parseStrictBool(name, value string) (bool, error) {
	switch strings.ToLower(value) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("%s must be true or false", name)
	}
}

func parseIntRange(name, value string, min, max int) (int, error) {
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	if parsed < min || parsed > max {
		return 0, fmt.Errorf("%s must be between %d and %d", name, min, max)
	}
	return parsed, nil
}

func parseDurationRange(name, value string, min, max time.Duration) (time.Duration, error) {
	parsed, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	if parsed < min || parsed > max {
		return 0, fmt.Errorf("%s must be between %s and %s", name, min, max)
	}
	return parsed, nil
}

func parseConnectorDownloadBaseURL(name, raw string) (string, error) {
	if strings.ContainsAny(raw, " \t\r\n'\"`$;|&<>(){}\\") {
		return "", fmt.Errorf("%s contains unsupported whitespace or shell characters", name)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("%s must use http or https", name)
	}
	if parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("%s must be a clean http(s) base URL without credentials, query, or fragment", name)
	}
	return strings.TrimRight(parsed.String(), "/"), nil
}

func cleanAbsolutePath(name, value string, allowFile bool) (string, error) {
	if !filepath.IsAbs(value) {
		return "", fmt.Errorf("%s must be an absolute path", name)
	}
	cleaned := filepath.Clean(value)
	if cleaned == string(filepath.Separator) {
		kind := "directory"
		if allowFile {
			kind = "file"
		}
		return "", fmt.Errorf("%s must not use the filesystem root as a %s", name, kind)
	}
	return cleaned, nil
}

func parseExternalUSBMuxdSocket(name, value string) (string, error) {
	if value == "" {
		return "", fmt.Errorf("%s must be an absolute Unix socket path", name)
	}
	if strings.ContainsAny(value, " \t\r\n\x00\\") {
		return "", fmt.Errorf("%s contains unsupported whitespace, control characters, or backslashes", name)
	}
	if strings.Contains(value, "://") || strings.Contains(value, ":") {
		return "", fmt.Errorf("%s must be an absolute Unix socket path, not a TCP or URI address: %q", name, value)
	}
	if !strings.HasPrefix(value, "/") || !filepath.IsAbs(value) {
		return "", fmt.Errorf("%s must be an absolute Unix socket path: %q", name, value)
	}
	if strings.HasSuffix(value, "/") {
		return "", fmt.Errorf("%s must point to a socket file, not a directory: %q", name, value)
	}
	for _, part := range strings.Split(value, "/") {
		if part == ".." {
			return "", fmt.Errorf("%s must not contain '..' path traversal segments: %q", name, value)
		}
	}
	cleaned := filepath.Clean(value)
	if cleaned == string(filepath.Separator) {
		return "", fmt.Errorf("%s must not use the filesystem root", name)
	}
	return cleaned, nil
}
