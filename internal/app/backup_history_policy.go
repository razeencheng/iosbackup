package app

import (
	"context"
	"iosbackup/internal/backupstore"
	"path/filepath"
	"slices"
)

// This is the backend contract for the T11 policy API. The browser never supplies
// filesystem paths or a deletion list; it confirms a server-computed preview.
type historyPolicyPreview struct {
	Previous     backupstore.Policy                   `json:"previous"`
	EpochID      string                               `json:"epoch_id"`
	Root         string                               `json:"-"`
	GenerationID string                               `json:"generation_id"`
	Policy       backupstore.Policy                   `json:"policy"`
	Stores       map[string]backupstore.RetentionPlan `json:"stores"`
}

func (app *application) previewHistoryPolicy(ctx context.Context, udid string, policy backupstore.Policy) (historyPolicyPreview, error) {
	normalized, err := policy.Normalize()
	if err != nil {
		return historyPolicyPreview{}, err
	}
	if err := app.checkDeviceSealingAdmission(ctx, udid, false, !normalized.Enabled); err != nil {
		return historyPolicyPreview{}, err
	}
	return app.computeHistoryPolicyPreview(ctx, udid, normalized)
}

func (app *application) computeHistoryPolicyPreview(ctx context.Context, udid string, policy backupstore.Policy) (historyPolicyPreview, error) {
	policy, err := policy.Normalize()
	if err != nil {
		return historyPolicyPreview{}, err
	}
	app.mu.RLock()
	m := app.backupStorage
	cfg := cloneBackupConfig(app.configs[udid])
	blocked := app.deviceRemovalBlockedUnsafe(udid)
	app.mu.RUnlock()
	if blocked != nil {
		return historyPolicyPreview{}, blocked
	}
	if cfg == nil {
		return historyPolicyPreview{}, errDeviceNotFound
	}
	if m == nil {
		return historyPolicyPreview{}, backupstore.ErrUncertain
	}
	st, err := m.deviceState(udid)
	if err != nil {
		return historyPolicyPreview{}, err
	}
	if cfg.HistoryPolicyPending && cfg.History != policy && (st.EpochID != "" || policy.Enabled) {
		return historyPolicyPreview{}, errDeviceBusy
	}
	previous, _ := cfg.History.Normalize()
	preview := historyPolicyPreview{Previous: previous, EpochID: st.EpochID, Root: cfg.BackupDirectory, Policy: policy, Stores: map[string]backupstore.RetentionPlan{}}
	if st.EpochID == "" {
		if policy.Enabled {
			stores, err := m.deviceStores(udid)
			if err != nil {
				return preview, err
			}
			for _, s := range stores {
				if err = ctx.Err(); err != nil {
					return preview, err
				}
				if _, err = s.ReadSnapshot(); err != nil {
					return preview, err
				}
			}
		}
		return preview, nil
	}
	generations, err := app.generationRegistry().load(udid)
	if err != nil {
		return preview, err
	}
	preview.GenerationID = generations.Current
	stores, err := m.deviceStores(udid)
	if err != nil {
		return preview, err
	}
	for _, s := range stores {
		if err = ctx.Err(); err != nil {
			return preview, err
		}
		// Disabling preserves every point; re-enabling leaves old manual points alone.
		effective := policy
		effective.Enabled = policy.Enabled && st.Phase == "active"
		plan, err := s.PlanGC(backupstore.RetentionRequest{Policy: effective, EpochID: st.EpochID, GenerationID: generations.Current, Now: app.nowTime()})
		if err != nil {
			return preview, err
		}
		c, err := s.Snapshot()
		if err != nil {
			return preview, err
		}
		if c.Revision != plan.Revision {
			return preview, backupstore.ErrConflict
		}
		preview.Stores[c.StoreID] = plan
	}
	return preview, nil
}
func sameHistoryPreview(a, b historyPolicyPreview) bool {
	if a.Previous != b.Previous || a.EpochID != b.EpochID || a.GenerationID != b.GenerationID || a.Policy != b.Policy || len(a.Stores) != len(b.Stores) {
		return false
	}
	for id, p := range a.Stores {
		q, ok := b.Stores[id]
		if !ok || p.Revision != q.Revision || !slices.Equal(p.Delete, q.Delete) {
			return false
		}
	}
	return true
}

type historyPolicyWork struct {
	job     *backupJob
	root    string
	release func()
}

// 先预占设备并在配置锁外完成待处理扫描与预览，再持配置锁复核并持久化目标策略；配置锁不跨越 Store 操作与复制。
func (app *application) prepareHistoryPolicyChange(ctx context.Context, udid string, policy backupstore.Policy, confirmed *historyPolicyPreview) (_ *historyPolicyWork, retErr error) {
	policy, err := policy.Normalize()
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	app.mu.Lock()
	if err = app.deviceRemovalBlockedUnsafe(udid); err != nil {
		app.mu.Unlock()
		return nil, err
	}
	cfg := cloneBackupConfig(app.configs[udid])
	if cfg == nil {
		app.mu.Unlock()
		return nil, errDeviceNotFound
	}
	if cfg.HistoryPolicyPending && cfg.History != policy && policy.Enabled {
		app.mu.Unlock()
		return nil, errDeviceBusy
	}
	if app.backupInProgress[udid] || app.sealingInProgress[udid] || app.checkInProgress[udid] {
		app.mu.Unlock()
		return nil, errDeviceBusy
	}
	app.backupInProgress[udid] = true
	app.mu.Unlock()

	indexWriteAcquired := false
	release := func() {
		if !indexWriteAcquired {
			app.mu.Lock()
			delete(app.backupInProgress, udid)
			app.mu.Unlock()
			app.broadcastStatus()
			app.warmController().wakeIfPending()
			return
		}
		manager := app.lockBackupIndexFinish()
		app.mu.Lock()
		delete(app.backupInProgress, udid)
		app.mu.Unlock()
		var lease *backupIndexWrite
		if manager != nil {
			lease = manager.releaseWriteUnsafe(udid)
			manager.mu.Unlock()
		}
		app.afterBackupIndexWrite(manager, lease, false)
		app.broadcastStatus()
		app.warmController().wakeIfPending()
	}
	defer func() {
		if retErr != nil {
			release()
		}
	}()

	// 锁外完成待提交副本扫描与在线恢复，避免在 configPersistMu 内等待 Store.opMu。
	releaseWarm, err := app.warmController().blockAndPreempt(ctx, udid)
	if err != nil {
		return nil, err
	}
	defer releaseWarm()
	if err = app.checkDeviceSealingAdmission(ctx, udid, true, !policy.Enabled); err != nil {
		return nil, err
	}

	var preview historyPolicyPreview
	hasPreview := false
	// 仅重试已持久化且未改变的目标可跳过预览；尚未建立纪元时允许直接切换为关闭以退出卡死。
	if !cfg.HistoryPolicyPending || cfg.History != policy {
		if cfg.HistoryPolicyPending {
			if app.backupStorage == nil {
				return nil, backupstore.ErrUncertain
			}
			st, err := app.backupStorage.deviceState(udid)
			if err != nil {
				return nil, err
			}
			if st.EpochID != "" {
				return nil, errDeviceBusy
			}
		}
		preview, err = app.computeHistoryPolicyPreview(ctx, udid, policy)
		if err != nil {
			return nil, err
		}
		hasPreview = true
		if confirmed != nil && (!sameHistoryPreview(preview, *confirmed) || preview.Root != confirmed.Root) {
			return nil, backupstore.ErrConflict
		}
		st, err := app.backupStorage.deviceState(udid)
		if err != nil {
			return nil, err
		}
		if policy.Enabled && st.Phase == "active" && policy.Count < st.Count && confirmed == nil {
			return nil, backupstore.ErrConflict
		}
	}

	app.configPersistMu.Lock()
	app.mu.RLock()
	if err = app.deviceRemovalBlockedUnsafe(udid); err != nil {
		app.mu.RUnlock()
		app.configPersistMu.Unlock()
		return nil, err
	}
	latestCfg := cloneBackupConfig(app.configs[udid])
	app.mu.RUnlock()
	if latestCfg == nil {
		app.configPersistMu.Unlock()
		return nil, errDeviceNotFound
	}
	if latestCfg.HistoryPolicyPending && latestCfg.History != policy && policy.Enabled {
		app.configPersistMu.Unlock()
		return nil, errDeviceBusy
	}
	if hasPreview {
		if latestCfg.BackupDirectory != preview.Root || latestCfg.History != cfg.History || latestCfg.HistoryPolicyPending != cfg.HistoryPolicyPending {
			app.configPersistMu.Unlock()
			return nil, backupstore.ErrConflict
		}
	} else if !latestCfg.HistoryPolicyPending || latestCfg.History != policy {
		app.configPersistMu.Unlock()
		return nil, backupstore.ErrConflict
	}
	if !latestCfg.HistoryPolicyPending || latestCfg.History != policy {
		if latestCfg.HistoryPolicyPending {
			if app.backupStorage == nil {
				app.configPersistMu.Unlock()
				return nil, backupstore.ErrUncertain
			}
			st, err := app.backupStorage.deviceState(udid)
			if err != nil {
				app.configPersistMu.Unlock()
				return nil, err
			}
			if st.EpochID != "" {
				app.configPersistMu.Unlock()
				return nil, errDeviceBusy
			}
		}
		if app.backupStorage != nil {
			st, err := app.backupStorage.deviceState(udid)
			if err != nil {
				app.configPersistMu.Unlock()
				return nil, err
			}
			if policy.Enabled && st.Phase == "active" && policy.Count < st.Count && confirmed == nil {
				app.configPersistMu.Unlock()
				return nil, backupstore.ErrConflict
			}
		}
	}
	root := latestCfg.BackupDirectory
	if root == "" {
		root = app.paths.BackupsRoot
	}
	root, err = filepath.Abs(root)
	if err != nil {
		app.configPersistMu.Unlock()
		return nil, err
	}
	latestCfg.History = policy
	latestCfg.HistoryPolicyPending = true
	if err = app.configStore.Put(*latestCfg); err != nil {
		app.configPersistMu.Unlock()
		return nil, err
	}
	app.mu.Lock()
	app.overlayBackupHoldUnsafe(latestCfg)
	app.configs[udid] = latestCfg
	jobConfig := cloneBackupConfig(latestCfg)
	app.mu.Unlock()
	app.configPersistMu.Unlock()

	app.beginBackupIndexWrite(udid, root, true)
	indexWriteAcquired = true
	job := &backupJob{udid: udid, id: newBackupSessionID(), config: jobConfig, ctx: ctx, request: backupRequest{Mode: "auto"}, historyPolicyOnly: true}
	return &historyPolicyWork{job: job, root: root, release: release}, nil
}

func (app *application) completeHistoryPolicy(job *backupJob) error {
	app.configPersistMu.Lock()
	defer app.configPersistMu.Unlock()
	app.mu.RLock()
	cfg := cloneBackupConfig(app.configs[job.udid])
	app.mu.RUnlock()
	if cfg == nil || cfg.History != job.config.History {
		return backupstore.ErrConflict
	}
	if !cfg.HistoryPolicyPending {
		return nil
	}
	cfg.HistoryPolicyPending = false
	if err := app.configStore.Put(*cfg); err != nil {
		return err
	}
	app.mu.Lock()
	app.overlayBackupHoldUnsafe(cfg)
	app.configs[job.udid] = cfg
	app.mu.Unlock()
	return nil
}

func (app *application) runHistoryPolicy(work *historyPolicyWork) error {
	if _, err := app.prepareBackupHistory(work.job, work.root); err != nil {
		work.release()
		return err
	}
	err := app.completeHistoryPolicy(work.job)
	work.release()
	if err == nil && work.job.config != nil && work.job.config.History.Enabled {
		app.warmController().schedule(work.job.udid)
	}
	return err
}

func (app *application) applyHistoryPolicy(ctx context.Context, udid string, policy backupstore.Policy, confirmed *historyPolicyPreview) error {
	work, err := app.prepareHistoryPolicyChange(ctx, udid, policy, confirmed)
	if err != nil {
		return err
	}
	return app.runHistoryPolicy(work)
}
