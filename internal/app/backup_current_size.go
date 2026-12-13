package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

// 历史未开启或已关闭时备份是一个原地目录，逻辑大小没有任何持久化记录，
// 而「备份大小合计」需要显示它。整棵目录扫描在 NAS 上可能达到分钟级，
// 因此请求路径只读缓存，测量交给后台 goroutine，用 Status.plist 的元数据作失效信号，
// 并由写入协调（beginBackupIndexWrite / invalidateBackupIndexDevice）主动取消和作废。
const (
	backupCurrentSizeTimeout  = 15 * time.Minute
	backupCurrentSizeRetryGap = 10 * time.Minute

	currentBackupSizeNone        = "none"
	currentBackupSizeKnown       = "known"
	currentBackupSizeMeasuring   = "measuring"
	currentBackupSizeUnavailable = "unavailable"
)

type backupCurrentSizeStamp struct {
	modTime time.Time
	size    int64
	exists  bool
}

func (s backupCurrentSizeStamp) equal(other backupCurrentSizeStamp) bool {
	return s.exists == other.exists && s.size == other.size && s.modTime.Equal(other.modTime)
}

type backupCurrentSizeEntry struct {
	stamp      backupCurrentSizeStamp
	retryAfter time.Time
	dir        string
	bytes      int64
	known      bool
	busy       bool
	gen        uint64
	workerID   uint64
	cancel     context.CancelFunc
	done       chan struct{}
}

type backupCurrentSizeCache struct {
	mu       sync.Mutex
	entries  map[string]*backupCurrentSizeEntry
	slot     chan struct{}
	wg       sync.WaitGroup
	closed   bool
	retryGap time.Duration
	now      func() time.Time
	measure  func(context.Context, string) (int64, error)
}

func (c *backupCurrentSizeCache) nowTime(app *application) time.Time {
	if c.now != nil {
		return c.now()
	}
	return app.nowTime()
}

func (c *backupCurrentSizeCache) retryDelay() time.Duration {
	if c.retryGap > 0 {
		return c.retryGap
	}
	return backupCurrentSizeRetryGap
}

func (c *backupCurrentSizeCache) measureFunc() func(context.Context, string) (int64, error) {
	if c.measure != nil {
		return c.measure
	}
	return originalBackupSize
}

// backupCurrentSizeStat 通过目录句柄无跟随地读取 Status.plist 元数据，成本与目录规模无关。
func backupCurrentSizeStat(dir string) backupCurrentSizeStamp {
	dirInfo, err := os.Lstat(dir)
	if err != nil || !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 {
		return backupCurrentSizeStamp{}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return backupCurrentSizeStamp{}
	}
	defer root.Close()
	info, err := root.Lstat("Status.plist")
	if err != nil || !info.Mode().IsRegular() {
		return backupCurrentSizeStamp{}
	}
	return backupCurrentSizeStamp{modTime: info.ModTime(), size: info.Size(), exists: true}
}

// currentBackupBytes 返回缓存中当前备份集的逻辑大小和状态；未命中且允许启动时排队一次后台测量。
// 状态为 currentBackupSizeKnown 时返回数值才可信；不可信时调用方不应把 0 当作真实大小展示。
// 锁序：app.mu -> c.mu，避免与写入准入产生竞态。
func (app *application) currentBackupBytes(udid, dir string, allowStart bool) (int64, string) {
	if dir == "" || !udidPattern.MatchString(udid) {
		return 0, currentBackupSizeNone
	}
	stamp := backupCurrentSizeStat(dir)
	c := &app.currentSizes
	if !stamp.exists {
		app.invalidateCurrentBackupSize(udid)
		return 0, currentBackupSizeNone
	}

	app.mu.RLock()
	removed := app.isDeviceRemovedUnsafe(udid)
	writeBusy := app.backupInProgress[udid] || app.checkInProgress[udid]
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		app.mu.RUnlock()
		return 0, currentBackupSizeUnavailable
	}
	if removed {
		c.mu.Unlock()
		app.mu.RUnlock()
		return 0, currentBackupSizeNone
	}

	entry := c.entries[udid]
	if entry != nil && entry.dir == dir && entry.stamp.equal(stamp) && entry.known {
		value := entry.bytes
		c.mu.Unlock()
		app.mu.RUnlock()
		return value, currentBackupSizeKnown
	}

	// 目录或 Status.plist 变了说明换了一份备份集，旧值与退避全部作废，并取消陈旧扫描。
	if entry != nil && (entry.dir != dir || !entry.stamp.equal(stamp)) {
		if entry.cancel != nil {
			entry.cancel()
		}
		entry.dir = dir
		entry.stamp = stamp
		entry.bytes, entry.known, entry.retryAfter = 0, false, time.Time{}
		entry.gen++
	}

	now := c.nowTime(app)
	inBackoff := entry != nil && !entry.retryAfter.IsZero() && now.Before(entry.retryAfter)
	if !allowStart || writeBusy {
		c.mu.Unlock()
		app.mu.RUnlock()
		if inBackoff {
			return 0, currentBackupSizeUnavailable
		}
		return 0, currentBackupSizeMeasuring
	}
	if entry != nil && entry.busy {
		c.mu.Unlock()
		app.mu.RUnlock()
		return 0, currentBackupSizeMeasuring
	}
	if inBackoff {
		c.mu.Unlock()
		app.mu.RUnlock()
		return 0, currentBackupSizeUnavailable
	}
	if entry == nil {
		entry = &backupCurrentSizeEntry{dir: dir, stamp: stamp}
		if c.entries == nil {
			c.entries = make(map[string]*backupCurrentSizeEntry)
		}
		c.entries[udid] = entry
	}
	if c.slot == nil {
		c.slot = make(chan struct{}, 1)
	}
	parent := app.rootCtx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, backupCurrentSizeTimeout)
	done := make(chan struct{})
	entry.busy = true
	entry.gen++
	entry.workerID++
	entry.cancel = cancel
	entry.done = done
	gen := entry.gen
	workerID := entry.workerID
	slot := c.slot
	measureFn := c.measureFunc()
	c.wg.Add(1)
	c.mu.Unlock()
	app.mu.RUnlock()

	go app.measureCurrentBackup(udid, dir, stamp, gen, workerID, ctx, cancel, done, slot, measureFn)
	return 0, currentBackupSizeMeasuring
}

func (app *application) measureCurrentBackup(udid, dir string, stamp backupCurrentSizeStamp, gen, workerID uint64, ctx context.Context, cancel context.CancelFunc, done chan struct{}, slot chan struct{}, measureFn func(context.Context, string) (int64, error)) {
	c := &app.currentSizes
	defer func() {
		cancel()
		c.mu.Lock()
		if entry := c.entries[udid]; entry != nil {
			if entry.workerID == workerID {
				entry.busy = false
				entry.cancel = nil
				if entry.done == done {
					entry.done = nil
				}
			}
			if !entry.busy && entry.dir == "" {
				delete(c.entries, udid)
			}
		}
		c.mu.Unlock()
		close(done)
		c.wg.Done()
	}()

	recordFailure := func(err error) {
		var warnLog string
		c.mu.Lock()
		entry := c.entries[udid]
		if entry != nil && !c.closed && entry.gen == gen && entry.dir == dir && entry.stamp.equal(stamp) {
			entry.known = false
			if !(errors.Is(err, context.Canceled) && ctx.Err() == context.Canceled) {
				entry.retryAfter = c.nowTime(app).Add(c.retryDelay())
				warnLog = fmt.Sprintf("event=backup.current_size_failed error=%v", err)
			}
		}
		c.mu.Unlock()
		if warnLog != "" {
			app.addWarnLog(udid, warnLog)
		}
	}

	select {
	case slot <- struct{}{}:
		defer func() { <-slot }()
	case <-ctx.Done():
		recordFailure(ctx.Err())
		return
	}

	size, err := measureFn(ctx, dir)
	if err != nil {
		recordFailure(err)
		return
	}
	// 扫描结束后复核 Status.plist 未变化且设备未处于备份写入中，避免缓存半成品大小。
	if !backupCurrentSizeStat(dir).equal(stamp) {
		return
	}
	app.mu.RLock()
	inProgress := app.backupInProgress[udid]
	app.mu.RUnlock()
	if inProgress {
		return
	}

	c.mu.Lock()
	entry := c.entries[udid]
	if entry != nil && !c.closed && entry.gen == gen && entry.dir == dir && entry.stamp.equal(stamp) {
		entry.bytes = size
		entry.known = true
		entry.retryAfter = time.Time{}
	}
	c.mu.Unlock()
}

func (app *application) invalidateCurrentBackupSizeLocked(udid string) chan struct{} {
	c := &app.currentSizes
	c.mu.Lock()
	var done chan struct{}
	if entry := c.entries[udid]; entry != nil {
		if entry.cancel != nil {
			entry.cancel()
		}
		entry.gen++
		entry.dir = ""
		entry.stamp = backupCurrentSizeStamp{}
		entry.bytes = 0
		entry.known = false
		entry.retryAfter = time.Time{}
		if entry.busy {
			done = entry.done
		} else {
			delete(c.entries, udid)
		}
	}
	c.mu.Unlock()
	return done
}

// invalidateCurrentBackupSize 取消该设备在途的当前集大小测量并作废缓存。
func (app *application) invalidateCurrentBackupSize(udid string) {
	app.invalidateCurrentBackupSizeLocked(udid)
}

// invalidateCurrentBackupSizeWait 取消在途测量、作废缓存并等待其退出后再允许写入。
func (app *application) invalidateCurrentBackupSizeWait(udid string) {
	if done := app.invalidateCurrentBackupSizeLocked(udid); done != nil {
		<-done
	}
}

// closeCurrentBackupSize 取消所有在途测量并等待后台 goroutine 退出。
func (app *application) closeCurrentBackupSize() {
	c := &app.currentSizes
	c.mu.Lock()
	c.closed = true
	for _, entry := range c.entries {
		if entry.cancel != nil {
			entry.cancel()
		}
	}
	c.mu.Unlock()
	c.wg.Wait()
}
