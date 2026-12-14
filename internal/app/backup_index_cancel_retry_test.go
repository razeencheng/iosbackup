package app

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncLogBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func captureTestLogs(t *testing.T) *syncLogBuffer {
	t.Helper()
	prevLevel, prevWriter := currentLogLevel, log.Writer()
	buf := &syncLogBuffer{}
	currentLogLevel = logLevelInfo
	log.SetOutput(buf)
	t.Cleanup(func() {
		log.SetOutput(prevWriter)
		currentLogLevel = prevLevel
	})
	return buf
}

type controlledRetryTimer struct {
	fire    chan time.Time
	stopped chan struct{}
	once    sync.Once
}

func newControlledRetryTimer() *controlledRetryTimer {
	return &controlledRetryTimer{
		fire:    make(chan time.Time, 1),
		stopped: make(chan struct{}),
	}
}

func (c *controlledRetryTimer) trigger() {
	select {
	case c.fire <- time.Now():
	default:
	}
}

func (c *controlledRetryTimer) stop() {
	c.once.Do(func() { close(c.stopped) })
}

func installControlledRetries(m *backupIndexCoordinator) (<-chan *controlledRetryTimer, *atomic.Int32) {
	created := make(chan *controlledRetryTimer, 8)
	var count atomic.Int32
	m.retryAfter = func(time.Duration) (<-chan time.Time, func()) {
		c := newControlledRetryTimer()
		count.Add(1)
		created <- c
		return c.fire, c.stop
	}
	return created, &count
}

func waitControlledTimer(t *testing.T, ch <-chan *controlledRetryTimer) *controlledRetryTimer {
	t.Helper()
	select {
	case c := <-ch:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("expected cancel retry timer to be scheduled")
		return nil
	}
}

func waitNoIndexJob(t *testing.T, m *backupIndexCoordinator, udid string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		m.mu.Lock()
		j := m.jobs[udid]
		m.mu.Unlock()
		if j == nil {
			return
		}
		select {
		case <-j.done:
		case <-time.After(time.Until(deadline)):
			t.Fatal("index worker did not finish")
		}
		if time.Now().After(deadline) {
			t.Fatal("index worker kept restarting")
		}
	}
}

// 取消不该被当成「这个来源已经扫过」，否则之后的普通请求会被去重挡回，文件列表永久空白；
// 同时当显式请求接手后，挂起的延迟重试定时器必须被取消，不能在到期后触发多余重扫。
func TestBackupIndexCancelledAttemptDoesNotBlockNextRequest(t *testing.T) {
	_, m, src := indexCoordinatorTestApp(t)
	timers, scheduled := installControlledRetries(m)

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
	timer := waitControlledTimer(t, timers)

	m.mu.Lock()
	attempted := m.attempted[src.Key]
	m.mu.Unlock()
	if attempted != "" {
		t.Fatal("cancelled attempt stayed recorded as done")
	}
	if !m.request(src, false) {
		t.Fatal("cancelled attempt blocked the next request")
	}
	waitIndexJob(t, m, src.UDID)
	select {
	case <-timer.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("explicit request did not cancel pending retry timer")
	}
	// 即使旧定时器通道随后触发，也不应引发第三次多余扫描。
	timer.trigger()
	got, err := m.snapshot(src, nil)
	if err != nil || !got.FileList.Complete || calls.Load() != 2 || scheduled.Load() != 1 {
		t.Fatalf("retry after cancel: complete=%v calls=%d scheduled=%d err=%v", got.FileList.Complete, calls.Load(), scheduled.Load(), err)
	}
}

// 取消后即使没人再请求接口，也应在短暂延迟后自动重试一次（覆盖真实 time.NewTimer 路径）。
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

// 被写入租约取代的取消不应调度自动重试也不应消耗配额；
// 若该写入以非成功状态结束（或为只读本地操作），未完成的尝试标记必须已清空，
// 让随后的普通 GET 请求能恢复扫描并发布完整列表。
func TestBackupIndexSupersededCancelDoesNotRetry(t *testing.T) {
	app, m, src := indexCoordinatorTestApp(t)
	_, scheduled := installControlledRetries(m)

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
	app.mu.Lock()
	app.backupInProgress[src.UDID] = true
	app.mu.Unlock()
	lease := app.beginBackupIndexWrite(src.UDID, app.paths.BackupsRoot, true)
	if lease == nil {
		t.Fatal("missing writer lease")
	}
	waitIndexJob(t, m, src.UDID)

	m.mu.Lock()
	pending := m.pendingRetries[src.UDID]
	budgetUsed := m.cancelRetries[src.Key].used
	attempted := m.attempted[src.Key]
	m.mu.Unlock()
	if scheduled.Load() != 0 || pending != nil || budgetUsed != 0 {
		t.Fatalf("superseded cancel scheduled retry: scheduled=%d pending=%v budgetUsed=%d", scheduled.Load(), pending != nil, budgetUsed)
	}
	if attempted != "" {
		t.Fatal("superseded cancel left stale attempted marker")
	}

	app.mu.Lock()
	delete(app.backupInProgress, src.UDID)
	app.mu.Unlock()
	app.finishBackupIndexWrite(src.UDID, false, false)

	// 写入未成功且未改指纹时，普通 GET 请求必须能够重新触发扫描并发布列表。
	if !m.request(src, false) {
		t.Fatal("failed write left source permanently deduplicated")
	}
	waitIndexJob(t, m, src.UDID)
	got, err := m.snapshot(src, nil)
	if err != nil || !got.FileList.Complete || calls.Load() != 2 {
		t.Fatalf("ordinary request after failed write: complete=%v calls=%d err=%v", got.FileList.Complete, calls.Load(), err)
	}
}

// 连续取消最多自动重试 backupIndexCancelRetryLimit 次，达到上限后日志如实记录 retry=false；
// 进入新备份世代（epoch 递增）后重试配额应重新生效。
func TestBackupIndexCancelRetryLimitLogsAndResetsOnNewEpoch(t *testing.T) {
	app, m, src := indexCoordinatorTestApp(t)
	logs := captureTestLogs(t)
	timers, scheduled := installControlledRetries(m)

	var calls atomic.Int32
	started := make(chan int32, 8)
	m.read = func(ctx context.Context, s backupIndexSource) (backupIndexOverview, backupIndexProducer, error) {
		n := calls.Add(1)
		started <- n
		if n <= 4 {
			<-ctx.Done()
			return backupIndexOverview{}, nil, ctx.Err()
		}
		return indexTestOverview(), indexTestRows(3), nil
	}

	cancelRunning := func(wantCall int32) {
		t.Helper()
		select {
		case got := <-started:
			if got != wantCall {
				t.Fatalf("got call %d, want %d", got, wantCall)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("call %d did not start", wantCall)
		}
		m.mu.Lock()
		job := m.jobs[src.UDID]
		m.mu.Unlock()
		if job == nil {
			t.Fatalf("job missing on call %d", wantCall)
		}
		job.cancel()
		waitIndexJob(t, m, src.UDID)
	}

	// 首次 + 2 次自动重试 = 共 3 次；前两次取消日志应为 retry=true，第 3 次应为 retry=false。
	m.request(src, false)
	logs.Reset()
	cancelRunning(1)
	timer1 := waitControlledTimer(t, timers)
	if !strings.Contains(logs.String(), "event=backup_index.cancelled reason=api.backup_index_cancelled retry=true") {
		t.Fatalf("first cancel log missing retry=true: %s", logs.String())
	}

	logs.Reset()
	timer1.trigger()
	cancelRunning(2)
	timer2 := waitControlledTimer(t, timers)
	if !strings.Contains(logs.String(), "event=backup_index.cancelled reason=api.backup_index_cancelled retry=true") {
		t.Fatalf("second cancel log missing retry=true: %s", logs.String())
	}

	logs.Reset()
	timer2.trigger()
	cancelRunning(3)
	if !strings.Contains(logs.String(), "event=backup_index.cancelled reason=api.backup_index_cancelled retry=false") {
		t.Fatalf("exhausted cancel log must report retry=false: %s", logs.String())
	}
	m.mu.Lock()
	pending := m.pendingRetries[src.UDID]
	used := m.cancelRetries[src.Key].used
	m.mu.Unlock()
	if scheduled.Load() != backupIndexCancelRetryLimit || pending != nil || used != backupIndexCancelRetryLimit {
		t.Fatalf("unexpected retry cap state: scheduled=%d pending=%v used=%d", scheduled.Load(), pending != nil, used)
	}

	// 模拟新一次备份开启新世代，重试配额应重置。
	app.mu.Lock()
	app.backupInProgress[src.UDID] = true
	app.mu.Unlock()
	app.beginBackupIndexWrite(src.UDID, app.paths.BackupsRoot, true)
	app.mu.Lock()
	delete(app.backupInProgress, src.UDID)
	app.mu.Unlock()
	app.finishBackupIndexWrite(src.UDID, false, false)

	logs.Reset()
	if !m.request(src, false) {
		t.Fatal("request in new epoch was blocked")
	}
	cancelRunning(4)
	timer3 := waitControlledTimer(t, timers)
	if !strings.Contains(logs.String(), "retry=true") {
		t.Fatalf("new epoch cancel should schedule retry: %s", logs.String())
	}
	timer3.trigger()
	select {
	case got := <-started:
		if got != 5 {
			t.Fatalf("got call %d, want 5", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("new epoch retry did not start")
	}
	waitIndexJob(t, m, src.UDID)
	got, err := m.snapshot(src, nil)
	if err != nil || !got.FileList.Complete || calls.Load() != 5 {
		t.Fatalf("new epoch recovery failed: complete=%v calls=%d err=%v", got.FileList.Complete, calls.Load(), err)
	}
}

// 挂起重试期间，若显式请求以真实错误（如加密备份）结束，旧定时器必须作废，不得再次重扫。
func TestBackupIndexCancelRetryDoesNotRetryAfterGenuineFailure(t *testing.T) {
	_, m, src := indexCoordinatorTestApp(t)
	timers, _ := installControlledRetries(m)

	var calls atomic.Int32
	started := make(chan struct{})
	m.read = func(ctx context.Context, s backupIndexSource) (backupIndexOverview, backupIndexProducer, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-ctx.Done()
			return backupIndexOverview{}, nil, ctx.Err()
		}
		return indexTestOverview(), func(func([]string) error) error { return errBackupIndexEncrypted }, nil
	}

	m.request(src, false)
	<-started
	m.mu.Lock()
	job := m.jobs[src.UDID]
	m.mu.Unlock()
	job.cancel()
	waitIndexJob(t, m, src.UDID)
	timer := waitControlledTimer(t, timers)

	if !m.request(src, false) {
		t.Fatal("next request blocked after cancel")
	}
	waitIndexJob(t, m, src.UDID)
	select {
	case <-timer.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("genuine failure path did not stop pending retry timer")
	}
	timer.trigger()
	got, err := m.snapshot(src, nil)
	if err != nil || got.Refresh.State != "failed" || calls.Load() != 2 {
		t.Fatalf("genuine failure after cancel: state=%q calls=%d err=%v", got.Refresh.State, calls.Load(), err)
	}
}

// 挂起重试期间发生配置目录切换并启动新目录扫描时，旧定时器必须立即失效且不得干扰新目录扫描。
func TestBackupIndexPendingRetryInvalidatedByDirectorySwitch(t *testing.T) {
	app, m, srcA := indexCoordinatorTestApp(t)
	timers, _ := installControlledRetries(m)

	dirB := t.TempDir()
	if err := os.Mkdir(filepath.Join(dirB, srcA.UDID), 0700); err != nil {
		t.Fatal(err)
	}
	app.mu.Lock()
	app.configs[srcA.UDID].BackupDirectory = dirB
	app.mu.Unlock()
	srcB, err := app.resolveBackupIndexSource(context.Background(), srcA.UDID)
	if err != nil || srcB.Key == srcA.Key {
		t.Fatalf("resolve dirB: keyA=%s keyB=%s err=%v", srcA.Key, srcB.Key, err)
	}
	app.mu.Lock()
	app.configs[srcA.UDID].BackupDirectory = app.paths.BackupsRoot
	app.mu.Unlock()

	var readA, readB atomic.Int32
	startedA := make(chan struct{})
	startedB := make(chan struct{})
	releaseB := make(chan struct{})
	m.read = func(ctx context.Context, s backupIndexSource) (backupIndexOverview, backupIndexProducer, error) {
		if s.Key == srcA.Key {
			readA.Add(1)
			close(startedA)
			<-ctx.Done()
			return backupIndexOverview{}, nil, ctx.Err()
		}
		readB.Add(1)
		close(startedB)
		select {
		case <-releaseB:
			return indexTestOverview(), indexTestRows(2), nil
		case <-ctx.Done():
			return backupIndexOverview{}, nil, ctx.Err()
		}
	}

	m.request(srcA, false)
	<-startedA
	m.mu.Lock()
	jobA := m.jobs[srcA.UDID]
	m.mu.Unlock()
	jobA.cancel()
	waitIndexJob(t, m, srcA.UDID)
	timerA := waitControlledTimer(t, timers)

	// 切换配置到目录 B 并按路由流程失效设备索引，然后启动目录 B 扫描。
	app.mu.Lock()
	app.configs[srcA.UDID].BackupDirectory = dirB
	app.mu.Unlock()
	app.invalidateBackupIndexDevice(srcA.UDID)
	select {
	case <-timerA.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("invalidateBackupIndexDevice did not stop pending retry")
	}

	if !m.request(srcB, false) {
		t.Fatal("dirB request was not queued")
	}
	<-startedB
	// 故意触发旧定时器通道，确认正在运行的 B 不会被取消，A 也不会重新入队。
	timerA.trigger()
	close(releaseB)
	waitNoIndexJob(t, m, srcA.UDID)

	got, err := m.snapshot(srcB, nil)
	if err != nil || !got.FileList.Complete || readA.Load() != 1 || readB.Load() != 1 {
		t.Fatalf("directory switch race: complete=%v readA=%d readB=%d err=%v", got.FileList.Complete, readA.Load(), readB.Load(), err)
	}
}

// j.next（切目录）或 j.rerun（强制重跑）引起的取消已由 run defer 接管，不得安排额外延迟重试。
func TestBackupIndexNextAndRerunCancelDoNotScheduleRetry(t *testing.T) {
	t.Run("next source switch", func(t *testing.T) {
		app, m, srcA := indexCoordinatorTestApp(t)
		_, scheduled := installControlledRetries(m)

		dirB := t.TempDir()
		if err := os.Mkdir(filepath.Join(dirB, srcA.UDID), 0700); err != nil {
			t.Fatal(err)
		}
		app.mu.Lock()
		app.configs[srcA.UDID].BackupDirectory = dirB
		app.mu.Unlock()
		srcB, err := app.resolveBackupIndexSource(context.Background(), srcA.UDID)
		if err != nil || srcB.Key == srcA.Key {
			t.Fatalf("resolve dirB: keyA=%s keyB=%s err=%v", srcA.Key, srcB.Key, err)
		}
		// 先恢复 A 以便任务 1 启动。
		app.mu.Lock()
		app.configs[srcA.UDID].BackupDirectory = app.paths.BackupsRoot
		app.mu.Unlock()

		var readA, readB atomic.Int32
		startedA := make(chan struct{})
		doneB := make(chan struct{})
		m.read = func(ctx context.Context, s backupIndexSource) (backupIndexOverview, backupIndexProducer, error) {
			if s.Key == srcA.Key {
				readA.Add(1)
				close(startedA)
				<-ctx.Done()
				return backupIndexOverview{}, nil, ctx.Err()
			}
			readB.Add(1)
			close(doneB)
			return indexTestOverview(), indexTestRows(2), nil
		}

		m.request(srcA, false)
		<-startedA
		// 切换配置为 B 并请求 B（设置 j.next 并取消 A，不递增 epoch）。
		app.mu.Lock()
		app.configs[srcA.UDID].BackupDirectory = dirB
		app.mu.Unlock()
		m.request(srcB, false)
		select {
		case <-doneB:
		case <-time.After(5 * time.Second):
			t.Fatal("next source scan did not run")
		}
		waitNoIndexJob(t, m, srcA.UDID)
		if scheduled.Load() != 0 || readA.Load() != 1 || readB.Load() != 1 {
			t.Fatalf("next switch scheduled unexpected retry: scheduled=%d readA=%d readB=%d", scheduled.Load(), readA.Load(), readB.Load())
		}
		got, err := m.snapshot(srcB, nil)
		if err != nil || !got.FileList.Complete {
			t.Fatalf("dirB snapshot incomplete: %+v %v", got, err)
		}
	})

	t.Run("rerun flag", func(t *testing.T) {
		_, m, src := indexCoordinatorTestApp(t)
		_, scheduled := installControlledRetries(m)

		var calls atomic.Int32
		started1 := make(chan struct{})
		started2 := make(chan struct{})
		m.read = func(ctx context.Context, s backupIndexSource) (backupIndexOverview, backupIndexProducer, error) {
			if calls.Add(1) == 1 {
				close(started1)
				<-ctx.Done()
				return backupIndexOverview{}, nil, ctx.Err()
			}
			close(started2)
			return indexTestOverview(), indexTestRows(2), nil
		}

		m.request(src, false)
		<-started1
		m.request(src, true) // 置 j.rerun = true
		m.mu.Lock()
		job := m.jobs[src.UDID]
		m.mu.Unlock()
		job.cancel()
		select {
		case <-started2:
		case <-time.After(5 * time.Second):
			t.Fatal("rerun did not start")
		}
		waitNoIndexJob(t, m, src.UDID)
		if scheduled.Load() != 0 || calls.Load() != 2 {
			t.Fatalf("rerun cancel scheduled duplicate retry: scheduled=%d calls=%d", scheduled.Load(), calls.Load())
		}
	})
}

// 协调器 close() 必须立即唤醒并等待挂起的延迟重试协程退出，不依赖 rootCtx 被取消。
func TestBackupIndexCloseStopsPendingRetryWithoutCancellingRootCtx(t *testing.T) {
	app, _ := indexSourceTestApp(t)
	app.paths.ConfigsRoot = t.TempDir()
	app.rootCtx = context.Background() // 故意不取消 rootCtx，专门验证 m.close() 停机屏障
	m := app.backupIndexManager()
	m.cancelDelay = time.Hour

	src, err := app.resolveBackupIndexSource(context.Background(), "OFFLINE")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	var calls atomic.Int32
	m.read = func(ctx context.Context, s backupIndexSource) (backupIndexOverview, backupIndexProducer, error) {
		calls.Add(1)
		close(started)
		<-ctx.Done()
		return backupIndexOverview{}, nil, ctx.Err()
	}

	m.request(src, false)
	<-started
	m.mu.Lock()
	job := m.jobs[src.UDID]
	m.mu.Unlock()
	job.cancel()
	waitIndexJob(t, m, src.UDID)

	m.mu.Lock()
	hasPending := m.pendingRetries[src.UDID] != nil
	m.mu.Unlock()
	if !hasPending {
		t.Fatal("expected pending retry before close")
	}

	closed := make(chan struct{})
	go func() {
		m.close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("m.close() blocked on pending cancel retry timer")
	}
	if calls.Load() != 1 {
		t.Fatalf("closed coordinator ran %d scans", calls.Load())
	}
}

// 覆盖 run() 中 resolveBackupIndexSource 瞬时返回空 Key 后自动重试恢复，
// 以及配置已切走（sourceErr == nil 且 Key 变化）时不重试旧来源且不输出 <nil>。
func TestBackupIndexResolveKeyMismatchRetriesTransientAndSkipsSwitchedConfig(t *testing.T) {
	t.Run("transient resolve error retries and logs cause", func(t *testing.T) {
		app, m, src := indexCoordinatorTestApp(t)
		logs := captureTestLogs(t)
		timers, _ := installControlledRetries(m)

		var resolveCalls, readCalls atomic.Int32
		readDone := make(chan struct{})
		m.resolve = func(ctx context.Context, udid string) (backupIndexSource, error) {
			if resolveCalls.Add(1) == 1 {
				return backupIndexSource{}, errors.New("history source busy")
			}
			return app.resolveBackupIndexSource(ctx, udid)
		}
		m.read = func(ctx context.Context, s backupIndexSource) (backupIndexOverview, backupIndexProducer, error) {
			readCalls.Add(1)
			close(readDone)
			return indexTestOverview(), indexTestRows(2), nil
		}

		m.request(src, false)
		timer := waitControlledTimer(t, timers)
		waitIndexJob(t, m, src.UDID)
		if !strings.Contains(logs.String(), "history source busy") || !strings.Contains(logs.String(), "retry=true") {
			t.Fatalf("transient resolve error log missing cause or retry=true: %s", logs.String())
		}
		timer.trigger()
		select {
		case <-readDone:
		case <-time.After(5 * time.Second):
			t.Fatal("retried scan after transient resolve error did not read")
		}
		waitNoIndexJob(t, m, src.UDID)
		got, err := m.snapshot(src, nil)
		if err != nil || !got.FileList.Complete || resolveCalls.Load() != 2 || readCalls.Load() != 1 {
			t.Fatalf("transient resolve recovery failed: complete=%v resolve=%d read=%d err=%v", got.FileList.Complete, resolveCalls.Load(), readCalls.Load(), err)
		}
	})

	t.Run("config switched does not retry old source", func(t *testing.T) {
		app, m, src := indexCoordinatorTestApp(t)
		logs := captureTestLogs(t)
		_, scheduled := installControlledRetries(m)

		dirB := t.TempDir()
		if err := os.Mkdir(filepath.Join(dirB, src.UDID), 0700); err != nil {
			t.Fatal(err)
		}
		m.resolve = func(ctx context.Context, udid string) (backupIndexSource, error) {
			app.mu.Lock()
			app.configs[udid].BackupDirectory = dirB
			app.mu.Unlock()
			return app.resolveBackupIndexSource(ctx, udid)
		}

		m.request(src, false)
		waitIndexJob(t, m, src.UDID)
		if scheduled.Load() != 0 {
			t.Fatalf("switched config scheduled %d retries for old source", scheduled.Load())
		}
		out := logs.String()
		if !strings.Contains(out, "source_changed") || !strings.Contains(out, "retry=false") || strings.Contains(out, "<nil>") {
			t.Fatalf("unexpected source_changed log: %s", out)
		}
	})
}

// 扫描完成后发布前遇到 checkInProgress 冲突时，日志应标明 check_in_progress，
// 自动重试入队后会在 busy 循环等待校验结束再完成发布。
func TestBackupIndexCheckInProgressCancelLogsReasonAndRecovers(t *testing.T) {
	app, m, src := indexCoordinatorTestApp(t)
	logs := captureTestLogs(t)
	timers, _ := installControlledRetries(m)

	var calls atomic.Int32
	done2 := make(chan struct{})
	m.read = func(ctx context.Context, s backupIndexSource) (backupIndexOverview, backupIndexProducer, error) {
		if calls.Add(1) == 1 {
			// 模拟长扫描即将发布时定时校验进入 checkInProgress。
			app.mu.Lock()
			app.checkInProgress[src.UDID] = true
			app.mu.Unlock()
			return indexTestOverview(), indexTestRows(2), nil
		}
		close(done2)
		return indexTestOverview(), indexTestRows(2), nil
	}

	m.request(src, false)
	timer := waitControlledTimer(t, timers)
	waitIndexJob(t, m, src.UDID)
	if !strings.Contains(logs.String(), "check_in_progress") || !strings.Contains(logs.String(), "retry=true") {
		t.Fatalf("check_in_progress cancel log unexpected: %s", logs.String())
	}

	// 触发重试，再释放 checkInProgress 并唤醒索引协调器。
	timer.trigger()
	app.mu.Lock()
	delete(app.checkInProgress, src.UDID)
	app.mu.Unlock()
	app.wakeBackupIndex()

	select {
	case <-done2:
	case <-time.After(5 * time.Second):
		t.Fatal("retry after check_in_progress did not complete")
	}
	waitNoIndexJob(t, m, src.UDID)
	got, err := m.snapshot(src, nil)
	if err != nil || !got.FileList.Complete || calls.Load() != 2 {
		t.Fatalf("recovery after check_in_progress failed: complete=%v calls=%d err=%v", got.FileList.Complete, calls.Load(), err)
	}
}

func TestBackupIndexFinishingJobGetTriggersRerunAndEncryptionWake(t *testing.T) {
	app, m, src := indexCoordinatorTestApp(t)
	// 1) 若旧任务处于 finishing=true 窗口，同源普通 GET (force=false) 必须设置 rerun=true 接手扫描。
	m.mu.Lock()
	job := &backupIndexJob{source: src, epoch: 0, done: make(chan struct{}), finishing: true}
	m.jobs[src.UDID] = job
	m.mu.Unlock()
	if !m.request(src, false) {
		t.Fatal("expected request on finishing job to return true")
	}
	m.mu.Lock()
	rerun := job.rerun
	delete(m.jobs, src.UDID)
	m.mu.Unlock()
	if !rerun {
		t.Fatal("ordinary GET during finishing window must set job.rerun=true")
	}

	// 2) acquireDeviceOp 释放后必须唤醒排队的索引扫描。
	app.mu.Lock()
	app.devices[src.UDID] = &device{UDID: src.UDID, Connection: connectTypeUSB, IsOnline: true}
	app.mu.Unlock()
	_, _, release, err := app.acquireDeviceOp(src.UDID)
	if err != nil {
		t.Fatalf("acquireDeviceOp failed: %v", err)
	}
	done := make(chan struct{})
	m.read = func(ctx context.Context, s backupIndexSource) (backupIndexOverview, backupIndexProducer, error) {
		close(done)
		return indexTestOverview(), indexTestRows(1), nil
	}
	m.request(src, true)
	release()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("acquireDeviceOp release did not wake queued backup index scan")
	}
	waitNoIndexJob(t, m, src.UDID)
}
