package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
)

const backupConfigSchemaVersion = 1

var (
	errUnsupportedBackupConfigSchema = errors.New("unsupported backup configuration schema_version")
	errBackupConfigCorrupt           = errors.New("backup configuration is missing primary or corrupted")
)

type backupConfigEnvelope struct {
	SchemaVersion int                     `json:"schema_version"`
	Configs       map[string]backupConfig `json:"configs"`
}

type backupConfigStore struct {
	mu           sync.Mutex
	path         string
	lastGoodPath string
	allowedRoots []string
	configs      map[string]backupConfig
	writeAtomic  func(string, []byte, os.FileMode) error
}

func newBackupConfigStore(path string, allowedRoots []string) *backupConfigStore {
	return &backupConfigStore{
		path:         path,
		lastGoodPath: path + ".last-good",
		allowedRoots: append([]string(nil), allowedRoots...),
		configs:      make(map[string]backupConfig),
	}
}

func (s *backupConfigStore) Load() (map[string]backupConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		// 仅当主文件与 .last-good 双双 ENOENT 时才是合法首次空卷；
		// 若主文件缺失但 .last-good 仍存在（或 .last-good 不可检），必须 Fail-Closed 且绝不包装 os.ErrNotExist。
		_, lastGoodErr := os.Lstat(s.lastGoodPath)
		if errors.Is(lastGoodErr, os.ErrNotExist) {
			s.configs = make(map[string]backupConfig)
			return cloneBackupConfigs(s.configs), nil
		}
		if lastGoodErr == nil {
			return nil, fmt.Errorf("%w: primary configuration %s is missing while last-good backup %s exists", errBackupConfigCorrupt, s.path, s.lastGoodPath)
		}
		return nil, fmt.Errorf("inspect last-good configuration %s: %w", s.lastGoodPath, lastGoodErr)
	}
	if err != nil {
		return nil, err
	}

	configs, legacy, err := s.decode(data)
	if err != nil {
		if errors.Is(err, errUnsupportedBackupConfigSchema) {
			return nil, err
		}
		fallback, fallbackErr := os.ReadFile(s.lastGoodPath)
		if fallbackErr != nil {
			// 切忌 %w 包装可能为 os.ErrNotExist 的 fallbackErr，避免误导外层把损坏配置判为空卷。
			return nil, fmt.Errorf("%w: primary invalid (%v); last-good unavailable (%v)", errBackupConfigCorrupt, err, fallbackErr)
		}
		configs, _, fallbackErr = s.decode(fallback)
		if fallbackErr != nil {
			return nil, fmt.Errorf("%w: primary invalid (%v); last-good invalid (%v)", errBackupConfigCorrupt, err, fallbackErr)
		}
	}

	if legacy {
		if err := s.saveLocked(configs); err != nil {
			return nil, fmt.Errorf("migrate legacy backup configuration: %w", err)
		}
	}
	s.configs = cloneBackupConfigs(configs)
	return cloneBackupConfigs(configs), nil
}

func (s *backupConfigStore) Put(cfg backupConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cfg.History.Count == 0 {
		cfg.History.Count = 2
	}
	if err := validateBackupConfig(cfg, s.allowedRoots); err != nil {
		return err
	}
	next := cloneBackupConfigs(s.configs)
	next[cfg.UDID] = cfg
	if err := s.saveLocked(next); err != nil {
		return err
	}
	s.configs = next
	return nil
}

func (s *backupConfigStore) Replace(configs map[string]backupConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := make(map[string]backupConfig, len(configs))
	for key, cfg := range configs {
		cfg.UDID = key
		if cfg.History.Count == 0 {
			cfg.History.Count = 2
		}
		if prev, existed := s.configs[key]; existed && prev.BackupDirectory == cfg.BackupDirectory {
			// 允许原样保留已加载且目录未变更的降级设备配置，避免单设备目录不可遍历阻断其他健康设备的持久化保存；
			// 新增设备或修改 BackupDirectory 仍必须走严格的 validateBackupConfig。
			if err := validateBackupConfig(cfg, s.allowedRoots); err != nil {
				if loadErr := validateBackupConfigForLoad(cfg, s.allowedRoots); loadErr != nil {
					return fmt.Errorf("configuration %s: %w", key, loadErr)
				}
				cfg.backupDirValidationDeferred = true
			} else {
				cfg.backupDirValidationDeferred = false
			}
		} else {
			if err := validateBackupConfig(cfg, s.allowedRoots); err != nil {
				return fmt.Errorf("configuration %s: %w", key, err)
			}
			cfg.backupDirValidationDeferred = false
		}
		next[key] = cfg
	}
	if err := s.saveLocked(next); err != nil {
		return err
	}
	s.configs = next
	return nil
}

func (s *backupConfigStore) decode(data []byte) (map[string]backupConfig, bool, error) {
	var probe struct {
		SchemaVersion *int `json:"schema_version"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return nil, false, err
	}

	if probe.SchemaVersion != nil {
		if *probe.SchemaVersion > backupConfigSchemaVersion || *probe.SchemaVersion < 1 {
			return nil, false, fmt.Errorf("%w: %d", errUnsupportedBackupConfigSchema, *probe.SchemaVersion)
		}
		var envelope backupConfigEnvelope
		if err := decodeStrictJSON(data, &envelope); err != nil {
			return nil, false, err
		}
		if envelope.Configs == nil {
			envelope.Configs = make(map[string]backupConfig)
		}
		if err := s.validateMap(envelope.Configs); err != nil {
			return nil, false, err
		}
		return envelope.Configs, false, nil
	}

	legacy := make(map[string]backupConfig)
	if err := decodeStrictJSON(data, &legacy); err != nil {
		return nil, false, err
	}
	if err := s.validateMap(legacy); err != nil {
		return nil, false, err
	}
	return legacy, true, nil
}

func (s *backupConfigStore) validateMap(configs map[string]backupConfig) error {
	for key, cfg := range configs {
		cfg.UDID = key
		if cfg.History.Count == 0 {
			cfg.History.Count = 2
		}
		if err := validateBackupConfig(cfg, s.allowedRoots); err != nil {
			if loadErr := validateBackupConfigForLoad(cfg, s.allowedRoots); loadErr != nil {
				return fmt.Errorf("configuration %s: %w", key, loadErr)
			}
			cfg.backupDirValidationDeferred = true
		} else {
			cfg.backupDirValidationDeferred = false
		}
		configs[key] = cfg
	}
	return nil
}

func (s *backupConfigStore) saveLocked(configs map[string]backupConfig) error {
	envelope := backupConfigEnvelope{SchemaVersion: backupConfigSchemaVersion, Configs: configs}
	data, err := json.MarshalIndent(envelope, "", "  ")
	if err != nil {
		return err
	}
	write := s.writeAtomic
	if write == nil {
		write = writeFileAtomic
	}
	if err := write(s.lastGoodPath, data, 0600); err != nil {
		return fmt.Errorf("write last-good configuration: %w", err)
	}
	if err := write(s.path, data, 0600); err != nil {
		return err
	}
	return nil
}

func decodeStrictJSON(data []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("JSON must contain exactly one value")
		}
		return err
	}
	return nil
}

func cloneBackupConfigs(configs map[string]backupConfig) map[string]backupConfig {
	clone := make(map[string]backupConfig, len(configs))
	for key, cfg := range configs {
		clone[key] = cfg
	}
	return clone
}
