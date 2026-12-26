package config

import "path/filepath"

// Paths 是从已校验 Runtime 派生的全部可写路径。
type Paths struct {
	BackupJobsDir          string
	ConfigsRoot            string
	BackupsRoot            string
	BackupBase             string
	BackupConfigFile       string
	NotificationConfigFile string
	AutoAuthConfigFile     string
	SecretsFile            string
	AuthCredentialsFile    string
	AdminPasswordFile      string
	TrustedDevicesFile     string
	SecretKeyFile          string
	CSRFSecretFile         string
}

// NewPaths 从运行配置派生全部可写路径。
func NewPaths(cfg Runtime) Paths {
	return Paths{
		BackupJobsDir:          filepath.Join(cfg.ConfigsRoot, "backup-jobs", "v1"),
		ConfigsRoot:            cfg.ConfigsRoot,
		BackupsRoot:            cfg.BackupsRoot,
		BackupBase:             cfg.BackupsRoot,
		BackupConfigFile:       filepath.Join(cfg.ConfigsRoot, "backup_configs.json"),
		NotificationConfigFile: filepath.Join(cfg.ConfigsRoot, "notification_configs.json"),
		AutoAuthConfigFile:     filepath.Join(cfg.ConfigsRoot, "auto_auth_configs.json"),
		SecretsFile:            filepath.Join(cfg.ConfigsRoot, "secrets.enc"),
		AuthCredentialsFile:    filepath.Join(cfg.ConfigsRoot, "auth_credentials.json"),
		AdminPasswordFile:      filepath.Join(cfg.ConfigsRoot, "admin_password"),
		TrustedDevicesFile:     filepath.Join(cfg.ConfigsRoot, "trusted_devices.json"),
		SecretKeyFile:          filepath.Join(cfg.ConfigsRoot, "secret_key"),
		CSRFSecretFile:         filepath.Join(cfg.ConfigsRoot, "csrf_secret.json"),
	}
}
