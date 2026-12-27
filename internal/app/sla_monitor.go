package app

import (
	"fmt"
	"log"
	"sort"
	"time"
)

func (app *application) loadSLAAlerts() error {
	if app.slaStore == nil {
		return nil
	}
	return app.slaStore.Load()
}

func (app *application) resetBackupStaleCooldown(udid string, completedAt time.Time) {
	if app.slaStore == nil || completedAt.IsZero() {
		return
	}
	if err := app.slaStore.ResetStaleCooldown(udid, completedAt); err != nil {
		app.addWarnLog(udid, fmt.Sprintf("event=sla.state_reset_failed error=%v", err))
	}
}

func (app *application) evaluateBackupStaleAlertsThrottled(now time.Time) {
	interval := app.slaEvalInterval
	if interval <= 0 {
		interval = staleAlertEvalInterval
	}
	app.slaEvalMu.Lock()
	if !app.slaLastEval.IsZero() && now.Sub(app.slaLastEval) < interval {
		app.slaEvalMu.Unlock()
		return
	}
	app.slaLastEval = now
	app.slaEvalMu.Unlock()

	app.evaluateBackupStaleAlerts(now)
}

// evaluateBackupStaleAlerts 独立于在线设备过滤执行超时未备份告警检查：
// 1. 短持 app.mu.RLock 收集设备快照并立即释放；
// 2. 在 slaStore.mu 内评估状态并先原子落盘 sla_alerts.json；
// 3. 在无任何锁状态下投递 backup_stale 通知。
func (app *application) evaluateBackupStaleAlerts(now time.Time) {
	if app.slaStore == nil {
		return
	}
	snapshots := app.collectSLAEvalSnapshots()
	if len(snapshots) == 0 {
		return
	}
	manager := app.notificationManagerSnapshot()
	canDeliver := manager != nil && manager.HasDeliveryTargets(notificationBackupStale)
	events, err := app.slaStore.Evaluate(snapshots, now, canDeliver)
	if err != nil {
		log.Printf("event=sla.evaluate_failed error=%v", err)
		return
	}
	if len(events) == 0 {
		return
	}
	for _, ev := range events {
		app.addWarnLog(ev.UDID, fmt.Sprintf("event=sla.backup_stale_alerted days=%d threshold_days=%d", ev.DaysSinceBackup, ev.ThresholdDays))
		if manager != nil {
			manager.SendBackupStale(ev.DeviceName, ev.UDID, ev.DaysSinceBackup, ev.ThresholdDays)
		}
	}
}

func (app *application) collectSLAEvalSnapshots() []slaEvalDeviceSnapshot {
	app.mu.RLock()
	defer app.mu.RUnlock()

	snapshots := make([]slaEvalDeviceSnapshot, 0, len(app.configs))
	for udid, cfg := range app.configs {
		if cfg == nil {
			continue
		}
		name := cfg.Name
		lastBackup := cfg.LastBackup
		if dev := app.devices[udid]; dev != nil {
			if known := dev.knownName(); known != "" {
				name = known
			} else if name == "" && dev.Name != "" {
				name = dev.Name
			}
			if dev.LastBackup.After(lastBackup) {
				lastBackup = dev.LastBackup
			}
		}
		snapshots = append(snapshots, slaEvalDeviceSnapshot{
			UDID:                  udid,
			Name:                  name,
			LastBackup:            lastBackup,
			AutoBackupEnabled:     cfg.AutoBackupEnabled,
			Held:                  app.backupHoldUnsafe(udid).Held,
			Removed:               cfg.RemovedAt != nil,
			RemovalPending:        app.deviceRemovalPending[udid],
			ActiveBackupOrSealing: app.backupInProgress[udid] || app.sealingInProgress[udid],
		})
	}
	sort.Slice(snapshots, func(i, j int) bool {
		return snapshots[i].UDID < snapshots[j].UDID
	})
	return snapshots
}
