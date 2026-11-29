package app

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// 历史未开启时备份是一个原地（in_place）目录，逻辑大小没有任何持久化记录，
// 而「备份大小合计」需要显示它。整棵目录扫描在 NAS 上可能达到分钟级，
// 因此请求路径只读缓存，测量交给后台 goroutine，用 Status.plist 的修改时间做失效信号。
// 每次成功备份都会重写 Status.plist，所以不必在备份完成路径上埋失效钩子。
const (
	backupCurrentSizeTimeout  = 15 * time.Minute
	backupCurrentSizeRetryGap = 10 * time.Minute
)

type backupCurrentSizeStamp struct {
	modTime time.Time
	size    int64
	exists  bool
}

type backupCurrentSizeEntry struct {
	stamp    backupCurrentSizeStamp
	attempt  time.Time
	measured time.Time
	dir      string
	bytes    int64
	known    bool
	busy     bool
}

type backupCurrentSizeCache struct {
	mu      sync.Mutex
	entries map[string]*backupCurrentSizeEntry
}

// stat 只读取 Status.plist 的元数据，成本与目录规模无关。
func backupCurrentSizeStat(dir string) backupCurrentSizeStamp {
	info, err := os.Stat(filepath.Join(dir, "Status.plist"))
	if err != nil {
		return backupCurrentSizeStamp{}
	}
	return backupCurrentSizeStamp{modTime: info.ModTime(), size: info.Size(), exists: true}
}

// currentBackupBytes 返回缓存中当前备份集的逻辑大小；未命中时排队一次后台测量。
// 第二个返回值表示数值是否可信；不可信时调用方不应把 0 当作真实大小展示。
func (app *application) currentBackupBytes(udid, dir string) (int64, bool) {
	if dir == "" || !udidPattern.MatchString(udid) {
		return 0, false
	}
	stamp := backupCurrentSizeStat(dir)
	if !stamp.exists {
		return 0, false
	}
	c := &app.currentSizes
	c.mu.Lock()
	entry := c.entries[udid]
	if entry == nil {
		entry = &backupCurrentSizeEntry{}
		if c.entries == nil {
			c.entries = make(map[string]*backupCurrentSizeEntry)
		}
		c.entries[udid] = entry
	}
	if entry.dir == dir && entry.stamp == stamp && entry.known {
		value := entry.bytes
		c.mu.Unlock()
		return value, true
	}
	// 目录或 Status.plist 变了说明换了一份备份集，旧值作废。
	if entry.dir != dir || entry.stamp != stamp {
		entry.dir = dir
		entry.stamp = stamp
		entry.bytes, entry.known, entry.attempt = 0, false, time.Time{}
	}
	start := !entry.busy && (entry.attempt.IsZero() || app.nowTime().Sub(entry.attempt) >= backupCurrentSizeRetryGap)
	if start {
		entry.busy = true
		entry.attempt = app.nowTime()
	}
	c.mu.Unlock()
	if start {
		go app.measureCurrentBackup(udid, dir, stamp)
	}
	return 0, false
}

func (app *application) measureCurrentBackup(udid, dir string, stamp backupCurrentSizeStamp) {
	parent := app.rootCtx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, backupCurrentSizeTimeout)
	defer cancel()
	size, err := originalBackupSize(ctx, dir)
	c := &app.currentSizes
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[udid]
	if entry == nil || entry.dir != dir || entry.stamp != stamp {
		return // 测量期间备份集已被替换，丢弃这次结果
	}
	entry.busy = false
	if err != nil {
		entry.known = false
		return
	}
	entry.bytes, entry.known, entry.measured = size, true, app.nowTime()
}
