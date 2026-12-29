package config

import "path/filepath"

// Paths 是从已校验 Runtime 派生的全部可写路径（启动审计与运行时存储的单一事实源）。
type Paths struct {
	BackupJobsDir            string
	BackupGenerationsDir     string
	BackupIndexDir           string
	BackupIndexTmpDir        string
	HistoryStoresFile        string
	ConfigsRoot              string
	BackupsRoot              string
	BackupBase               string
	BackupConfigFile         string
	BackupConfigLastGoodFile string
	SLAAlertsFile            string
	NotificationConfigFile   string
	AutoAuthConfigFile       string
	SecretsFile              string
	AuthCredentialsFile      string
	AdminPasswordFile        string
	TrustedDevicesFile       string
	SecretKeyFile            string
	CSRFSecretFile           string
}

// NewPaths 从运行配置派生全部可写路径。
func NewPaths(cfg Runtime) Paths {
	return Paths{
		BackupJobsDir:            filepath.Join(cfg.ConfigsRoot, "backup-jobs", "v1"),
		BackupGenerationsDir:     filepath.Join(cfg.ConfigsRoot, "backup-generations", "v1"),
		BackupIndexDir:           filepath.Join(cfg.ConfigsRoot, "backup-index", "v1"),
		BackupIndexTmpDir:        filepath.Join(cfg.ConfigsRoot, "backup-index", ".tmp"),
		HistoryStoresFile:        filepath.Join(cfg.ConfigsRoot, "history-stores.json"),
		ConfigsRoot:              cfg.ConfigsRoot,
		BackupsRoot:              cfg.BackupsRoot,
		BackupBase:               cfg.BackupsRoot,
		BackupConfigFile:         filepath.Join(cfg.ConfigsRoot, "backup_configs.json"),
		BackupConfigLastGoodFile: filepath.Join(cfg.ConfigsRoot, "backup_configs.json.last-good"),
		SLAAlertsFile:            filepath.Join(cfg.ConfigsRoot, "sla_alerts.json"),
		NotificationConfigFile:   filepath.Join(cfg.ConfigsRoot, "notification_configs.json"),
		AutoAuthConfigFile:       filepath.Join(cfg.ConfigsRoot, "auto_auth_configs.json"),
		SecretsFile:              filepath.Join(cfg.ConfigsRoot, "secrets.enc"),
		AuthCredentialsFile:      filepath.Join(cfg.ConfigsRoot, "auth_credentials.json"),
		AdminPasswordFile:        filepath.Join(cfg.ConfigsRoot, "admin_password"),
		TrustedDevicesFile:       filepath.Join(cfg.ConfigsRoot, "trusted_devices.json"),
		SecretKeyFile:            filepath.Join(cfg.ConfigsRoot, "secret_key"),
		CSRFSecretFile:           filepath.Join(cfg.ConfigsRoot, "csrf_secret.json"),
	}
}
