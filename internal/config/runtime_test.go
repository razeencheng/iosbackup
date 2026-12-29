package config_test

import (
	"errors"
	"math"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"iosbackup/internal/config"
)

func TestLoadDefaults(t *testing.T) {
	cfg, err := config.Load(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}

	if cfg.ListenAddr != "127.0.0.1" {
		t.Fatalf("listen address=%q", cfg.ListenAddr)
	}
	if cfg.PlistMaxMiB != 64 {
		t.Fatalf("plist budget=%d", cfg.PlistMaxMiB)
	}
	if cfg.Port != 8080 {
		t.Fatalf("port=%d", cfg.Port)
	}
	if cfg.ConfigsRoot != "/configs" || cfg.BackupsRoot != "/backups" {
		t.Fatalf("roots=%q,%q", cfg.ConfigsRoot, cfg.BackupsRoot)
	}
	if cfg.AuthEnabled {
		t.Fatal("auth must default to disabled")
	}
	if cfg.MaxHeavyJobs != 1 {
		t.Fatalf("max heavy jobs=%d", cfg.MaxHeavyJobs)
	}
	if cfg.InsecureAllowRemote || cfg.AdminPasswordFile != "" || cfg.MinFreeBytes != 0 {
		t.Fatalf("unexpected opt-in defaults: insecure=%v password=%q min-free=%d", cfg.InsecureAllowRemote, cfg.AdminPasswordFile, cfg.MinFreeBytes)
	}
	if cfg.PresenceInterval != 4*time.Second {
		t.Fatalf("presence interval=%s", cfg.PresenceInterval)
	}
	if cfg.DeviceDisconnectGrace != 30*time.Second {
		t.Fatalf("device disconnect grace=%s", cfg.DeviceDisconnectGrace)
	}
	if cfg.SchedulerInterval != 30*time.Second {
		t.Fatalf("scheduler interval=%s", cfg.SchedulerInterval)
	}
	if cfg.NetmuxdLogLevel != "warn" {
		t.Fatalf("netmuxd log level=%q", cfg.NetmuxdLogLevel)
	}
	if cfg.USBMuxdVerbose {
		t.Fatal("usbmuxd verbose logging must default to disabled")
	}
	if cfg.USBMode != config.USBModeAuto || cfg.ExternalUSBMuxdSocket != "" {
		t.Fatalf("usb defaults = mode:%q socket:%q, want auto/empty", cfg.USBMode, cfg.ExternalUSBMuxdSocket)
	}
	if cfg.WiFiBackend != config.WiFiBackendNetmuxd {
		t.Fatalf("Wi-Fi backend=%q", cfg.WiFiBackend)
	}
	if !cfg.WiFiPowerAssertion {
		t.Fatal("Wi-Fi power assertion must default to enabled")
	}
	if !cfg.ConnectorEnabled {
		t.Fatal("remote USB connector must default to enabled")
	}
	if cfg.ConnectorDownloadBaseURL != "" {
		t.Fatalf("connector download base URL=%q", cfg.ConnectorDownloadBaseURL)
	}
}

func TestLoadCustomValues(t *testing.T) {
	cfg, err := config.Load(mapEnv(map[string]string{
		"IOSBK_LISTEN_ADDR":             "192.0.2.10",
		"PORT":                          "9000",
		"IOSBK_PLIST_MAX_MIB":           "128",
		"IOSBK_CONFIGS_DIR":             "/srv/iosbackup/configs",
		"IOSBK_BACKUPS_DIR":             "/srv/iosbackup/backups",
		"IOSBK_AUTH_ENABLED":            "true",
		"IOSBK_ADMIN_PASSWORD_FILE":     "/run/secrets/iosbackup-password",
		"IOSBK_MAX_HEAVY_JOBS":          "2",
		"IOSBK_PRESENCE_INTERVAL":       "15s",
		"IOSBK_DEVICE_DISCONNECT_GRACE": "45s",
		"IOSBK_SCHEDULER_INTERVAL":      "1m",
		"IOSBK_NETMUXD_LOG_LEVEL":       "DEBUG",
		"LOG_LEVEL":                     "debug",
		"IOSBK_WIFI_BACKEND":            "netmuxd",
		"IOSBK_WIFI_POWER_ASSERTION":    "false",
		"IOSBK_MIN_FREE_BYTES":          "1048576",
		"IOSBK_WEBHOOK_ALLOW_CIDRS":     "192.168.0.0/16,fd00::/8",
	}))
	if err != nil {
		t.Fatal(err)
	}

	if cfg.ListenAddr != "192.0.2.10" || cfg.Port != 9000 {
		t.Fatalf("listen=%s:%d", cfg.ListenAddr, cfg.Port)
	}
	if cfg.ConfigsRoot != "/srv/iosbackup/configs" || cfg.BackupsRoot != "/srv/iosbackup/backups" {
		t.Fatalf("paths=%q,%q", cfg.ConfigsRoot, cfg.BackupsRoot)
	}
	if !cfg.AuthEnabled || cfg.AdminPasswordFile != "/run/secrets/iosbackup-password" {
		t.Fatalf("auth=%v password file=%q", cfg.AuthEnabled, cfg.AdminPasswordFile)
	}
	if cfg.PlistMaxMiB != 128 {
		t.Fatalf("plist budget=%d", cfg.PlistMaxMiB)
	}
	if cfg.MaxHeavyJobs != 2 || cfg.MinFreeBytes != 1048576 {
		t.Fatalf("limits=%d,%d", cfg.MaxHeavyJobs, cfg.MinFreeBytes)
	}
	if cfg.PresenceInterval != 15*time.Second || cfg.DeviceDisconnectGrace != 45*time.Second || cfg.SchedulerInterval != time.Minute {
		t.Fatalf("intervals=%s,%s,%s", cfg.PresenceInterval, cfg.DeviceDisconnectGrace, cfg.SchedulerInterval)
	}
	if cfg.NetmuxdLogLevel != "debug" || cfg.WiFiBackend != config.WiFiBackendNetmuxd || !cfg.USBMuxdVerbose {
		t.Fatalf("netmuxd=%q backend=%q usbmuxdVerbose=%v", cfg.NetmuxdLogLevel, cfg.WiFiBackend, cfg.USBMuxdVerbose)
	}
	if cfg.WiFiPowerAssertion {
		t.Fatal("Wi-Fi power assertion override should disable it")
	}
	wantCIDRs := []netip.Prefix{mustPrefix("192.168.0.0/16"), mustPrefix("fd00::/8")}
	if !reflect.DeepEqual(cfg.WebhookAllowCIDRs, wantCIDRs) {
		t.Fatalf("webhook allowlist=%v", cfg.WebhookAllowCIDRs)
	}
}

func TestLoadNormalizesValidatedValues(t *testing.T) {
	cfg, err := config.Load(mapEnv(map[string]string{
		"IOSBK_LISTEN_ADDR":             " 2001:0db8::1 ",
		"PORT":                          "65535",
		"IOSBK_CONFIGS_DIR":             "/srv/iosbackup/../config",
		"IOSBK_BACKUPS_DIR":             "/srv/iosbackup/../backup",
		"IOSBK_AUTH_ENABLED":            " TRUE ",
		"IOSBK_ADMIN_PASSWORD_FILE":     "/run/secrets/../iosbackup-password",
		"IOSBK_MAX_HEAVY_JOBS":          "2",
		"IOSBK_PRESENCE_INTERVAL":       "10m",
		"IOSBK_DEVICE_DISCONNECT_GRACE": "5s",
		"IOSBK_SCHEDULER_INTERVAL":      "24h",
		"IOSBK_NETMUXD_LOG_LEVEL":       " TRACE ",
		"IOSBK_WIFI_BACKEND":            " NETMUXD ",
		"IOSBK_WIFI_POWER_ASSERTION":    " FALSE ",
		"IOSBK_MIN_FREE_BYTES":          "18446744073709551615",
		"IOSBK_WEBHOOK_ALLOW_CIDRS":     " 192.168.1.23/16 , fd12:3456::1234/64 ",
	}))
	if err != nil {
		t.Fatal(err)
	}

	if cfg.ListenAddr != "2001:db8::1" || cfg.ServerAddress() != "[2001:db8::1]:65535" {
		t.Fatalf("normalized listen address=%q server=%q", cfg.ListenAddr, cfg.ServerAddress())
	}
	if cfg.ConfigsRoot != "/srv/config" || cfg.BackupsRoot != "/srv/backup" || cfg.AdminPasswordFile != "/run/iosbackup-password" {
		t.Fatalf("normalized paths=%q,%q,%q", cfg.ConfigsRoot, cfg.BackupsRoot, cfg.AdminPasswordFile)
	}
	if cfg.PresenceInterval != 10*time.Minute || cfg.DeviceDisconnectGrace != 5*time.Second || cfg.SchedulerInterval != 24*time.Hour {
		t.Fatalf("boundary durations=%s,%s,%s", cfg.PresenceInterval, cfg.DeviceDisconnectGrace, cfg.SchedulerInterval)
	}
	if cfg.NetmuxdLogLevel != "trace" || cfg.WiFiBackend != config.WiFiBackendNetmuxd || cfg.WiFiPowerAssertion {
		t.Fatalf("normalized modes=%q,%q,%v", cfg.NetmuxdLogLevel, cfg.WiFiBackend, cfg.WiFiPowerAssertion)
	}
	if cfg.MinFreeBytes != math.MaxUint64 {
		t.Fatalf("min free bytes=%d", cfg.MinFreeBytes)
	}
	wantCIDRs := []netip.Prefix{mustPrefix("192.168.0.0/16"), mustPrefix("fd12:3456::/64")}
	if !reflect.DeepEqual(cfg.WebhookAllowCIDRs, wantCIDRs) {
		t.Fatalf("masked CIDRs=%v", cfg.WebhookAllowCIDRs)
	}
}

func TestLoadRejectsInvalidValues(t *testing.T) {
	tests := []map[string]string{
		{"IOSBK_AUTH_ENABLED": "maybe"},
		{"IOSBK_INSECURE_ALLOW_REMOTE": "maybe"},
		{"PORT": "0"},
		{"PORT": "65536"},
		{"IOSBK_PLIST_MAX_MIB": "0"}, {"IOSBK_PLIST_MAX_MIB": "257"}, {"IOSBK_PLIST_MAX_MIB": "64MiB"},
		{"IOSBK_LISTEN_ADDR": "not-an-address"},
		{"IOSBK_MAX_HEAVY_JOBS": "0"},
		{"IOSBK_MAX_HEAVY_JOBS": "3"},
		{"IOSBK_CONFIGS_DIR": "relative"},
		{"IOSBK_CONFIGS_DIR": "/"},
		{"IOSBK_BACKUPS_DIR": "relative"},
		{"IOSBK_BACKUPS_DIR": "/"},
		{"IOSBK_ADMIN_PASSWORD_FILE": "relative"},
		{"IOSBK_ADMIN_PASSWORD_FILE": "/"},
		{"IOSBK_PRESENCE_INTERVAL": "500ms"},
		{"IOSBK_DEVICE_DISCONNECT_GRACE": "4s"},
		{"IOSBK_SCHEDULER_INTERVAL": "0s"},
		{"IOSBK_NETMUXD_LOG_LEVEL": "verbose"},
		{"IOSBK_WIFI_BACKEND": "usbmuxd2"},
		{"IOSBK_WIFI_BACKEND": " USBMUXD2 "},
		{"IOSBK_WIFI_BACKEND": "other"},
		{"IOSBK_WIFI_POWER_ASSERTION": "yes"},
		{"IOSBK_MIN_FREE_BYTES": "-1"},
		{"IOSBK_WEBHOOK_ALLOW_CIDRS": "0.0.0.0/0"},
		{"IOSBK_WEBHOOK_ALLOW_CIDRS": "not-a-cidr"},
	}

	for _, env := range tests {
		if _, err := config.Load(mapEnv(env)); err == nil {
			t.Fatalf("accepted %#v", env)
		}
	}
}

func TestLoadPreservesValidationErrors(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{name: "conflicting key sources", env: map[string]string{"IOSBK_SECRET_KEY": "not-a-real-key", "IOSBK_SECRET_KEY_FILE": "/run/secrets/key"}, want: "IOSBK_SECRET_KEY and IOSBK_SECRET_KEY_FILE cannot both be configured"},
		{name: "bool", env: map[string]string{"IOSBK_AUTH_ENABLED": "maybe"}, want: "IOSBK_AUTH_ENABLED must be true or false"},
		{name: "port range", env: map[string]string{"PORT": "0"}, want: "PORT must be between 1 and 65535"},
		{name: "directory root", env: map[string]string{"IOSBK_CONFIGS_DIR": "/"}, want: "IOSBK_CONFIGS_DIR must not use the filesystem root as a directory"},
		{name: "file root", env: map[string]string{"IOSBK_ADMIN_PASSWORD_FILE": "/"}, want: "IOSBK_ADMIN_PASSWORD_FILE must not use the filesystem root as a file"},
		{name: "heavy jobs", env: map[string]string{"IOSBK_MAX_HEAVY_JOBS": "3"}, want: "IOSBK_MAX_HEAVY_JOBS must be between 1 and 2"},
		{name: "presence duration", env: map[string]string{"IOSBK_PRESENCE_INTERVAL": "500ms"}, want: "IOSBK_PRESENCE_INTERVAL must be between 1s and 10m0s"},
		{name: "log level", env: map[string]string{"IOSBK_NETMUXD_LOG_LEVEL": "verbose"}, want: "IOSBK_NETMUXD_LOG_LEVEL must be error/warn/info/debug/trace: \"verbose\""},
		{name: "removed Wi-Fi backend", env: map[string]string{"IOSBK_WIFI_BACKEND": "usbmuxd2"}, want: "invalid Wi-Fi backend: IOSBK_WIFI_BACKEND=usbmuxd2 is no longer supported; unset IOSBK_WIFI_BACKEND or set IOSBK_WIFI_BACKEND=netmuxd"},
		{name: "Wi-Fi backend", env: map[string]string{"IOSBK_WIFI_BACKEND": "other"}, want: "invalid Wi-Fi backend: IOSBK_WIFI_BACKEND must be netmuxd: \"other\""},
		{name: "public CIDR", env: map[string]string{"IOSBK_WEBHOOK_ALLOW_CIDRS": "0.0.0.0/0"}, want: "IOSBK_WEBHOOK_ALLOW_CIDRS must contain only private CIDRs: \"0.0.0.0/0\""},
		{name: "remote acknowledgement", env: map[string]string{"IOSBK_LISTEN_ADDR": "0.0.0.0"}, want: "Listening on a non-loopback address with authentication disabled requires IOSBK_INSECURE_ALLOW_REMOTE=true"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := config.Load(mapEnv(tt.env))
			if err == nil || err.Error() != tt.want {
				t.Fatalf("error=%v, want %q", err, tt.want)
			}
			if _, isWiFi := tt.env["IOSBK_WIFI_BACKEND"]; isWiFi && !errors.Is(err, config.ErrInvalidWiFiBackend) {
				t.Fatalf("Wi-Fi backend error must wrap ErrInvalidWiFiBackend: %v", err)
			}
		})
	}
}

func TestLoadRequiresAcknowledgementForUnauthenticatedNonLoopback(t *testing.T) {
	if _, err := config.Load(mapEnv(map[string]string{"IOSBK_LISTEN_ADDR": "0.0.0.0"})); err == nil {
		t.Fatal("unauthenticated non-loopback listener must require acknowledgement")
	}

	cfg, err := config.Load(mapEnv(map[string]string{
		"IOSBK_LISTEN_ADDR":           "0.0.0.0",
		"IOSBK_INSECURE_ALLOW_REMOTE": "true",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.InsecureAllowRemote {
		t.Fatal("explicit acknowledgement was not retained")
	}
}

func TestServerAddressJoinsIPv4AndIPv6(t *testing.T) {
	tests := []struct {
		name string
		cfg  config.Runtime
		want string
	}{
		{name: "IPv4", cfg: config.Runtime{ListenAddr: "127.0.0.1", Port: 8080}, want: "127.0.0.1:8080"},
		{name: "IPv6", cfg: config.Runtime{ListenAddr: "::1", Port: 9000}, want: "[::1]:9000"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cfg.ServerAddress(); got != tt.want {
				t.Fatalf("ServerAddress()=%q, want %q", got, tt.want)
			}
		})
	}
}

func TestDefaultAndLoadDoNotShareWebhookAllowCIDRs(t *testing.T) {
	first := config.Default()
	second := config.Default()
	if first.WebhookAllowCIDRs != nil || second.WebhookAllowCIDRs != nil {
		t.Fatalf("default allowlists must remain nil: %v %v", first.WebhookAllowCIDRs, second.WebhookAllowCIDRs)
	}

	env := mapEnv(map[string]string{"IOSBK_WEBHOOK_ALLOW_CIDRS": "192.168.0.0/16,fd00::/8"})
	loadedA, err := config.Load(env)
	if err != nil {
		t.Fatal(err)
	}
	loadedB, err := config.Load(env)
	if err != nil {
		t.Fatal(err)
	}
	loadedA.WebhookAllowCIDRs[0] = mustPrefix("172.16.0.0/12")
	if loadedB.WebhookAllowCIDRs[0] == loadedA.WebhookAllowCIDRs[0] {
		t.Fatal("Load results share mutable allowlist backing storage")
	}
}

func TestNewPathsDerivesAllWritablePaths(t *testing.T) {
	paths := config.NewPaths(config.Runtime{
		ConfigsRoot: "/srv/config",
		BackupsRoot: "/srv/backup",
	})
	want := config.Paths{
		BackupJobsDir:            "/srv/config/backup-jobs/v1",
		BackupGenerationsDir:     "/srv/config/backup-generations/v1",
		BackupIndexDir:           "/srv/config/backup-index/v1",
		BackupIndexTmpDir:        "/srv/config/backup-index/.tmp",
		HistoryStoresFile:        "/srv/config/history-stores.json",
		ConfigsRoot:              "/srv/config",
		BackupsRoot:              "/srv/backup",
		BackupBase:               "/srv/backup",
		BackupConfigFile:         "/srv/config/backup_configs.json",
		BackupConfigLastGoodFile: "/srv/config/backup_configs.json.last-good",
		SLAAlertsFile:            "/srv/config/sla_alerts.json",
		NotificationConfigFile:   "/srv/config/notification_configs.json",
		AutoAuthConfigFile:       "/srv/config/auto_auth_configs.json",
		SecretsFile:              "/srv/config/secrets.enc",
		AuthCredentialsFile:      "/srv/config/auth_credentials.json",
		AdminPasswordFile:        "/srv/config/admin_password",
		TrustedDevicesFile:       "/srv/config/trusted_devices.json",
		SecretKeyFile:            "/srv/config/secret_key",
		CSRFSecretFile:           "/srv/config/csrf_secret.json",
	}
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths=%+v, want %+v", paths, want)
	}
}

func TestTrustDeviceConfiguration(t *testing.T) {
	// 默认关闭：不配置任何变量时，认证行为与引入该能力之前一致。
	cfg, err := config.Load(mapEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TrustDeviceEnabled {
		t.Fatal("IOSBK_TRUST_DEVICE_ENABLED 默认必须为 false")
	}
	if cfg.TrustDeviceDays != 90 {
		t.Fatalf("设备信任有效期默认应为 90，得到 %d", cfg.TrustDeviceDays)
	}

	cfg, err = config.Load(mapEnv(map[string]string{
		"IOSBK_TRUST_DEVICE_ENABLED": " true ",
		"IOSBK_TRUST_DEVICE_DAYS":    "30",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.TrustDeviceEnabled || cfg.TrustDeviceDays != 30 {
		t.Fatalf("开关与有效期没有正确解析: %+v", cfg)
	}

	for _, days := range []string{"1", "365"} {
		cfg, err = config.Load(mapEnv(map[string]string{
			"IOSBK_TRUST_DEVICE_ENABLED": "true",
			"IOSBK_TRUST_DEVICE_DAYS":    days,
		}))
		if err != nil {
			t.Fatalf("合法天数 %s 不应被拒绝: %v", days, err)
		}
	}

	for _, values := range []map[string]string{
		{"IOSBK_TRUST_DEVICE_ENABLED": "yes"},
		{"IOSBK_TRUST_DEVICE_ENABLED": "on"},
		{"IOSBK_TRUST_DEVICE_DAYS": "0"},
		{"IOSBK_TRUST_DEVICE_DAYS": "-1"},
		{"IOSBK_TRUST_DEVICE_DAYS": "366"},
		{"IOSBK_TRUST_DEVICE_DAYS": "30天"},
	} {
		if _, err := config.Load(mapEnv(values)); err == nil {
			t.Fatalf("%v 应被拒绝", values)
		}
	}
}

func mapEnv(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func mustPrefix(value string) netip.Prefix {
	return netip.MustParsePrefix(value)
}

func TestBackupTimeoutConfiguration(t *testing.T) {
	values := map[string]string{"IOSBK_BACKUP_PREPARATION_TIMEOUT": "45m", "IOSBK_BACKUP_INACTIVITY_TIMEOUT": "12m", "IOSBK_BACKUP_AUTHORIZATION_TIMEOUT": "7m"}
	cfg, err := config.Load(func(key string) string { return values[key] })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BackupPreparationTimeout != 45*time.Minute || cfg.BackupInactivityTimeout != 12*time.Minute || cfg.BackupAuthorizationTimeout != 7*time.Minute {
		t.Fatalf("timeouts not loaded: %+v", cfg)
	}
	for key := range values {
		for _, value := range []string{"0", "-1s", "25h", "bad"} {
			_, err := config.Load(func(k string) string {
				if k == key {
					return value
				}
				return ""
			})
			if err == nil {
				t.Errorf("%s=%s should fail startup validation", key, value)
			}
		}
	}
}

func TestSecretKeyRuntimeSources(t *testing.T) {
	for _, values := range []map[string]string{
		{}, {"IOSBK_SECRET_KEY": "  ", "IOSBK_SECRET_KEY_FILE": ""},
		{"IOSBK_SECRET_KEY": "encoded-key"}, {"IOSBK_SECRET_KEY_FILE": " /run/secrets/key "},
	} {
		cfg, err := config.Load(mapEnv(values))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.SecretKey != values["IOSBK_SECRET_KEY"] || cfg.SecretKeyFile != strings.TrimSpace(values["IOSBK_SECRET_KEY_FILE"]) {
			t.Fatal("配置源没有正确解析")
		}
	}
	for _, values := range []map[string]string{
		{"IOSBK_SECRET_KEY": "encoded-key", "IOSBK_SECRET_KEY_FILE": "/run/secrets/key"},
		{"IOSBK_SECRET_KEY_FILE": "relative"}, {"IOSBK_SECRET_KEY_FILE": "/"},
	} {
		if _, err := config.Load(mapEnv(values)); err == nil {
			t.Fatal("冲突或非法路径应被拒绝")
		}
	}
}

func TestConnectorRuntimeConfig(t *testing.T) {
	cfg, err := config.Load(mapEnv(map[string]string{
		"IOSBK_CONNECTOR_ENABLED":           "false",
		"IOSBK_CONNECTOR_DOWNLOAD_BASE_URL": " https://mirror.example.com/iosbk-connector/ ",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConnectorEnabled {
		t.Fatal("IOSBK_CONNECTOR_ENABLED=false was not applied")
	}
	if cfg.ConnectorDownloadBaseURL != "https://mirror.example.com/iosbk-connector" {
		t.Fatalf("normalized base URL = %q", cfg.ConnectorDownloadBaseURL)
	}

	enabledCfg, err := config.Load(mapEnv(map[string]string{
		"IOSBK_CONNECTOR_ENABLED": "true",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !enabledCfg.ConnectorEnabled {
		t.Fatal("IOSBK_CONNECTOR_ENABLED=true was not applied")
	}

	for _, bad := range []string{
		"ftp://mirror.example.com/connector",
		"https://user:pass@mirror.example.com/connector",
		"https://mirror.example.com/connector?a=1",
		"https://mirror.example.com/connector#frag",
		"https://mirror.example.com/connector;rm -rf /",
		"https://mirror.example.com/connector'test",
		"https://",
	} {
		if _, err := config.Load(mapEnv(map[string]string{
			"IOSBK_CONNECTOR_DOWNLOAD_BASE_URL": bad,
		})); err == nil {
			t.Fatalf("invalid IOSBK_CONNECTOR_DOWNLOAD_BASE_URL %q was accepted", bad)
		}
	}
	if _, err := config.Load(mapEnv(map[string]string{
		"IOSBK_CONNECTOR_ENABLED": "1",
	})); err == nil {
		t.Fatal("non-strict IOSBK_CONNECTOR_ENABLED should be rejected")
	}
}

func TestCopyConcurrencyAndWarmWorkdirConfig(t *testing.T) {
	def, err := config.Load(mapEnv(nil))
	if err != nil {
		t.Fatalf("default config: %v", err)
	}
	if def.CopyConcurrency != 0 {
		t.Fatalf("default CopyConcurrency = %d, want 0 (auto)", def.CopyConcurrency)
	}
	if def.WarmWorkdirMode != "auto" {
		t.Fatalf("default WarmWorkdirMode = %q, want auto", def.WarmWorkdirMode)
	}
	if def.WarmMinFreeBytes != 20<<30 {
		t.Fatalf("default WarmMinFreeBytes = %d, want %d", def.WarmMinFreeBytes, uint64(20<<30))
	}

	custom, err := config.Load(mapEnv(map[string]string{
		"IOSBK_COPY_CONCURRENCY":    "3",
		"IOSBK_WARM_WORKDIR_MODE":   " ALWAYS ",
		"IOSBK_WARM_MIN_FREE_BYTES": "10737418240",
	}))
	if err != nil {
		t.Fatalf("custom config: %v", err)
	}
	if custom.CopyConcurrency != 3 || custom.WarmWorkdirMode != "always" || custom.WarmMinFreeBytes != 10<<30 {
		t.Fatalf("unexpected custom values: %+v", custom)
	}

	autoCfg, err := config.Load(mapEnv(map[string]string{
		"IOSBK_COPY_CONCURRENCY":  " AUTO ",
		"IOSBK_WARM_WORKDIR_MODE": "off",
	}))
	if err != nil {
		t.Fatalf("auto/off config: %v", err)
	}
	if autoCfg.CopyConcurrency != 0 || autoCfg.WarmWorkdirMode != "off" {
		t.Fatalf("unexpected auto/off values: %+v", autoCfg)
	}

	for _, bad := range []map[string]string{
		{"IOSBK_COPY_CONCURRENCY": "0"},
		{"IOSBK_COPY_CONCURRENCY": "5"},
		{"IOSBK_COPY_CONCURRENCY": "fast"},
		{"IOSBK_WARM_WORKDIR_MODE": "reflink"},
		{"IOSBK_WARM_MIN_FREE_BYTES": "1024"},
		{"IOSBK_WARM_MIN_FREE_BYTES": "2199023255552"},
		{"IOSBK_WARM_MIN_FREE_BYTES": "not-a-number"},
	} {
		if _, err := config.Load(mapEnv(bad)); err == nil {
			t.Fatalf("expected error for invalid env %#v", bad)
		}
	}
}

func TestExplicitSecretFileWhitespaceIsNotUnset(t *testing.T) {
	for _, name := range []string{"IOSBK_ADMIN_PASSWORD_FILE", "IOSBK_SECRET_KEY_FILE"} {
		t.Run(name, func(t *testing.T) {
			for _, value := range []string{" ", "\t\n"} {
				if _, err := config.Load(mapEnv(map[string]string{name: value})); err == nil {
					t.Fatalf("非空的非法显式%s不能回退默认生成", name)
				}
			}
			if _, err := config.Load(mapEnv(map[string]string{name: ""})); err != nil {
				t.Fatalf("只有空串视为未设置: %v", err)
			}
		})
	}
}

func TestLoadAutoAuthAllowCIDRsAndWebhookFallback(t *testing.T) {
	// Default: no auto-auth CIDR falls back to webhook CIDR if set, else nil.
	def, err := config.Load(mapEnv(map[string]string{
		"IOSBK_WEBHOOK_ALLOW_CIDRS": "192.168.10.0/24",
	}))
	if err != nil {
		t.Fatalf("load webhook fallback: %v", err)
	}
	wantFallback := []netip.Prefix{mustPrefix("192.168.10.0/24")}
	if !reflect.DeepEqual(def.EffectiveAutoAuthAllowCIDRs(), wantFallback) {
		t.Fatalf("EffectiveAutoAuthAllowCIDRs = %v, want %v", def.EffectiveAutoAuthAllowCIDRs(), wantFallback)
	}

	// Explicit IOSBK_AUTOAUTH_ALLOW_CIDRS overrides webhook CIDRs.
	explicit, err := config.Load(mapEnv(map[string]string{
		"IOSBK_WEBHOOK_ALLOW_CIDRS":  "192.168.10.0/24",
		"IOSBK_AUTOAUTH_ALLOW_CIDRS": "10.20.30.42/32,100.64.0.0/16",
	}))
	if err != nil {
		t.Fatalf("load explicit autoauth CIDRs: %v", err)
	}
	wantExplicit := []netip.Prefix{mustPrefix("10.20.30.42/32"), mustPrefix("100.64.0.0/16")}
	if !reflect.DeepEqual(explicit.EffectiveAutoAuthAllowCIDRs(), wantExplicit) {
		t.Fatalf("EffectiveAutoAuthAllowCIDRs = %v, want %v", explicit.EffectiveAutoAuthAllowCIDRs(), wantExplicit)
	}

	// IPv4-mapped IPv6 private prefix is normalized to IPv4 so it matches unmapped dials.
	mapped, err := config.Load(mapEnv(map[string]string{
		"IOSBK_AUTOAUTH_ALLOW_CIDRS": "::ffff:192.168.50.0/120",
	}))
	if err != nil {
		t.Fatalf("load mapped prefix: %v", err)
	}
	wantMapped := []netip.Prefix{mustPrefix("192.168.50.0/24")}
	if !reflect.DeepEqual(mapped.EffectiveAutoAuthAllowCIDRs(), wantMapped) {
		t.Fatalf("mapped CIDR = %v, want %v", mapped.EffectiveAutoAuthAllowCIDRs(), wantMapped)
	}

	// Non-private or supernet CIDRs are rejected.
	for _, bad := range []string{"127.0.0.1/32", "8.8.8.0/24", "10.0.0.0/1", "192.168.1.1"} {
		if _, err := config.Load(mapEnv(map[string]string{"IOSBK_AUTOAUTH_ALLOW_CIDRS": bad})); err == nil {
			t.Fatalf("expected error for invalid IOSBK_AUTOAUTH_ALLOW_CIDRS=%q", bad)
		}
	}
}

func TestUSBModeAndExternalSocketConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name       string
		env        map[string]string
		wantMode   string
		wantSocket string
	}{
		{name: "default_auto", env: nil, wantMode: config.USBModeAuto},
		{name: "explicit_auto_trimmed", env: map[string]string{"IOSBK_USB_MODE": " AUTO "}, wantMode: config.USBModeAuto},
		{name: "explicit_local", env: map[string]string{"IOSBK_USB_MODE": "Local"}, wantMode: config.USBModeLocal},
		{name: "explicit_disabled", env: map[string]string{"IOSBK_USB_MODE": "DISABLED"}, wantMode: config.USBModeDisabled},
		{
			name: "explicit_external_with_socket",
			env: map[string]string{
				"IOSBK_USB_MODE":                "external",
				"IOSBK_EXTERNAL_USBMUXD_SOCKET": " /run/host-usbmuxd/usbmuxd ",
			},
			wantMode:   config.USBModeExternal,
			wantSocket: "/run/host-usbmuxd/usbmuxd",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.Load(mapEnv(tc.env))
			if err != nil {
				t.Fatalf("config.Load(%v) failed: %v", tc.env, err)
			}
			if cfg.USBMode != tc.wantMode || cfg.ExternalUSBMuxdSocket != tc.wantSocket {
				t.Fatalf("got mode=%q socket=%q, want %q / %q", cfg.USBMode, cfg.ExternalUSBMuxdSocket, tc.wantMode, tc.wantSocket)
			}
		})
	}

	invalidCases := []struct {
		name string
		env  map[string]string
	}{
		{name: "unknown_mode", env: map[string]string{"IOSBK_USB_MODE": "usb"}},
		{name: "external_missing_socket", env: map[string]string{"IOSBK_USB_MODE": "external"}},
		{name: "external_whitespace_socket", env: map[string]string{"IOSBK_USB_MODE": "external", "IOSBK_EXTERNAL_USBMUXD_SOCKET": "   "}},
		{name: "socket_in_auto", env: map[string]string{"IOSBK_EXTERNAL_USBMUXD_SOCKET": "/var/run/usbmuxd"}},
		{name: "socket_in_local", env: map[string]string{"IOSBK_USB_MODE": "local", "IOSBK_EXTERNAL_USBMUXD_SOCKET": "/var/run/usbmuxd"}},
		{name: "socket_in_disabled", env: map[string]string{"IOSBK_USB_MODE": "disabled", "IOSBK_EXTERNAL_USBMUXD_SOCKET": "/var/run/usbmuxd"}},
		{name: "relative_path", env: map[string]string{"IOSBK_USB_MODE": "external", "IOSBK_EXTERNAL_USBMUXD_SOCKET": "var/run/usbmuxd"}},
		{name: "dotdot_segment", env: map[string]string{"IOSBK_USB_MODE": "external", "IOSBK_EXTERNAL_USBMUXD_SOCKET": "/var/run/../tmp/usbmuxd"}},
		{name: "dotdot_relative", env: map[string]string{"IOSBK_USB_MODE": "external", "IOSBK_EXTERNAL_USBMUXD_SOCKET": "../usbmuxd"}},
		{name: "tcp_host_port", env: map[string]string{"IOSBK_USB_MODE": "external", "IOSBK_EXTERNAL_USBMUXD_SOCKET": "127.0.0.1:27015"}},
		{name: "tcp_scheme", env: map[string]string{"IOSBK_USB_MODE": "external", "IOSBK_EXTERNAL_USBMUXD_SOCKET": "tcp://127.0.0.1:27015"}},
		{name: "unix_scheme", env: map[string]string{"IOSBK_USB_MODE": "external", "IOSBK_EXTERNAL_USBMUXD_SOCKET": "unix:///var/run/usbmuxd"}},
		{name: "trailing_slash_dir", env: map[string]string{"IOSBK_USB_MODE": "external", "IOSBK_EXTERNAL_USBMUXD_SOCKET": "/var/run/"}},
		{name: "root_path", env: map[string]string{"IOSBK_USB_MODE": "external", "IOSBK_EXTERNAL_USBMUXD_SOCKET": "/"}},
		{name: "backslash", env: map[string]string{"IOSBK_USB_MODE": "external", "IOSBK_EXTERNAL_USBMUXD_SOCKET": `/var/run\usbmuxd`}},
		{name: "embedded_space", env: map[string]string{"IOSBK_USB_MODE": "external", "IOSBK_EXTERNAL_USBMUXD_SOCKET": "/var/run/usb muxd"}},
	}
	for _, tc := range invalidCases {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			if _, err := config.Load(mapEnv(tc.env)); err == nil {
				t.Fatalf("expected invalid USB config %v to be rejected", tc.env)
			}
		})
	}
}
