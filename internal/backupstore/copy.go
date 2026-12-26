package backupstore

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"iosbackup/internal/boundedio"
)

// ImmutableSourceHint 仅由 backupstore/应用层对持读租约的不可变已发布历史点传入。
// 跳过备前/备后全树双遍扫描，使用已知总字节数预检与逐文件版本校验。
type ImmutableSourceHint struct {
	Bytes      int64
	BytesKnown bool
}

type CopyOptions struct {
	PreferClone        bool
	RequireClone       bool
	EnsureWritableDirs bool
	ReserveBytes       uint64
	Concurrency        int
	ImmutableSource    *ImmutableSourceHint
	Capacity           func(string) (Capacity, error)
	Progress           func(CopyReport)
}
type CopyReport struct {
	Phase          string
	TotalsKnown    bool
	TotalFiles     int64
	TotalBytes     int64
	ScannedFiles   int64
	Files          int64
	Bytes          int64
	AllocatedBytes int64
	ClonedFiles    int64
	Mode           string
}
type Capacity struct {
	Bytes       uint64
	Inodes      uint64
	BytesKnown  bool
	InodesKnown bool
	QuotaKnown  bool
}
type treeStamp struct {
	Digest           [32]byte
	PersistentDigest [32]byte
	Files            int64
	Directories      int64
	Bytes            int64
}

func openSafeRoot(path string) (*os.Root, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		return nil, ErrUnsafe
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	after, err := root.Stat(".")
	if err != nil || !os.SameFile(before, after) {
		root.Close()
		return nil, ErrChanged
	}
	return root, nil
}
func originalEntry(path string) bool {
	return path != "_unback_" && !strings.HasPrefix(path, ".iosbackup-unback-")
}

// walkTree 使用有界目录批次；拒绝链接和特殊文件。调用方持有来源读占用。
func walkTree(ctx context.Context, root *os.Root, visit func(string, os.FileInfo) error) error {
	return walkTreeDepth(ctx, root, 0, visit)
}

func walkTreeDepth(ctx context.Context, root *os.Root, initialDepth int, visit func(string, os.FileInfo) error) error {
	var walk func(string, int) error
	walk = func(path string, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if depth > 128 {
			return ErrUnsafe
		}
		info, err := root.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || (!info.IsDir() && !info.Mode().IsRegular()) {
			return ErrUnsafe
		}
		if err = visit(path, info); err != nil {
			return err
		}
		if !info.IsDir() {
			return nil
		}
		file, err := root.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		defer file.Close()
		actual, err := file.Stat()
		if err != nil || !os.SameFile(info, actual) || !actual.IsDir() {
			return ErrChanged
		}
		for {
			entries, readErr := file.ReadDir(256)
			for _, entry := range entries {
				child := filepath.Join(path, entry.Name())
				if path == "." && !originalEntry(entry.Name()) {
					continue
				}
				if err := walk(child, depth+1); err != nil {
					return err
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
	return walk(".", initialDepth)
}
func stampTree(ctx context.Context, root *os.Root) (treeStamp, error) {
	return stampTreeProgress(ctx, root, nil)
}

func stampTreeProgress(ctx context.Context, root *os.Root, progress func(treeStamp)) (treeStamp, error) {
	var stamp treeStamp
	err := walkTree(ctx, root, func(path string, info os.FileInfo) error {
		// 目录枚举顺序不参与摘要；包含实体和变更时间，识别等长改写及替换。
		metadata := ""
		if filepath.Dir(path) == "." && (path == "Info.plist" || path == "Status.plist" || path == "Manifest.plist") {
			// 以原始字节校验元数据，摘要格式须兼容已有提交事务。
			file, err := root.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
			if err != nil {
				return err
			}
			opened, err := file.Stat()
			if err != nil || !sameFileVersion(info, opened) {
				file.Close()
				return ErrChanged
			}
			metadata, err = boundedio.FileSHA256(ctx, file, opened.Size())
			if err == nil {
				var after os.FileInfo
				after, err = file.Stat()
				if err == nil && !sameFileVersion(opened, after) {
					err = ErrChanged
				}
			}
			closeErr := file.Close()
			if err != nil {
				return err
			}
			if closeErr != nil {
				return closeErr
			}
		}
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%d\x00%d\x00%s\x00%s", path, info.Size(), info.Mode(), info.ModTime().UnixNano(), fileIdentity(info), metadata)))
		stable := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%d\x00%d\x00%s\x00%s", path, info.Size(), info.Mode(), info.ModTime().UnixNano(), persistentFileIdentity(info), metadata)))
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
		if progress != nil {
			progress(stamp)
		}
		return nil
	})
	return stamp, err
}
func copyStampTreeProgress(ctx context.Context, root *os.Root, progress func(treeStamp)) (treeStamp, error) {
	var stamp treeStamp
	err := walkTree(ctx, root, func(path string, info os.FileInfo) error {
		metadata := ""
		if filepath.Dir(path) == "." && (path == "Info.plist" || path == "Status.plist" || path == "Manifest.plist") {
			file, err := root.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
			if err != nil {
				return err
			}
			opened, err := file.Stat()
			if err != nil || !sameFileVersion(info, opened) {
				file.Close()
				return ErrChanged
			}
			metadata, err = boundedio.FileSHA256(ctx, file, opened.Size())
			if err == nil {
				var after os.FileInfo
				after, err = file.Stat()
				if err == nil && !sameFileVersion(opened, after) {
					err = ErrChanged
				}
			}
			closeErr := file.Close()
			if err != nil {
				return err
			}
			if closeErr != nil {
				return closeErr
			}
		}
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%d\x00%d\x00%s\x00%s", path, info.Size(), info.Mode(), info.ModTime().UnixNano(), fileIdentity(info), metadata)))
		for i := range stamp.Digest {
			stamp.Digest[i] ^= sum[i]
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
		if progress != nil {
			progress(stamp)
		}
		return nil
	})
	return stamp, err
}

func resolveCopyConcurrency(configured int, clone bool) int {
	if configured > 0 {
		if configured > 4 {
			return 4
		}
		return configured
	}
	if clone {
		return 2
	}
	return 1
}

type copyDirMeta struct {
	relPath string
	depth   int
	perm    fs.FileMode
	modTime time.Time
}

func pathDepth(rel string) int {
	if rel == "." || rel == "" {
		return 0
	}
	return strings.Count(rel, string(filepath.Separator)) + 1
}

func below(path, parent string) bool {
	rel, err := filepath.Rel(parent, path)
	return err == nil && (rel == "." || (!filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))))
}

// CopyTree 只创建新的目标。错误时留下未发布副本，由持有工作事务的调用方清理。
// 不使用硬链接；普通复制和克隆失败均不会改写来源。
func CopyTree(ctx context.Context, source, destination string, options CopyOptions) (CopyReport, error) {
	capFn := options.Capacity
	if capFn == nil {
		capFn = StorageCapacity
	}
	return copyTreeWith(ctx, source, destination, options, capFn, cloneFile)
}

const immutableFastMinFreeInodes uint64 = 262144

func copyTreeWith(ctx context.Context, source, destination string, options CopyOptions, capacity func(string) (Capacity, error), cloneFile func(*os.File, *os.File) error) (report CopyReport, retErr error) {
	report = CopyReport{Mode: "copy", Phase: "scanning"}
	var reportMu sync.Mutex
	var progressMu sync.Mutex
	var fallbackMu sync.Mutex
	var emitSeq uint64
	var lastEmittedSeq uint64
	copiedFallback := false
	lastAt, lastBytes := time.Time{}, int64(0)
	// 在释放 reportMu 后再在独立 progressMu 下按递增序号执行外部回调，既避免阻塞其他 worker，又保证并发回调单调不乱序。
	notifyProgress := func(snap CopyReport, seq uint64) {
		if options.Progress == nil {
			return
		}
		progressMu.Lock()
		if seq > lastEmittedSeq {
			lastEmittedSeq = seq
			options.Progress(snap)
		}
		progressMu.Unlock()
	}
	snapshotForEmitLocked := func(force bool) (CopyReport, uint64, bool) {
		if options.Progress == nil {
			return CopyReport{}, 0, false
		}
		now := time.Now()
		if !force && now.Sub(lastAt) < 250*time.Millisecond && report.Bytes-lastBytes < 16<<20 {
			return CopyReport{}, 0, false
		}
		lastAt, lastBytes = now, report.Bytes
		emitSeq++
		return report, emitSeq, true
	}
	emit := func(force bool) {
		reportMu.Lock()
		snap, seq, ok := snapshotForEmitLocked(force)
		reportMu.Unlock()
		if ok {
			notifyProgress(snap, seq)
		}
	}
	defer func() {
		reportMu.Lock()
		report.Phase = "completed"
		if retErr != nil {
			report.Phase = "failed"
			if errors.Is(retErr, context.Canceled) || errors.Is(retErr, context.DeadlineExceeded) {
				report.Phase = "cancelled"
			}
		}
		snap, seq, ok := snapshotForEmitLocked(true)
		reportMu.Unlock()
		if ok {
			notifyProgress(snap, seq)
		}
	}()
	emit(true)
	if err := ctx.Err(); err != nil {
		return report, err
	}
	srcPath, err := filepath.EvalSymlinks(source)
	if err != nil {
		return report, err
	}
	srcPath, err = filepath.Abs(srcPath)
	if err != nil {
		return report, err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(destination))
	if err != nil {
		return report, err
	}
	parent, err = filepath.Abs(parent)
	if err != nil {
		return report, err
	}
	dstPath := filepath.Join(parent, filepath.Base(destination))
	if below(dstPath, srcPath) || below(srcPath, dstPath) {
		return report, ErrUnsafe
	}
	src, err := openSafeRoot(source)
	if err != nil {
		return report, err
	}
	defer src.Close()

	reserve := options.ReserveBytes
	if reserve == 0 {
		reserve = 16 << 20
	}
	cap, err := capacity(parent)
	if err != nil {
		return report, err
	}
	knownSourceBytes := options.ImmutableSource != nil && options.ImmutableSource.BytesKnown && options.ImmutableSource.Bytes >= 0
	immutableFast := knownSourceBytes
	// 若卷剩余 inode 偏紧（如固定 inode 表的 ext4），自动回退到精确计数扫描路径，避免拷贝中途耗尽 inode；
	// 动态分配 inode 的卷（如 Linux Btrfs 返回 InodesKnown=false）保持快路径，容量不足由备前延后 GC 兜底重试。
	if immutableFast && cap.InodesKnown && cap.Inodes < immutableFastMinFreeInodes {
		immutableFast = false
	}
	var before treeStamp
	var entries uint64
	if immutableFast {
		reportMu.Lock()
		report.TotalBytes, report.TotalsKnown = options.ImmutableSource.Bytes, true
		reportMu.Unlock()
	} else {
		before, err = copyStampTreeProgress(ctx, src, func(st treeStamp) {
			reportMu.Lock()
			report.ScannedFiles = st.Files
			snap, seq, ok := snapshotForEmitLocked(false)
			reportMu.Unlock()
			if ok {
				notifyProgress(snap, seq)
			}
		})
		if err != nil {
			return report, err
		}
		if knownSourceBytes && before.Bytes != options.ImmutableSource.Bytes {
			return report, ErrChanged
		}
		reportMu.Lock()
		report.TotalBytes, report.TotalFiles, report.TotalsKnown = before.Bytes, before.Files, true
		reportMu.Unlock()
		entries = uint64(before.Files + before.Directories)
	}
	// 先仅检查探测与目录所需余量；克隆能力确认前不按整份逻辑大小拒绝。
	if err = checkCapacity(cap, 0, entries, reserve); err != nil {
		return report, err
	}
	if err = os.Mkdir(dstPath, 0700); err != nil {
		return report, err
	}
	dst, err := openSafeRoot(dstPath)
	if err != nil {
		return report, err
	}
	defer dst.Close()
	clone := false
	if options.PreferClone || options.RequireClone {
		clone, err = probeCloneWith(dst, cloneFile, dst.Remove)
		if err != nil {
			return report, err
		}
		if options.RequireClone && !clone {
			return report, ErrCloneRequired
		}
	}
	var needed uint64
	if immutableFast {
		needed = uint64(options.ImmutableSource.Bytes)
		if clone {
			// 按 Bytes/40 估算元数据与目录项开销（50 GiB 约 1.25 GiB，钳位在 [4 KiB, 512 MiB]）。
			needed = uint64(options.ImmutableSource.Bytes) / 40
			if needed < 4096 {
				needed = 4096
			}
			if needed > 512<<20 {
				needed = 512 << 20
			}
		}
	} else {
		needed = uint64(before.Bytes)
		if clone {
			// 为新目录项、共享块引用和后续写入留余量；实际配额仍由写入错误确认。
			needed = saturatedProduct(entries, 4096)
		}
	}
	cap, err = capacity(parent)
	if err != nil {
		return report, err
	}
	if err = checkCapacity(cap, needed, entries, reserve); err != nil {
		return report, err
	}

	const inodeSafetyReserve uint64 = 32
	trackInodes := immutableFast && cap.InodesKnown
	var inodeMu sync.Mutex
	var inodeBudget uint64
	if trackInodes && cap.Inodes > inodeSafetyReserve {
		inodeBudget = cap.Inodes - inodeSafetyReserve
	}
	var inodeSinceRefresh uint64
	consumeInode := func() error {
		if !trackInodes {
			return nil
		}
		inodeMu.Lock()
		defer inodeMu.Unlock()
		if inodeBudget == 0 {
			return ErrCapacity
		}
		refreshEvery := uint64(1024)
		if inodeBudget <= 128 {
			refreshEvery = 1
		} else if inodeBudget <= 1024 {
			refreshEvery = 16
		}
		if inodeSinceRefresh >= refreshEvery {
			fresh, capErr := capacity(parent)
			if capErr != nil {
				return capErr
			}
			inodeSinceRefresh = 0
			if fresh.InodesKnown {
				var freshBudget uint64
				if fresh.Inodes > inodeSafetyReserve {
					freshBudget = fresh.Inodes - inodeSafetyReserve
				}
				if freshBudget < inodeBudget {
					inodeBudget = freshBudget
				}
				if inodeBudget == 0 {
					return ErrCapacity
				}
			}
		}
		inodeBudget--
		inodeSinceRefresh++
		return nil
	}

	reportMu.Lock()
	report.Phase = "copying"
	reportMu.Unlock()
	emit(true)

	workers := resolveCopyConcurrency(options.Concurrency, clone)

	var dirs []copyDirMeta
	recordDir := func(rel string, info os.FileInfo) {
		reportMu.Lock()
		dirs = append(dirs, copyDirMeta{relPath: rel, depth: pathDepth(rel), perm: info.Mode().Perm(), modTime: info.ModTime()})
		reportMu.Unlock()
	}

	copySingleFile := func(wctx context.Context, srcDir, dstDir *os.Root, name string, info os.FileInfo, buffer []byte) error {
		in, err := srcDir.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		defer in.Close()
		initial, err := in.Stat()
		if err != nil || !sameFileVersion(info, initial) {
			return ErrChanged
		}
		if initial.Size() < 0 {
			return ErrCapacity
		}
		if err := consumeInode(); err != nil {
			return err
		}
		out, err := dstDir.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
		if err != nil {
			return err
		}
		defer out.Close()
		cloned := false
		if clone {
			err = cloneFile(out, in)
			cloned = err == nil
			if err != nil {
				if options.RequireClone {
					if isCloneUnsupportedError(err) {
						return errors.Join(ErrCloneRequired, err)
					}
					return err
				}
				if err = out.Truncate(0); err != nil {
					return err
				}
				if _, err = out.Seek(0, 0); err != nil {
					return err
				}
			}
		}
		if !cloned {
			if options.RequireClone {
				return ErrCloneRequired
			}
			// 并发克隆回退到普通物理拷贝时串行化容量检查与写入，防止多 worker 重复消费同一份剩余空间。
			if clone && workers > 1 {
				fallbackMu.Lock()
				defer fallbackMu.Unlock()
			}
			if clone {
				// 单文件可能跨存储或不支持克隆；回退复制前重新按实际文件大小检查。
				available, err := capacity(parent)
				if err != nil {
					return err
				}
				if err = checkCapacity(available, uint64(info.Size()), 0, reserve); err != nil {
					return err
				}
			}
			var overflowErr error
			writer := copyProgressWriter{out: out, advance: func(n int) {
				reportMu.Lock()
				copiedFallback = true
				if int64(n) > math.MaxInt64-report.Bytes {
					overflowErr = ErrCapacity
				} else {
					report.Bytes += int64(n)
				}
				if report.ClonedFiles > 0 {
					report.Mode = "mixed"
				} else {
					report.Mode = "copy"
				}
				snap, seq, ok := snapshotForEmitLocked(false)
				reportMu.Unlock()
				if ok {
					notifyProgress(snap, seq)
				}
			}}
			if err = copyBytes(wctx, writer, in, buffer); err != nil {
				return err
			}
			if overflowErr != nil {
				return overflowErr
			}
		}
		final, err := in.Stat()
		if err != nil || !sameFileVersion(initial, final) {
			return ErrChanged
		}
		output, err := out.Stat()
		if err != nil {
			return err
		}
		if output.Size() != info.Size() {
			return io.ErrUnexpectedEOF
		}
		if output.Mode().Perm() != info.Mode().Perm() {
			if err = out.Chmod(info.Mode().Perm()); err != nil {
				return err
			}
		}
		if err = setFileTime(out, info.ModTime()); err != nil {
			return err
		}
		if err = out.Close(); err != nil {
			return err
		}
		alloc := allocatedBytes(output)
		reportMu.Lock()
		if cloned && info.Size() > math.MaxInt64-report.Bytes {
			reportMu.Unlock()
			return ErrCapacity
		}
		report.Files++
		report.AllocatedBytes += alloc
		if cloned {
			report.Bytes += info.Size()
			report.ClonedFiles++
		} else {
			copiedFallback = true
		}
		if !copiedFallback && report.ClonedFiles == report.Files {
			report.Mode = "clone"
		} else if report.ClonedFiles > 0 {
			report.Mode = "mixed"
		} else {
			report.Mode = "copy"
		}
		snap, seq, ok := snapshotForEmitLocked(false)
		reportMu.Unlock()
		if ok {
			notifyProgress(snap, seq)
		}
		return nil
	}

	type pendingSubDir struct {
		name     string
		childRel string
		info     os.FileInfo
	}

	// walkSubtree 使用单级目录 *os.Root，避免每文件重复解析多级相对路径；
	// 递归进入子目录前关闭当前目录枚举 FD，控制并发深目录树下的 FD 峰值，并核对父目录 Lstat 的 SameFile。
	var walkSubtree func(wctx context.Context, srcDir, dstDir *os.Root, relDir string, expect os.FileInfo, depth int, buffer []byte) error
	walkSubtree = func(wctx context.Context, srcDir, dstDir *os.Root, relDir string, expect os.FileInfo, depth int, buffer []byte) error {
		if err := wctx.Err(); err != nil {
			return err
		}
		if depth > 128 {
			return ErrUnsafe
		}
		dirInfo, err := srcDir.Lstat(".")
		if err != nil {
			return err
		}
		if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
			return ErrUnsafe
		}
		if expect != nil && !os.SameFile(expect, dirInfo) {
			return ErrChanged
		}
		recordDir(relDir, dirInfo)
		df, err := srcDir.OpenFile(".", os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		actual, err := df.Stat()
		if err != nil || !os.SameFile(dirInfo, actual) || !actual.IsDir() {
			df.Close()
			return ErrChanged
		}
		var subDirs []pendingSubDir
		for {
			entries, readErr := df.ReadDir(256)
			for _, entry := range entries {
				if err := wctx.Err(); err != nil {
					df.Close()
					return err
				}
				name := entry.Name()
				if relDir == "." && !originalEntry(name) {
					continue
				}
				if depth+1 > 128 {
					df.Close()
					return ErrUnsafe
				}
				info, err := srcDir.Lstat(name)
				if err != nil {
					df.Close()
					return err
				}
				if info.Mode()&os.ModeSymlink != 0 || (!info.IsDir() && !info.Mode().IsRegular()) {
					df.Close()
					return ErrUnsafe
				}
				childRel := name
				if relDir != "." {
					childRel = filepath.Join(relDir, name)
				}
				if info.IsDir() {
					if err := consumeInode(); err != nil {
						df.Close()
						return err
					}
					if err := dstDir.Mkdir(name, 0700); err != nil {
						df.Close()
						return err
					}
					subDirs = append(subDirs, pendingSubDir{name: name, childRel: childRel, info: info})
					continue
				}
				if err := copySingleFile(wctx, srcDir, dstDir, name, info, buffer); err != nil {
					df.Close()
					return err
				}
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				df.Close()
				return readErr
			}
		}
		if err := df.Close(); err != nil {
			return err
		}
		for _, sub := range subDirs {
			if err := wctx.Err(); err != nil {
				return err
			}
			childSrc, err := srcDir.OpenRoot(sub.name)
			if err != nil {
				return err
			}
			childDst, err := dstDir.OpenRoot(sub.name)
			if err != nil {
				childSrc.Close()
				return err
			}
			err = walkSubtree(wctx, childSrc, childDst, sub.childRel, sub.info, depth+1, buffer)
			childDst.Close()
			childSrc.Close()
			if err != nil {
				return err
			}
		}
		return nil
	}

	if workers <= 1 {
		buffer := make([]byte, 128<<10)
		err = walkSubtree(ctx, src, dst, ".", nil, 0, buffer)
	} else {
		// 根目录文件串行拷贝，顶级子目录（00..ff 等）按桶并发派发，互不争抢同目录 inode 锁。
		rootInfo, statErr := src.Lstat(".")
		if statErr != nil {
			return report, statErr
		}
		if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
			return report, ErrUnsafe
		}
		recordDir(".", rootInfo)
		rootFile, openErr := src.OpenFile(".", os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if openErr != nil {
			return report, openErr
		}
		actualRoot, actualErr := rootFile.Stat()
		if actualErr != nil || !os.SameFile(rootInfo, actualRoot) || !actualRoot.IsDir() {
			rootFile.Close()
			return report, ErrChanged
		}
		var topDirs []pendingSubDir
		rootBuf := make([]byte, 128<<10)
		for {
			batch, readErr := rootFile.ReadDir(256)
			for _, entry := range batch {
				if err = ctx.Err(); err != nil {
					rootFile.Close()
					return report, err
				}
				name := entry.Name()
				if !originalEntry(name) {
					continue
				}
				info, err := src.Lstat(name)
				if err != nil {
					rootFile.Close()
					return report, err
				}
				if info.Mode()&os.ModeSymlink != 0 || (!info.IsDir() && !info.Mode().IsRegular()) {
					rootFile.Close()
					return report, ErrUnsafe
				}
				if info.IsDir() {
					if err := consumeInode(); err != nil {
						rootFile.Close()
						return report, err
					}
					if err := dst.Mkdir(name, 0700); err != nil {
						rootFile.Close()
						return report, err
					}
					topDirs = append(topDirs, pendingSubDir{name: name, childRel: name, info: info})
					continue
				}
				if err := copySingleFile(ctx, src, dst, name, info, rootBuf); err != nil {
					rootFile.Close()
					return report, err
				}
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				rootFile.Close()
				return report, readErr
			}
		}
		rootFile.Close()

		if len(topDirs) > 0 {
			workCtx, cancelWork := context.WithCancel(ctx)
			defer cancelWork()
			jobs := make(chan pendingSubDir)
			var firstErr error
			var errOnce sync.Once
			recordErr := func(e error) {
				if e == nil {
					return
				}
				errOnce.Do(func() {
					firstErr = e
					cancelWork()
				})
			}
			var wg sync.WaitGroup
			for i := 0; i < workers; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					buf := make([]byte, 128<<10)
					for item := range jobs {
						if workCtx.Err() != nil {
							continue
						}
						childSrc, openErr := src.OpenRoot(item.name)
						if openErr != nil {
							recordErr(openErr)
							continue
						}
						childDst, openErr := dst.OpenRoot(item.name)
						if openErr != nil {
							childSrc.Close()
							recordErr(openErr)
							continue
						}
						e := walkSubtree(workCtx, childSrc, childDst, item.childRel, item.info, 1, buf)
						childDst.Close()
						childSrc.Close()
						if e != nil {
							recordErr(e)
						}
					}
				}()
			}
		dispatchLoop:
			for _, item := range topDirs {
				select {
				case <-workCtx.Done():
					break dispatchLoop
				case jobs <- item:
				}
			}
			close(jobs)
			wg.Wait()
			err = firstErr
			if err == nil {
				err = ctx.Err()
			}
		}
	}
	if err != nil {
		return report, err
	}
	if knownSourceBytes && report.Bytes != options.ImmutableSource.Bytes {
		return report, ErrChanged
	}
	if trackInodes {
		finalCap, capErr := capacity(parent)
		if capErr != nil {
			return report, capErr
		}
		if finalCap.InodesKnown && finalCap.Inodes < inodeSafetyReserve {
			return report, ErrCapacity
		}
	}
	if !immutableFast {
		reportMu.Lock()
		report.Phase, report.ScannedFiles = "verifying", 0
		snap, seq, ok := snapshotForEmitLocked(true)
		reportMu.Unlock()
		if ok {
			notifyProgress(snap, seq)
		}
		after, err := copyStampTreeProgress(ctx, src, func(st treeStamp) {
			reportMu.Lock()
			report.ScannedFiles = st.Files
			snap, seq, ok := snapshotForEmitLocked(false)
			reportMu.Unlock()
			if ok {
				notifyProgress(snap, seq)
			}
		})
		if err != nil {
			return report, err
		}
		if before != after {
			return report, ErrChanged
		}
	}
	// 子目录完成后按深度从深到浅一次性恢复目录权限与时间，避免再次遍历数十万普通文件。
	sort.Slice(dirs, func(i, j int) bool {
		if dirs[i].depth != dirs[j].depth {
			return dirs[i].depth > dirs[j].depth
		}
		return dirs[i].relPath > dirs[j].relPath
	})
	for _, d := range dirs {
		if err = ctx.Err(); err != nil {
			return report, err
		}
		f, openErr := dst.OpenFile(d.relPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if openErr != nil {
			return report, openErr
		}
		perm := d.perm
		if options.EnsureWritableDirs {
			perm |= 0700
		}
		if chmodErr := f.Chmod(perm); chmodErr != nil {
			f.Close()
			return report, chmodErr
		}
		timeErr := setFileTime(f, d.modTime)
		closeErr := f.Close()
		if timeErr != nil {
			return report, timeErr
		}
		if closeErr != nil {
			return report, closeErr
		}
	}
	if report.ClonedFiles == report.Files && report.Files > 0 {
		report.Mode = "clone"
	} else if report.ClonedFiles > 0 {
		report.Mode = "mixed"
	}
	return report, nil
}

type copyProgressWriter struct {
	out     io.Writer
	advance func(int)
}

func (w copyProgressWriter) Write(p []byte) (int, error) {
	n, err := w.out.Write(p)
	if n > 0 {
		w.advance(n)
	}
	return n, err
}
func sameFileVersion(a, b os.FileInfo) bool {
	return a != nil && b != nil && a.Mode().IsRegular() && b.Mode().IsRegular() && os.SameFile(a, b) && a.Size() == b.Size() && a.Mode() == b.Mode() && a.ModTime() == b.ModTime() && fileIdentity(a) == fileIdentity(b)
}
func copyBytes(ctx context.Context, out io.Writer, in io.Reader, buffer []byte) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := in.Read(buffer)
		if n > 0 {
			written, e := out.Write(buffer[:n])
			if e != nil {
				return e
			}
			if written != n {
				return io.ErrShortWrite
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
func checkCapacity(c Capacity, bytes, inodes, reserve uint64) error {
	if bytes > math.MaxUint64-reserve {
		return ErrCapacity
	}
	if c.BytesKnown && c.Bytes < bytes+reserve {
		return ErrCapacity
	}
	if c.InodesKnown && (inodes > math.MaxUint64-32 || c.Inodes < inodes+32) {
		return ErrCapacity
	}
	return nil
}

// SupportsClone 在目标目录执行隔离探针，确认底层文件系统是否支持安全的独立块克隆（Reflink）。
func SupportsClone(dir string) (bool, error) {
	root, err := openSafeRoot(dir)
	if err != nil {
		return false, err
	}
	defer root.Close()
	return probeClone(root)
}

func isCloneUnsupportedError(err error) bool {
	return errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.ENOTTY) ||
		errors.Is(err, syscall.EINVAL) ||
		errors.Is(err, syscall.EXDEV) ||
		errors.Is(err, syscall.ENOSYS) ||
		errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.EACCES)
}

// probeClone 在实际目标目录创建探针，确认改写、截断和删除后的源字节不变。
func probeClone(root *os.Root) (bool, error) { return probeCloneWith(root, cloneFile, root.Remove) }
func probeCloneWith(root *os.Root, clone func(*os.File, *os.File) error, remove func(string) error) (supported bool, retErr error) {
	id, err := NewID()
	if err != nil {
		return false, err
	}
	a, b := ".atomic-clone-probe-"+id, ".atomic-clone-copy-"+id
	source, err := root.OpenFile(a, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return false, err
	}
	defer func() {
		retErr = errors.Join(retErr, source.Close())
		if e := remove(a); e != nil && !errors.Is(e, os.ErrNotExist) {
			retErr = errors.Join(retErr, e)
		}
	}()
	target, err := root.OpenFile(b, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return false, err
	}
	targetClosed := false
	defer func() {
		if !targetClosed {
			retErr = errors.Join(retErr, target.Close())
		}
		if e := remove(b); e != nil && !errors.Is(e, os.ErrNotExist) {
			retErr = errors.Join(retErr, e)
		}
	}()
	content := strings.Repeat("isolation-test", 512)
	if _, err = source.WriteString(content); err != nil {
		return false, err
	}
	if err = clone(target, source); err != nil {
		if isCloneUnsupportedError(err) {
			return false, nil
		}
		return false, err
	}
	if _, err = target.WriteAt([]byte("changed"), 0); err != nil {
		return false, err
	}
	if err = target.Truncate(8); err != nil {
		return false, err
	}
	targetClosed = true
	if err = target.Close(); err != nil {
		return false, err
	}
	if err = remove(b); err != nil {
		return false, err
	}
	got := make([]byte, len(content))
	if _, err = source.ReadAt(got, 0); err != nil {
		return false, err
	}
	if string(got) != content {
		return false, ErrUnsafe
	}
	return true, nil
}

// syncTree 对提交数据刷盘，不忽略应用产物，也不接受链接或特殊文件。
func syncTree(ctx context.Context, root *os.Root) error {
	base, err := root.Open(".")
	if err != nil {
		return err
	}
	baseMount, err := mountIdentity(base)
	base.Close()
	if err != nil {
		return err
	}
	// 此处根目录是对象容器，UDID 目录才对应复制和摘要扫描的深度零。
	return walkTreeDepth(ctx, root, -1, func(path string, info fs.FileInfo) error {
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || (!info.IsDir() && stat.Nlink != 1) {
			return ErrUnsafe
		}
		f, err := root.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		actual, err := f.Stat()
		if err != nil || !os.SameFile(info, actual) {
			return ErrChanged
		}
		mount, err := mountIdentity(f)
		if err != nil {
			return err
		}
		if mount != baseMount {
			return ErrUnsafe
		}
		return f.Sync()
	})
}
