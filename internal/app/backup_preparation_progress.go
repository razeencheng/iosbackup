package app

import (
	"iosbackup/internal/backupstore"
	"math"
	"time"
)

// 本地阶段独立计量，不写手机工具的百分比或 watchdog 活动时钟。
type backupLocalProgress struct {
	Phase        string    `json:"phase"`
	Mode         string    `json:"mode,omitempty"`
	Source       string    `json:"source,omitempty"`
	Bytes        int64     `json:"bytes"`
	Files        int64     `json:"files"`
	ScannedFiles int64     `json:"scanned_files"`
	TotalBytes   int64     `json:"total_bytes"`
	TotalFiles   int64     `json:"total_files"`
	TotalsKnown  bool      `json:"totals_known"`
	ETASeconds   *int      `json:"eta_seconds,omitempty"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type copyETATracker struct {
	startedAt time.Time
	lastAt    time.Time
	lastBytes int64
	emaRate   float64
}

func (t *copyETATracker) estimate(at time.Time, r backupstore.CopyReport) *int {
	if r.Phase != "copying" || !r.TotalsKnown || r.TotalBytes <= 0 || r.Bytes <= 0 {
		return nil
	}
	if r.Bytes >= r.TotalBytes {
		zero := 0
		return &zero
	}
	if t.startedAt.IsZero() {
		t.startedAt = at
		t.lastAt = at
		t.lastBytes = r.Bytes
		return nil
	}
	if dt := at.Sub(t.lastAt).Seconds(); dt >= 0.5 && r.Bytes > t.lastBytes {
		inst := float64(r.Bytes-t.lastBytes) / dt
		if t.emaRate <= 0 {
			t.emaRate = inst
		} else {
			t.emaRate = 0.25*inst + 0.75*t.emaRate
		}
		t.lastAt = at
		t.lastBytes = r.Bytes
	}
	if !t.lastAt.IsZero() && at.Sub(t.lastAt) > 15*time.Second {
		return nil
	}
	if at.Sub(t.startedAt) < 3*time.Second {
		return nil
	}
	rate := t.emaRate
	if rate <= 0 {
		if elapsed := at.Sub(t.startedAt).Seconds(); elapsed > 0 {
			rate = float64(r.Bytes) / elapsed
		}
	}
	if rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
		return nil
	}
	const maxETASeconds = 7 * 24 * 3600
	est := float64(r.TotalBytes-r.Bytes)/rate + 0.5
	if math.IsNaN(est) || math.IsInf(est, 0) || est > maxETASeconds {
		return nil
	}
	remaining := int(est)
	if remaining < 1 {
		remaining = 1
	}
	return &remaining
}

func (app *application) historyCopyOptions(job *backupJob) backupstore.CopyOptions {
	app.reportHistoryPreparationWithMeta(job, backupstore.CopyReport{Phase: "waiting"}, "cold", nil)
	tracker := &copyETATracker{}
	return backupstore.CopyOptions{
		PreferClone: true,
		Progress: func(report backupstore.CopyReport) {
			at := app.nowTime()
			app.reportHistoryPreparationWithMeta(job, report, "cold", tracker.estimate(at, report))
		},
	}
}

func (app *application) reportHistoryPreparation(job *backupJob, r backupstore.CopyReport) {
	app.reportHistoryPreparationWithMeta(job, r, "", nil)
}

func (app *application) reportHistoryPreparationWithMeta(job *backupJob, r backupstore.CopyReport, source string, etaSeconds *int) {
	at := app.nowTime()
	local := &backupLocalProgress{
		Phase: r.Phase, Mode: r.Mode, Source: source,
		Bytes: r.Bytes, Files: r.Files, ScannedFiles: r.ScannedFiles,
		TotalBytes: r.TotalBytes, TotalFiles: r.TotalFiles, TotalsKnown: r.TotalsKnown,
		ETASeconds: etaSeconds, UpdatedAt: at,
	}
	if job.historyPolicyOnly {
		service := app.historyService()
		service.mu.Lock()
		if run := service.policies[job.udid]; run != nil && run.ID == job.id && run.State == "running" {
			run.Progress = local
		}
		service.mu.Unlock()
	} else {
		app.mu.Lock()
		if app.backupJobs[job.udid] != job || job.finished {
			app.mu.Unlock()
			return
		}
		p := app.backupProgress[job.udid]
		p.State, p.Phase, p.Local, p.UpdatedAt = backupProgressPreparing, "local_"+r.Phase, local, at
		app.backupProgress[job.udid] = p
		app.mu.Unlock()
		update := backupProgressUpdate{Phase: "local_" + r.Phase}
		if r.Phase == "copying" {
			bytes := r.Bytes
			update.CurrentBytes = &bytes
		}
		if r.Bytes > 0 || r.ScannedFiles > 0 {
			update.LastActivityAt = at
		}
		app.recordBackupActivity(job.id, update)
	}
	app.broadcastStatus()
}

func (app *application) connectBackupProgress(job *backupJob) {
	at := app.nowTime()
	app.mu.Lock()
	if app.backupJobs[job.udid] == job && !job.finished {
		var completedLocal *backupLocalProgress
		if prev := app.backupProgress[job.udid].Local; prev != nil && (prev.Phase == "copying" || prev.Phase == "verifying" || prev.Phase == "completed") {
			cp := *prev
			cp.Phase = "completed"
			cp.ETASeconds = nil
			cp.UpdatedAt = at
			completedLocal = &cp
		}
		app.backupProgress[job.udid] = backupProgress{
			Local:          completedLocal,
			State:          backupProgressPreparing,
			Phase:          "preparing",
			UpdatedAt:      at,
			LastActivityAt: at,
		}
	}
	app.mu.Unlock()
	app.recordBackupActivity(job.id, backupProgressUpdate{Phase: "preparing", LastActivityAt: at})
	app.broadcastStatus()
}
