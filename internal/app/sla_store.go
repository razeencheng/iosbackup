package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"iosbackup/internal/i18n"
	"iosbackup/internal/persistence"
)

const (
	slaAlertsSchemaVersion = 1
	minStaleAlertDays      = 1
	maxStaleAlertDays      = 365
	staleAlertCooldown     = 24 * time.Hour
	staleAlertEvalInterval = 1 * time.Minute
)

type slaAlertsFile struct {
	SchemaVersion int                       `json:"schema_version"`
	Devices       map[string]deviceSLAState `json:"devices"`
}

// deviceSLAState 独立持久化每设备的超时未备份策略与运行态去重信息。
// 不写入 backup_configs.json，确保回滚至 v1.6.1 时不会触发 decodeStrictJSON 失败。
type deviceSLAState struct {
	StaleAlertDays     int       `json:"stale_alert_days,omitempty"`
	FirstObservedAt    time.Time `json:"first_observed_at,omitempty"`
	LastKnownBackupAt  time.Time `json:"last_known_backup_at,omitempty"`
	StaleAnchorAt      time.Time `json:"stale_anchor_at,omitempty"`
	StaleLastAlertedAt time.Time `json:"stale_last_alerted_at,omitempty"`
	StaleAlertCount    int       `json:"stale_alert_count,omitempty"`
	Paused             bool      `json:"paused,omitempty"`
}

func (s deviceSLAState) isEmpty() bool {
	return s.StaleAlertDays == 0 &&
		s.FirstObservedAt.IsZero() &&
		s.LastKnownBackupAt.IsZero() &&
		s.StaleAnchorAt.IsZero() &&
		s.StaleLastAlertedAt.IsZero() &&
		s.StaleAlertCount == 0 &&
		!s.Paused
}

type slaEvalDeviceSnapshot struct {
	UDID                  string
	Name                  string
	LastBackup            time.Time
	AutoBackupEnabled     bool
	Held                  bool
	Removed               bool
	RemovalPending        bool
	ActiveBackupOrSealing bool
}

type staleAlertEvent struct {
	UDID            string
	DeviceName      string
	DaysSinceBackup int
	ThresholdDays   int
}

// slaAlertStore 是独立于 app.mu 的叶子锁存储，负责原子持久化 sla_alerts.json。
// 锁序铁律：调用方严禁在持有 app.mu 时调用 slaAlertStore 的任何写盘方法。
// 若启动加载 sla_alerts.json 失败（如损坏或更高 schema 版本），loadErr 非空，
// 后续写盘一律拒绝，避免用空表覆盖磁盘上已有的策略或较新版本数据。
type slaAlertStore struct {
	mu          sync.Mutex
	path        string
	devices     map[string]deviceSLAState
	loadErr     error
	writeAtomic func(string, []byte, os.FileMode) error
}

func newSLAAlertStore(path string) *slaAlertStore {
	return &slaAlertStore{
		path:        path,
		devices:     make(map[string]deviceSLAState),
		writeAtomic: persistence.WriteFileAtomic,
	}
}

func validateStaleAlertDays(days int) error {
	if days == 0 || (days >= minStaleAlertDays && days <= maxStaleAlertDays) {
		return nil
	}
	return i18n.NewError(i18n.StaleAlertDaysRange, map[string]any{"min": minStaleAlertDays, "max": maxStaleAlertDays})
}

func (s *slaAlertStore) Load() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		s.devices = make(map[string]deviceSLAState)
		s.loadErr = nil
		return nil
	}
	if err != nil {
		s.loadErr = err
		return err
	}
	var stored slaAlertsFile
	if err := decodeStrictJSON(data, &stored); err != nil {
		wrapped := fmt.Errorf("parse sla alerts state: %w", err)
		s.loadErr = wrapped
		return wrapped
	}
	if stored.SchemaVersion != slaAlertsSchemaVersion {
		wrapped := fmt.Errorf("unsupported sla alerts schema_version: %d", stored.SchemaVersion)
		s.loadErr = wrapped
		return wrapped
	}
	loaded := make(map[string]deviceSLAState, len(stored.Devices))
	for udid, st := range stored.Devices {
		if err := validateStaleAlertDays(st.StaleAlertDays); err != nil {
			wrapped := fmt.Errorf("sla alerts device %s: %w", udid, err)
			s.loadErr = wrapped
			return wrapped
		}
		if !st.isEmpty() {
			loaded[udid] = st
		}
	}
	s.devices = loaded
	s.loadErr = nil
	return nil
}

func (s *slaAlertStore) CheckWritable() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writableLocked()
}

func (s *slaAlertStore) writableLocked() error {
	if s.loadErr != nil {
		return fmt.Errorf("sla alerts store unavailable after load failure: %w", s.loadErr)
	}
	return nil
}

func (s *slaAlertStore) StaleAlertDays(udid string) int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.devices[udid].StaleAlertDays
}

func (s *slaAlertStore) AllStaleAlertDays() map[string]int {
	if s == nil {
		return map[string]int{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]int, len(s.devices))
	for udid, st := range s.devices {
		if st.StaleAlertDays > 0 {
			out[udid] = st.StaleAlertDays
		}
	}
	return out
}

func (s *slaAlertStore) SetStaleAlertDays(udid string, days int, now time.Time) error {
	return s.UpdatePolicyAndActiveState(udid, &days, nil, now)
}

// SyncActiveState 在自动备份开关或暂缓状态变更时同步记录暂停/恢复边界，
// 避免在两次 1 分钟定时评估之间开关或重启恢复时遗漏暂停状态导致立即误报。
func (s *slaAlertStore) SyncActiveState(udid string, active bool, now time.Time) error {
	return s.UpdatePolicyAndActiveState(udid, nil, &active, now)
}

// UpdatePolicyAndActiveState 在同一原子写盘中更新 stale_alert_days 与自动备份活跃/暂停状态。
func (s *slaAlertStore) UpdatePolicyAndActiveState(udid string, days *int, active *bool, now time.Time) error {
	if days != nil {
		if err := validateStaleAlertDays(*days); err != nil {
			return err
		}
	}
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writableLocked(); err != nil {
		return err
	}

	next := cloneSLAStateMap(s.devices)
	st, exists := next[udid]
	changed := false

	if days != nil {
		if *days == 0 {
			if exists {
				delete(next, udid)
				changed = true
			}
			exists = false
			st = deviceSLAState{}
		} else {
			if !exists || st.StaleAlertDays != *days {
				st.StaleAlertDays = *days
				changed = true
			}
			exists = true
		}
	}

	if active != nil && exists && st.StaleAlertDays > 0 {
		if !*active {
			if !st.Paused || !st.StaleLastAlertedAt.IsZero() || st.StaleAlertCount != 0 || !st.StaleAnchorAt.IsZero() {
				st.Paused = true
				st.StaleLastAlertedAt = time.Time{}
				st.StaleAlertCount = 0
				st.StaleAnchorAt = time.Time{}
				changed = true
			}
		} else if st.Paused {
			st.Paused = false
			st.FirstObservedAt = now
			st.StaleLastAlertedAt = time.Time{}
			st.StaleAlertCount = 0
			st.StaleAnchorAt = time.Time{}
			changed = true
		}
	}

	if !changed {
		return nil
	}
	if exists && st.StaleAlertDays > 0 {
		next[udid] = st
	}
	if err := s.persistLocked(next); err != nil {
		return err
	}
	s.devices = next
	return nil
}

// ResetStaleCooldown 在备份成功或启动封存单调补写 LastBackup 时记录可信的最近成功时间并重置冷却状态。
func (s *slaAlertStore) ResetStaleCooldown(udid string, backupAt time.Time) error {
	if s == nil || backupAt.IsZero() {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writableLocked(); err != nil {
		return err
	}

	st, exists := s.devices[udid]
	if !exists {
		return nil
	}
	changed := false
	if backupAt.After(st.LastKnownBackupAt) {
		st.LastKnownBackupAt = backupAt
		changed = true
	}
	if !st.StaleLastAlertedAt.IsZero() || st.StaleAlertCount != 0 || !st.StaleAnchorAt.Equal(st.LastKnownBackupAt) {
		if st.StaleAnchorAt.IsZero() || st.LastKnownBackupAt.After(st.StaleAnchorAt) || !st.StaleLastAlertedAt.IsZero() || st.StaleAlertCount != 0 {
			st.StaleAnchorAt = st.LastKnownBackupAt
			st.StaleLastAlertedAt = time.Time{}
			st.StaleAlertCount = 0
			changed = true
		}
	}
	if !st.FirstObservedAt.IsZero() && !st.LastKnownBackupAt.Before(st.FirstObservedAt) {
		st.FirstObservedAt = time.Time{}
		changed = true
	}
	if !changed {
		return nil
	}
	next := cloneSLAStateMap(s.devices)
	if st.isEmpty() {
		delete(next, udid)
	} else {
		next[udid] = st
	}
	if err := s.persistLocked(next); err != nil {
		return err
	}
	s.devices = next
	return nil
}

// Evaluate 基于调用方已释放 app.mu 后收集的设备快照执行超时未备份评估。
// canDeliver 表示当前是否存在已启用且匹配 backup_stale 规则的通知渠道；若为 false，
// 仅维护观测/暂停/最近成功时间状态，不消耗 24h 告警冷却期。
// 先原子持久化冷却与观测状态（At-Most-Once 崩溃语义），成功落盘后再返回待发送告警列表。
func (s *slaAlertStore) Evaluate(snapshots []slaEvalDeviceSnapshot, now time.Time, canDeliver bool) ([]staleAlertEvent, error) {
	if s == nil || len(snapshots) == 0 {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writableLocked(); err != nil {
		return nil, err
	}

	next := cloneSLAStateMap(s.devices)
	dirty := false
	var events []staleAlertEvent

	for _, snap := range snapshots {
		if snap.Removed || snap.RemovalPending {
			continue
		}
		st, exists := next[snap.UDID]
		if !exists || st.StaleAlertDays <= 0 {
			continue
		}

		// 单调合并最近成功时间：防止旧 backup_configs.json 快照倒退已记录的成功备份时间。
		effectiveLastBackup := snap.LastBackup
		if st.LastKnownBackupAt.After(effectiveLastBackup) {
			effectiveLastBackup = st.LastKnownBackupAt
		} else if snap.LastBackup.After(st.LastKnownBackupAt) {
			st.LastKnownBackupAt = snap.LastBackup
			next[snap.UDID] = st
			dirty = true
		}

		// 自动备份关闭或处于暂缓态：不触发误报，并标记暂停态以便恢复后重新开始计时。
		if !snap.AutoBackupEnabled || snap.Held {
			if !st.Paused || !st.StaleLastAlertedAt.IsZero() || st.StaleAlertCount != 0 || !st.StaleAnchorAt.IsZero() {
				st.Paused = true
				st.StaleLastAlertedAt = time.Time{}
				st.StaleAlertCount = 0
				st.StaleAnchorAt = time.Time{}
				next[snap.UDID] = st
				dirty = true
			}
			continue
		}

		// 从暂停/关闭态恢复到活跃态：以当前时刻作为重新计时的观测起点，避免恢复瞬间误报。
		if st.Paused {
			st.Paused = false
			st.FirstObservedAt = now
			st.StaleLastAlertedAt = time.Time{}
			st.StaleAlertCount = 0
			st.StaleAnchorAt = time.Time{}
			next[snap.UDID] = st
			dirty = true
		} else if effectiveLastBackup.IsZero() && st.FirstObservedAt.IsZero() {
			// 全新设备从未成功备份过：持久化首次观测时间作为宽限起点，避免新启用即误报。
			st.FirstObservedAt = now
			next[snap.UDID] = st
			dirty = true
		}

		// 正在执行备份或启动封存恢复中，暂缓本次告警判定，待完成后按最新 LastBackup 评估。
		if snap.ActiveBackupOrSealing {
			continue
		}

		// 判定锚点取最近成功备份与宽限/恢复起点的较晚值；展示天数优先使用实际最近成功备份时间。
		evalAnchor := effectiveLastBackup
		if evalAnchor.IsZero() || st.FirstObservedAt.After(evalAnchor) {
			evalAnchor = st.FirstObservedAt
		}
		if evalAnchor.IsZero() {
			continue
		}

		// 仅当判定锚点真正向前推进（如完成新备份或恢复后重新计时）时才清除旧锚点的冷却记录；
		// 调高阈值导致的暂时未超期不清除冷却，防止改大再改回绕过 24h 去重。
		if !st.StaleAnchorAt.IsZero() && evalAnchor.After(st.StaleAnchorAt) {
			st.StaleAnchorAt = time.Time{}
			st.StaleLastAlertedAt = time.Time{}
			st.StaleAlertCount = 0
			next[snap.UDID] = st
			dirty = true
		}

		elapsed := now.Sub(evalAnchor)
		threshold := time.Duration(st.StaleAlertDays) * 24 * time.Hour
		if elapsed < threshold {
			continue
		}

		// 同锚点 24h 冷却期内静默抑制。
		if st.StaleAnchorAt.Equal(evalAnchor) && !st.StaleLastAlertedAt.IsZero() && now.Before(st.StaleLastAlertedAt.Add(staleAlertCooldown)) {
			continue
		}

		// 当前无可用通知渠道时，不消耗 24h 冷却期，待开启通知后可立即送达。
		if !canDeliver {
			continue
		}

		reportedElapsed := elapsed
		if !effectiveLastBackup.IsZero() {
			if actual := now.Sub(effectiveLastBackup); actual > reportedElapsed {
				reportedElapsed = actual
			}
		}
		daysSince := int(reportedElapsed / (24 * time.Hour))
		if daysSince < st.StaleAlertDays {
			daysSince = st.StaleAlertDays
		}
		st.StaleAnchorAt = evalAnchor
		st.StaleLastAlertedAt = now
		st.StaleAlertCount++
		next[snap.UDID] = st
		dirty = true

		deviceName := snap.Name
		if deviceName == "" {
			deviceName = snap.UDID
		}
		events = append(events, staleAlertEvent{
			UDID:            snap.UDID,
			DeviceName:      deviceName,
			DaysSinceBackup: daysSince,
			ThresholdDays:   st.StaleAlertDays,
		})
	}

	if dirty {
		if err := s.persistLocked(next); err != nil {
			return nil, err
		}
		s.devices = next
	}
	return events, nil
}

func (s *slaAlertStore) persistLocked(devices map[string]deviceSLAState) error {
	if s.path == "" {
		return nil
	}
	payload := slaAlertsFile{
		SchemaVersion: slaAlertsSchemaVersion,
		Devices:       devices,
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	writer := s.writeAtomic
	if writer == nil {
		writer = persistence.WriteFileAtomic
	}
	return writer(s.path, data, 0o600)
}

func cloneSLAStateMap(src map[string]deviceSLAState) map[string]deviceSLAState {
	dst := make(map[string]deviceSLAState, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}
