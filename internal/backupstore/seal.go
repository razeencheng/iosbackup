package backupstore

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"iosbackup/internal/boundedio"
)

var fileSyncHook func(file *os.File, relPath string) error

func normalizeSealConcurrency(n int) int {
	if n <= 0 {
		return DefaultSealSyncConcurrency
	}
	if n > MaxSealSyncConcurrency {
		return MaxSealSyncConcurrency
	}
	return n
}

func validSingleComponent(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c == '/' || c == 0 || c == os.PathSeparator {
			return false
		}
	}
	return true
}

func isRootBackupPlist(name string) bool {
	return name == "Info.plist" || name == "Status.plist" || name == "Manifest.plist"
}

func isWritebackSyncError(err error) bool {
	return errors.Is(err, syscall.EIO) || errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

func syncFileChecked(file *os.File, relPath string) error {
	var err error
	if hook := fileSyncHook; hook != nil {
		err = hook(file, relPath)
	} else {
		err = file.Sync()
	}
	if err != nil && isWritebackSyncError(err) {
		return errors.Join(ErrSyncWriteback, err)
	}
	return err
}

// openVerifiedDir 打开并核验目录：禁止符号链接、确认 inode 一致（可选锚定 expectedInfo）并比对挂载身份。
func openVerifiedDir(root *os.Root, path, baseMount string, expectedInfo os.FileInfo) (*os.File, os.FileInfo, error) {
	info, err := root.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, nil, ErrUnsafe
	}
	if expectedInfo != nil && !os.SameFile(expectedInfo, info) {
		return nil, nil, ErrChanged
	}
	f, err := root.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	actual, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return nil, nil, statErr
	}
	if !os.SameFile(info, actual) || !actual.IsDir() || (expectedInfo != nil && !os.SameFile(expectedInfo, actual)) {
		_ = f.Close()
		return nil, nil, ErrChanged
	}
	mount, mountErr := mountIdentity(f)
	if mountErr != nil {
		_ = f.Close()
		return nil, nil, mountErr
	}
	if mount != baseMount {
		_ = f.Close()
		return nil, nil, ErrUnsafe
	}
	return f, info, nil
}

func addEntryStamp(stamp *treeStamp, relPath string, info os.FileInfo, metadata string) error {
	// 目录枚举顺序不参与摘要；格式与 copy.go 的 stampTree 保持逐字节一致以兼容既有 v2 事务。
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%d\x00%d\x00%s\x00%s", relPath, info.Size(), info.Mode(), info.ModTime().UnixNano(), fileIdentity(info), metadata)))
	stable := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%d\x00%d\x00%s\x00%s", relPath, info.Size(), info.Mode(), info.ModTime().UnixNano(), persistentFileIdentity(info), metadata)))
	for i := range stamp.Digest {
		stamp.Digest[i] ^= sum[i]
		stamp.PersistentDigest[i] ^= stable[i]
	}
	if info.IsDir() {
		stamp.Directories++
		return nil
	}
	if info.Size() < 0 || stamp.Bytes > math.MaxInt64-info.Size() {
		return ErrCapacity
	}
	stamp.Bytes += info.Size()
	stamp.Files++
	return nil
}

type sealProgressEmitter struct {
	mu          sync.Mutex
	fn          func(CommitProgress)
	lastAt      time.Time
	lastPhase   string
	lastScanned int64
	lastSynced  int64
}

func newSealProgressEmitter(fn func(CommitProgress)) *sealProgressEmitter {
	if fn == nil {
		return nil
	}
	return &sealProgressEmitter{fn: fn}
}

func (e *sealProgressEmitter) emit(force bool, progress CommitProgress) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	if !force && progress.Phase == e.lastPhase &&
		now.Sub(e.lastAt) < 250*time.Millisecond &&
		progress.SyncedFiles-e.lastSynced < 256 &&
		progress.ScannedFiles-e.lastScanned < 512 {
		return
	}
	e.lastAt = now
	e.lastPhase = progress.Phase
	e.lastScanned = progress.ScannedFiles
	e.lastSynced = progress.SyncedFiles
	e.fn(progress)
}

// sealDirRoot 对单个已核验子目录的 *os.Root 做引用计数，使并发 worker 可按单级文件名直接打开文件，
// 避免 os.Root 多级相对路径在 FUSE 上对每个文件重复触发中间目录 OPENDIR/RELEASEDIR。
type sealDirRoot struct {
	root *os.Root
	refs atomic.Int32
}

func newSealDirRoot(root *os.Root) *sealDirRoot {
	d := &sealDirRoot{root: root}
	d.refs.Store(1)
	return d
}

func (d *sealDirRoot) acquire() { d.refs.Add(1) }

func (d *sealDirRoot) release() {
	if d.refs.Add(-1) == 0 {
		_ = d.root.Close()
	}
}

type sealSyncJob struct {
	dir     *sealDirRoot
	name    string
	relPath string
	info    os.FileInfo
}

type sealDirEntry struct {
	relPath string
	info    os.FileInfo
}

// sealPass1 合并旧 Commit 的预扫摘要与逐文件刷盘：
// 1. 按目录边界核验容器目录、UDID 目录及子目录挂载身份，对已打开的普通文件核验硬链接数与挂载身份；
// 2. 仅按旧 stampTree 集合（originalEntry）归并同步前 Digest 与逻辑字节数；
// 3. 普通文件经有界并发池（默认 2，上限 4）fsync，取消时停派发并 wg.Wait() 收束全部在途 I/O；
// 4. 全部文件刷盘屏障完成后，按自深向浅顺序 fsync 所有目录及容器目录。
func sealPass1(ctx context.Context, containerRoot *os.Root, udid, baseMount string, opts CommitOptions, emitter *sealProgressEmitter) (treeStamp, error) {
	cFile, containerInfo, err := openVerifiedDir(containerRoot, ".", baseMount, nil)
	if err != nil {
		return treeStamp{}, err
	}
	_ = cFile.Close()

	udidInfo, err := containerRoot.Lstat(udid)
	if err != nil {
		return treeStamp{}, err
	}
	if udidInfo.Mode()&os.ModeSymlink != 0 || !udidInfo.IsDir() {
		return treeStamp{}, ErrUnsafe
	}
	udidRoot, err := containerRoot.OpenRoot(udid)
	if err != nil {
		return treeStamp{}, err
	}
	udidDir := newSealDirRoot(udidRoot)
	defer udidDir.release()

	concurrency := normalizeSealConcurrency(opts.SyncConcurrency)
	workCtx, cancelWork := context.WithCancel(ctx)
	defer cancelWork()

	var (
		errMu      sync.Mutex
		firstErr   error
		scanned    atomic.Int64
		synced     atomic.Int64
		totalBytes atomic.Int64
		stamp      treeStamp
		dirs       []sealDirEntry
		jobs       = make(chan sealSyncJob, concurrency)
		wg         sync.WaitGroup
	)
	recordErr := func(e error) {
		if e == nil {
			return
		}
		errMu.Lock()
		switch {
		case firstErr == nil:
			firstErr = e
		case errors.Is(e, ErrSyncWriteback):
			if !errors.Is(firstErr, ErrSyncWriteback) {
				// 写回错误（EIO/ENOSPC/EDQUOT）优先级最高，绝不能被先到的普通错误掩盖。
				firstErr = errors.Join(e, firstErr)
			}
		case (errors.Is(firstErr, context.Canceled) || errors.Is(firstErr, context.DeadlineExceeded)) &&
			!errors.Is(e, context.Canceled) && !errors.Is(e, context.DeadlineExceeded):
			// 优先保留真实 I/O 或安全错误，不被派生的 context.Canceled 掩盖。
			firstErr = e
		}
		errMu.Unlock()
		cancelWork()
	}
	currentErr := func() error {
		errMu.Lock()
		defer errMu.Unlock()
		return firstErr
	}
	reportProgress := func(force bool) {
		emitter.emit(force, CommitProgress{
			Phase:        "syncing",
			ScannedFiles: scanned.Load(),
			SyncedFiles:  synced.Load(),
			Bytes:        totalBytes.Load(),
		})
	}
	reportProgress(true)

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobs {
				func() {
					defer job.dir.release()
					if workCtx.Err() != nil {
						return
					}
					f, openErr := job.dir.root.OpenFile(job.name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
					if openErr != nil {
						recordErr(openErr)
						return
					}
					actual, fstatErr := f.Stat()
					if fstatErr != nil || !os.SameFile(job.info, actual) || !actual.Mode().IsRegular() {
						_ = f.Close()
						if fstatErr != nil {
							recordErr(fstatErr)
						} else {
							recordErr(ErrChanged)
						}
						return
					}
					actualStat, ok := actual.Sys().(*syscall.Stat_t)
					if !ok || actualStat.Nlink != 1 {
						_ = f.Close()
						recordErr(ErrUnsafe)
						return
					}
					mount, mErr := mountIdentity(f)
					if mErr != nil {
						_ = f.Close()
						recordErr(mErr)
						return
					}
					if mount != baseMount {
						_ = f.Close()
						recordErr(ErrUnsafe)
						return
					}
					syncErr := syncFileChecked(f, job.relPath)
					closeErr := f.Close()
					if syncErr != nil {
						recordErr(syncErr)
						return
					}
					if closeErr != nil {
						recordErr(closeErr)
						return
					}
					synced.Add(1)
					reportProgress(false)
				}()
			}
		}()
	}

	var walk func(curDir *sealDirRoot, relDir string, depth int, excluded bool, expectedInfo os.FileInfo) error
	walk = func(curDir *sealDirRoot, relDir string, depth int, excluded bool, expectedInfo os.FileInfo) error {
		if err := workCtx.Err(); err != nil {
			return err
		}
		if depth > 128 {
			return ErrUnsafe
		}
		dirFile, dirInfo, err := openVerifiedDir(curDir.root, ".", baseMount, expectedInfo)
		if err != nil {
			return err
		}
		dirs = append(dirs, sealDirEntry{relPath: relDir, info: dirInfo})
		if !excluded {
			if err := addEntryStamp(&stamp, relDir, dirInfo, ""); err != nil {
				_ = dirFile.Close()
				return err
			}
		}

		for {
			if err := workCtx.Err(); err != nil {
				_ = dirFile.Close()
				return err
			}
			entries, readErr := dirFile.ReadDir(256)
			for _, entry := range entries {
				if err := workCtx.Err(); err != nil {
					_ = dirFile.Close()
					return err
				}
				name := entry.Name()
				if !validSingleComponent(name) {
					_ = dirFile.Close()
					return ErrUnsafe
				}
				childRel := filepath.Join(relDir, name)
				childDepth := depth + 1
				if childDepth > 128 {
					_ = dirFile.Close()
					return ErrUnsafe
				}
				childExcluded := excluded || (relDir == "." && !originalEntry(name))
				info, lstatErr := curDir.root.Lstat(name)
				if lstatErr != nil {
					_ = dirFile.Close()
					return lstatErr
				}
				if info.Mode()&os.ModeSymlink != 0 || (!info.IsDir() && !info.Mode().IsRegular()) {
					_ = dirFile.Close()
					return ErrUnsafe
				}
				if info.IsDir() {
					subRoot, openErr := curDir.root.OpenRoot(name)
					if openErr != nil {
						_ = dirFile.Close()
						return openErr
					}
					subDir := newSealDirRoot(subRoot)
					walkErr := walk(subDir, childRel, childDepth, childExcluded, info)
					subDir.release()
					if walkErr != nil {
						_ = dirFile.Close()
						return walkErr
					}
					continue
				}
				stat, ok := info.Sys().(*syscall.Stat_t)
				if !ok || stat.Nlink != 1 {
					_ = dirFile.Close()
					return ErrUnsafe
				}
				if !childExcluded {
					metadata := ""
					if relDir == "." && isRootBackupPlist(name) {
						var pErr error
						metadata, pErr = hashRootPlist(workCtx, curDir.root, name, info, baseMount)
						if pErr != nil {
							_ = dirFile.Close()
							return pErr
						}
					}
					if err := addEntryStamp(&stamp, childRel, info, metadata); err != nil {
						_ = dirFile.Close()
						return err
					}
					totalBytes.Store(stamp.Bytes)
				}
				scanned.Add(1)
				reportProgress(false)
				// 所有普通文件（含根 plist 与 _unback_*）统一进入有界 worker 池，严格遵守 SyncConcurrency 并发上限。
				curDir.acquire()
				select {
				case jobs <- sealSyncJob{dir: curDir, name: name, relPath: childRel, info: info}:
				case <-workCtx.Done():
					curDir.release()
					_ = dirFile.Close()
					return workCtx.Err()
				}
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				_ = dirFile.Close()
				return readErr
			}
		}
		return dirFile.Close()
	}

	walkErr := walk(udidDir, ".", 0, false, udidInfo)
	if walkErr != nil {
		recordErr(walkErr)
	}
	close(jobs)
	wg.Wait()

	if err := currentErr(); err != nil {
		return treeStamp{}, err
	}
	if err := ctx.Err(); err != nil {
		return treeStamp{}, err
	}

	// 全部普通文件刷盘屏障完成后，按自深向浅顺序 fsync 所有目录，最后 fsync 容器目录。
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return treeStamp{}, err
		}
		d := dirs[i]
		f, _, openErr := openVerifiedDir(udidRoot, d.relPath, baseMount, d.info)
		if openErr != nil {
			return treeStamp{}, openErr
		}
		syncErr := syncFileChecked(f, d.relPath)
		closeErr := f.Close()
		if syncErr != nil {
			return treeStamp{}, syncErr
		}
		if closeErr != nil {
			return treeStamp{}, closeErr
		}
	}

	if err := ctx.Err(); err != nil {
		return treeStamp{}, err
	}
	cDir, _, err := openVerifiedDir(containerRoot, ".", baseMount, containerInfo)
	if err != nil {
		return treeStamp{}, err
	}
	cSyncErr := syncFileChecked(cDir, ".")
	cCloseErr := cDir.Close()
	if cSyncErr != nil {
		return treeStamp{}, cSyncErr
	}
	if cCloseErr != nil {
		return treeStamp{}, cCloseErr
	}

	reportProgress(true)
	return stamp, nil
}

// sealPass2 在全部文件刷盘后仅做纯元数据重扫（除 3 个根 plist 外不打开普通文件、不 fsync），
// 按目录边界核验挂载身份，每目录使用单级文件名 Lstat 避免 FUSE 重复 OPENDIR，并产出与 stampTree 逐字节一致的 Digest。
func sealPass2(ctx context.Context, containerRoot *os.Root, udid, baseMount string, emitter *sealProgressEmitter, syncedTotal int64) (treeStamp, error) {
	cFile, _, err := openVerifiedDir(containerRoot, ".", baseMount, nil)
	if err != nil {
		return treeStamp{}, err
	}
	_ = cFile.Close()

	udidInfo, err := containerRoot.Lstat(udid)
	if err != nil {
		return treeStamp{}, err
	}
	if udidInfo.Mode()&os.ModeSymlink != 0 || !udidInfo.IsDir() {
		return treeStamp{}, ErrUnsafe
	}
	udidRoot, err := containerRoot.OpenRoot(udid)
	if err != nil {
		return treeStamp{}, err
	}
	defer udidRoot.Close()

	var (
		stamp    treeStamp
		verified int64
	)
	report := func(force bool) {
		emitter.emit(force, CommitProgress{
			Phase:        "verifying",
			ScannedFiles: syncedTotal,
			SyncedFiles:  verified,
			Bytes:        stamp.Bytes,
		})
	}
	report(true)

	var walk func(curRoot *os.Root, relDir string, depth int, excluded bool, expectedInfo os.FileInfo) error
	walk = func(curRoot *os.Root, relDir string, depth int, excluded bool, expectedInfo os.FileInfo) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if depth > 128 {
			return ErrUnsafe
		}
		dirFile, dirInfo, err := openVerifiedDir(curRoot, ".", baseMount, expectedInfo)
		if err != nil {
			return err
		}
		defer dirFile.Close()
		if !excluded {
			if err := addEntryStamp(&stamp, relDir, dirInfo, ""); err != nil {
				return err
			}
		}
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			entries, readErr := dirFile.ReadDir(256)
			for _, entry := range entries {
				if err := ctx.Err(); err != nil {
					return err
				}
				name := entry.Name()
				if !validSingleComponent(name) {
					return ErrUnsafe
				}
				childRel := filepath.Join(relDir, name)
				childDepth := depth + 1
				if childDepth > 128 {
					return ErrUnsafe
				}
				childExcluded := excluded || (relDir == "." && !originalEntry(name))
				info, lstatErr := curRoot.Lstat(name)
				if lstatErr != nil {
					return lstatErr
				}
				if info.Mode()&os.ModeSymlink != 0 || (!info.IsDir() && !info.Mode().IsRegular()) {
					return ErrUnsafe
				}
				if info.IsDir() {
					subRoot, openErr := curRoot.OpenRoot(name)
					if openErr != nil {
						return openErr
					}
					walkErr := walk(subRoot, childRel, childDepth, childExcluded, info)
					closeErr := subRoot.Close()
					if walkErr != nil {
						return walkErr
					}
					if closeErr != nil {
						return closeErr
					}
					continue
				}
				stat, ok := info.Sys().(*syscall.Stat_t)
				if !ok || stat.Nlink != 1 {
					return ErrUnsafe
				}
				metadata := ""
				if !childExcluded && relDir == "." && isRootBackupPlist(name) {
					metadata, err = hashRootPlist(ctx, curRoot, name, info, baseMount)
					if err != nil {
						return err
					}
				}
				if !childExcluded {
					if err := addEntryStamp(&stamp, childRel, info, metadata); err != nil {
						return err
					}
					verified++
					report(false)
				}
			}
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			if readErr != nil {
				return readErr
			}
		}
	}

	if err := walk(udidRoot, ".", 0, false, udidInfo); err != nil {
		return treeStamp{}, err
	}
	report(true)
	return stamp, nil
}

func hashRootPlist(ctx context.Context, dirRoot *os.Root, name string, info os.FileInfo, baseMount string) (string, error) {
	file, err := dirRoot.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	opened, err := file.Stat()
	if err != nil || !sameFileVersion(info, opened) {
		_ = file.Close()
		if err != nil {
			return "", err
		}
		return "", ErrChanged
	}
	stat, ok := opened.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 {
		_ = file.Close()
		return "", ErrUnsafe
	}
	mount, err := mountIdentity(file)
	if err != nil {
		_ = file.Close()
		return "", err
	}
	if mount != baseMount {
		_ = file.Close()
		return "", ErrUnsafe
	}
	metadata, err := boundedio.FileSHA256(ctx, file, opened.Size())
	if err == nil {
		var after os.FileInfo
		after, err = file.Stat()
		if err == nil && !sameFileVersion(opened, after) {
			err = ErrChanged
		}
	}
	closeErr := file.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	return metadata, nil
}

// removeWorkDirSafe 锚定在已核验的父目录 *os.Root 与已锁定工作目录对象上逐级删除：
// 每级子目录使用独立 *os.Root 按单级文件名删除（避免 FUSE 重复解析祖先路径），并按目录边界核验挂载身份。
func removeWorkDirSafe(ctx context.Context, root *os.Root, parentDir, name string, expectedInfo os.FileInfo, baseMount string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !validSingleComponent(parentDir) || !validSingleComponent(name) {
		return ErrUnsafe
	}
	parentRoot, err := root.OpenRoot(parentDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer parentRoot.Close()

	parentFile, _, err := openVerifiedDir(parentRoot, ".", baseMount, nil)
	if err != nil {
		return err
	}
	_ = parentFile.Close()

	info, err := parentRoot.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if expectedInfo != nil && !os.SameFile(expectedInfo, info) {
		return ErrChanged
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		if expectedInfo != nil {
			return ErrChanged
		}
		if err := parentRoot.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}

	targetRoot, err := parentRoot.OpenRoot(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	targetFile, _, err := openVerifiedDir(targetRoot, ".", baseMount, info)
	if err != nil {
		_ = targetRoot.Close()
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	_ = targetFile.Close()

	clearErr := clearDirRootSafe(ctx, targetRoot, baseMount, 0)
	closeErr := targetRoot.Close()
	if clearErr != nil {
		return clearErr
	}
	if closeErr != nil {
		return closeErr
	}

	liveInfo, lstatErr := parentRoot.Lstat(name)
	if errors.Is(lstatErr, os.ErrNotExist) {
		return nil
	}
	if lstatErr != nil {
		return lstatErr
	}
	if !os.SameFile(info, liveInfo) {
		return ErrChanged
	}
	if err := parentRoot.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func clearDirRootSafe(ctx context.Context, curRoot *os.Root, baseMount string, depth int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if depth > 132 {
		return ErrUnsafe
	}
	// 最多两轮扫描，兼容部分文件系统 unlink 后目录游标跳项，同时防止并发写入引发死循环。
	for pass := 0; pass < 2; pass++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		dirFile, dirInfo, err := openVerifiedDir(curRoot, ".", baseMount, nil)
		if err != nil {
			return err
		}
		if dirInfo.Mode().Perm()&0700 != 0700 {
			if chmodErr := dirFile.Chmod(dirInfo.Mode().Perm() | 0700); chmodErr != nil {
				_ = dirFile.Close()
				return chmodErr
			}
		}
		var subdirs []string
		sawAny := false
		for {
			if err := ctx.Err(); err != nil {
				_ = dirFile.Close()
				return err
			}
			entries, readErr := dirFile.ReadDir(256)
			for _, entry := range entries {
				if err := ctx.Err(); err != nil {
					_ = dirFile.Close()
					return err
				}
				sawAny = true
				name := entry.Name()
				if !validSingleComponent(name) {
					_ = dirFile.Close()
					return ErrUnsafe
				}
				childInfo, lstatErr := curRoot.Lstat(name)
				if errors.Is(lstatErr, os.ErrNotExist) {
					continue
				}
				if lstatErr != nil {
					_ = dirFile.Close()
					return lstatErr
				}
				if childInfo.Mode()&os.ModeSymlink == 0 && childInfo.IsDir() {
					subdirs = append(subdirs, name)
					continue
				}
				if rmErr := curRoot.Remove(name); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					_ = dirFile.Close()
					return rmErr
				}
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				_ = dirFile.Close()
				return readErr
			}
		}
		if err := dirFile.Close(); err != nil {
			return err
		}
		if !sawAny {
			return nil
		}

		// 先关闭当前 dirFile 再递归子目录，保持深层目录峰值 FD 有界并按目录边界核验挂载。
		for _, subName := range subdirs {
			if err := ctx.Err(); err != nil {
				return err
			}
			subInfo, lstatErr := curRoot.Lstat(subName)
			if errors.Is(lstatErr, os.ErrNotExist) {
				continue
			}
			if lstatErr != nil {
				return lstatErr
			}
			if subInfo.Mode()&os.ModeSymlink != 0 || !subInfo.IsDir() {
				if rmErr := curRoot.Remove(subName); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					return rmErr
				}
				continue
			}
			subRoot, openErr := curRoot.OpenRoot(subName)
			if errors.Is(openErr, os.ErrNotExist) {
				continue
			}
			if openErr != nil {
				return openErr
			}
			subFile, _, subErr := openVerifiedDir(subRoot, ".", baseMount, subInfo)
			if subErr != nil {
				_ = subRoot.Close()
				if errors.Is(subErr, os.ErrNotExist) {
					continue
				}
				return subErr
			}
			_ = subFile.Close()
			if err := clearDirRootSafe(ctx, subRoot, baseMount, depth+1); err != nil {
				_ = subRoot.Close()
				return err
			}
			if err := subRoot.Close(); err != nil {
				return err
			}
			if rmErr := curRoot.Remove(subName); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return rmErr
			}
		}
	}
	return nil
}
