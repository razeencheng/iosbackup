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
	StaleAnchorAt      time.Time `json:"stale_anchor_at,omitempty"`
	StaleLastAlertedAt time.Time `json:"stale_last_alerted_at,omitempty"`
	StaleAlertCount    int       `json:"stale_alert_count,omitempty"`
	Paused             bool      `json:"paused,omitempty"`
}

func (s deviceSLAState) isEmpty() bool {
	return s.StaleAlertDays == 0 &&
		s.FirstObservedAt.IsZero() &&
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
type slaAlertStore struct {
	mu          sync.Mutex
	path        string
	devices     map[string]deviceSLAState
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
		return nil
	}
	if err != nil {
		return err
	}
	var stored slaAlertsFile
	if err := decodeStrictJSON(data, &stored); err != nil {
		return fmt.Errorf("parse sla alerts state: %w", err)
	}
	if stored.SchemaVersion != slaAlertsSchemaVersion {
		return fmt.Errorf("unsupported sla alerts schema_version: %d", stored.SchemaVersion)
	}
	loaded := make(map[string]deviceSLAState, len(stored.Devices))
	for udid, st := range stored.Devices {
		if err := validateStaleAlertDays(st.StaleAlertDays); err != nil {
			return fmt.Errorf("sla alerts device %s: %w", udid, err)
		}
		if !st.isEmpty() {
			loaded[udid] = st
		}
	}
	s.devices = loaded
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
	if err := validateStaleAlertDays(days); err != nil {
		return err
	}
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	next := cloneSLAStateMap(s.devices)
	st := next[udid]
	st.StaleAlertDays = days
	if days == 0 {
		delete(next, udid)
	} else {
		// 调整或新启用阈值时，若从未记录观测时间则保留交由评估逻辑按 LastBackup / Paused 精确初始化。
		// 若此前已存在冷却计数且用户收紧阈值，保留同锚点冷却防瞬间重报风暴。
		next[udid] = st
	}
	if err := s.persistLocked(next); err != nil {
		return err
	}
	s.devices = next
	return nil
}

// ResetStaleCooldown 在备份成功或启动封存单调补写 LastBackup 时重置同设备告警冷却状态。
func (s *slaAlertStore) ResetStaleCooldown(udid string, backupAt time.Time) error {
	if s == nil || backupAt.IsZero() {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	st, exists := s.devices[udid]
	if !exists {
		return nil
	}
	changed := false
	if !st.StaleLastAlertedAt.IsZero() || st.StaleAlertCount != 0 || !st.StaleAnchorAt.Equal(backupAt) {
		if st.StaleAnchorAt.IsZero() || backupAt.After(st.StaleAnchorAt) || !st.StaleLastAlertedAt.IsZero() || st.StaleAlertCount != 0 {
			st.StaleAnchorAt = backupAt
			st.StaleLastAlertedAt = time.Time{}
			st.StaleAlertCount = 0
			changed = true
		}
	}
	if !st.FirstObservedAt.IsZero() && !backupAt.Before(st.FirstObservedAt) {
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
// 先原子持久化冷却与观测状态（At-Most-Once 崩溃语义），成功落盘后再返回待发送告警列表。
func (s *slaAlertStore) Evaluate(snapshots []slaEvalDeviceSnapshot, now time.Time) ([]staleAlertEvent, error) {
	if s == nil || len(snapshots) == 0 {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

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
		} else if snap.LastBackup.IsZero() && st.FirstObservedAt.IsZero() {
			// 全新设备从未成功备份过：持久化首次观测时间作为宽限起点，避免新启用即误报。
			st.FirstObservedAt = now
			next[snap.UDID] = st
			dirty = true
		}

		// 正在执行备份或启动封存恢复中，暂缓本次告警判定，待完成后按最新 LastBackup 评估。
		if snap.ActiveBackupOrSealing {
			continue
		}

		anchor := snap.LastBackup
		if anchor.IsZero() || st.FirstObservedAt.After(anchor) {
			anchor = st.FirstObservedAt
		}
		if anchor.IsZero() {
			continue
		}

		// 若上次备份时间或恢复起点已推进，自动清除旧锚点对应的冷却状态。
		if !st.StaleAnchorAt.IsZero() && anchor.After(st.StaleAnchorAt) {
			st.StaleAnchorAt = time.Time{}
			st.StaleLastAlertedAt = time.Time{}
			st.StaleAlertCount = 0
			next[snap.UDID] = st
			dirty = true
		}

		elapsed := now.Sub(anchor)
		threshold := time.Duration(st.StaleAlertDays) * 24 * time.Hour
		if elapsed < threshold {
			if !st.StaleLastAlertedAt.IsZero() || st.StaleAlertCount != 0 {
				st.StaleLastAlertedAt = time.Time{}
				st.StaleAlertCount = 0
				next[snap.UDID] = st
				dirty = true
			}
			continue
		}

		// 同锚点 24h 冷却期内静默抑制。
		if st.StaleAnchorAt.Equal(anchor) && !st.StaleLastAlertedAt.IsZero() && now.Before(st.StaleLastAlertedAt.Add(staleAlertCooldown)) {
			continue
		}

		daysSince := int(elapsed / (24 * time.Hour))
		if daysSince < st.StaleAlertDays {
			daysSince = st.StaleAlertDays
		}
		st.StaleAnchorAt = anchor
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
