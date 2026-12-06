package app

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// 取消（备份收尾持锁、来源瞬时不可解析）不该被当成「这个来源已经扫过」，
// 否则之后的普通请求会被去重挡回，文件列表永久空白。
func TestBackupIndexCancelledAttemptDoesNotBlockNextRequest(t *testing.T) {
	_, m, src := indexCoordinatorTestApp(t)
	m.cancelDelay = time.Hour // 本用例只验证显式请求路径

	var calls atomic.Int32
	started := make(chan struct{})
	m.read = func(ctx context.Context, s backupIndexSource) (backupIndexOverview, backupIndexProducer, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-ctx.Done()
			return backupIndexOverview{}, nil, ctx.Err()
		}
		return indexTestOverview(), indexTestRows(2), nil
	}
	m.request(src, false)
	<-started
	m.mu.Lock()
	job := m.jobs[src.UDID]
	m.mu.Unlock()
	if job == nil {
		t.Fatal("job missing")
	}
	job.cancel()
	waitIndexJob(t, m, src.UDID)

	if m.attempted[src.Key] != "" {
		t.Fatal("cancelled attempt stayed recorded as done")
	}
	if !m.request(src, false) {
		t.Fatal("cancelled attempt blocked the next request")
	}
	waitIndexJob(t, m, src.UDID)
	got, err := m.snapshot(src, nil)
	if err != nil || !got.FileList.Complete || calls.Load() != 2 {
		t.Fatalf("retry after cancel: complete=%v calls=%d err=%v", got.FileList.Complete, calls.Load(), err)
	}
}

// 取消后即使没人再请求接口，也应在短暂延迟后自动重试一次（次数有上限）。
func TestBackupIndexCancelledScanRetriesAutomatically(t *testing.T) {
	_, m, src := indexCoordinatorTestApp(t)
	m.cancelDelay = 20 * time.Millisecond

	var calls atomic.Int32
	started := make(chan struct{})
	again := make(chan struct{})
	m.read = func(ctx context.Context, s backupIndexSource) (backupIndexOverview, backupIndexProducer, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-ctx.Done()
			return backupIndexOverview{}, nil, ctx.Err()
		}
		close(again)
		return indexTestOverview(), indexTestRows(2), nil
	}
	m.request(src, false)
	<-started
	m.mu.Lock()
	job := m.jobs[src.UDID]
	m.mu.Unlock()
	if job == nil {
		t.Fatal("job missing")
	}
	job.cancel()
	select {
	case <-again:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled scan was not retried")
	}
	waitIndexJob(t, m, src.UDID)
	got, err := m.snapshot(src, nil)
	if err != nil || !got.FileList.Complete || calls.Load() != 2 {
		t.Fatalf("automatic retry: complete=%v calls=%d err=%v", got.FileList.Complete, calls.Load(), err)
	}
}

// 被写入租约取代的取消由备份收尾路径重排，不应再消耗自动重试次数。
func TestBackupIndexSupersededCancelDoesNotRetry(t *testing.T) {
	app, m, src := indexCoordinatorTestApp(t)
	m.cancelDelay = 20 * time.Millisecond

	var calls atomic.Int32
	started := make(chan struct{})
	m.read = func(ctx context.Context, s backupIndexSource) (backupIndexOverview, backupIndexProducer, error) {
		calls.Add(1)
		close(started)
		<-ctx.Done()
		return backupIndexOverview{}, nil, ctx.Err()
	}
	m.request(src, false)
	<-started
	app.mu.Lock()
	app.backupInProgress[src.UDID] = true
	app.mu.Unlock()
	lease := app.beginBackupIndexWrite(src.UDID, app.paths.BackupsRoot, true)
	if lease == nil {
		t.Fatal("missing writer lease")
	}
	waitIndexJob(t, m, src.UDID)
	time.Sleep(100 * time.Millisecond)
	if calls.Load() != 1 {
		t.Fatalf("superseded cancel retried %d times", calls.Load())
	}
	app.mu.Lock()
	delete(app.backupInProgress, src.UDID)
	app.mu.Unlock()
	app.finishBackupIndexWrite(src.UDID, false, false)
}
