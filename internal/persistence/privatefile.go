package persistence

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

var currentEUID = os.Geteuid

// PathAudit 记录对目录或文件的纯只读审计元数据，便于启动期输出精准修复指引。
type PathAudit struct {
	Path       string
	Exists     bool
	IsDir      bool
	Mode       os.FileMode
	UID        int
	GID        int
	OwnerKnown bool
}

func fileOwnerIDs(info os.FileInfo) (uid, gid int, ok bool) {
	if info == nil {
		return -1, -1, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return -1, -1, false
	}
	return int(st.Uid), int(st.Gid), true
}

func auditFromInfo(path string, info os.FileInfo) PathAudit {
	uid, gid, ok := fileOwnerIDs(info)
	return PathAudit{
		Path:       path,
		Exists:     true,
		IsDir:      info.IsDir(),
		Mode:       info.Mode(),
		UID:        uid,
		GID:        gid,
		OwnerKnown: ok,
	}
}

// AuditPrivateDirectory 对专用配置/状态目录执行纯只读审计，绝不创建目录或修改权限。
// 目标不存在时返回 Exists=false, err=nil；若为符号链接、非目录、不可读、异主 sticky 目录，
// 或在非 root 运行时由其他 UID 拥有，均返回明确错误。
func AuditPrivateDirectory(path string) (PathAudit, error) {
	path = filepath.Clean(path)
	audit := PathAudit{Path: path, UID: -1, GID: -1}
	if !filepath.IsAbs(path) || path == string(filepath.Separator) {
		return audit, errors.New("configuration directory must be a dedicated absolute path, not the filesystem root")
	}
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return audit, nil
		}
		return audit, fmt.Errorf("inspect configuration directory %s: %w", path, err)
	}
	audit = auditFromInfo(path, info)
	if info.Mode()&os.ModeSymlink != 0 {
		return audit, fmt.Errorf("configuration directory %s must not be a symlink", path)
	}
	if !info.IsDir() {
		return audit, fmt.Errorf("configuration path %s must be a directory (mode=%s)", path, info.Mode().Type().String())
	}
	euid := currentEUID()
	if info.Mode()&os.ModeSticky != 0 && audit.OwnerKnown && audit.UID != euid {
		return audit, fmt.Errorf("configuration directory %s is a sticky directory owned by uid %d (current euid %d)", path, audit.UID, euid)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return audit, fmt.Errorf("open configuration directory %s: %w", path, err)
	}
	statInfo, statErr := f.Stat()
	var listErr error
	if statErr == nil {
		_, listErr = f.Readdirnames(1)
		if errors.Is(listErr, io.EOF) {
			listErr = nil
		}
	}
	closeErr := f.Close()
	if statErr != nil {
		return audit, fmt.Errorf("stat configuration directory %s: %w", path, statErr)
	}
	if !os.SameFile(info, statInfo) || !statInfo.IsDir() {
		return audit, fmt.Errorf("configuration directory %s changed during audit", path)
	}
	if listErr != nil {
		return audit, fmt.Errorf("read configuration directory %s: %w", path, listErr)
	}
	if closeErr != nil {
		return audit, fmt.Errorf("close configuration directory %s: %w", path, closeErr)
	}
	if euid != 0 && audit.OwnerKnown && audit.UID != euid {
		return audit, fmt.Errorf("configuration directory %s is owned by uid %d (mode %#o), expected current euid %d", path, audit.UID, audit.Mode.Perm(), euid)
	}
	return audit, nil
}

// AuditPrivateFile 对应用托管的私密配置文件执行纯只读审计，绝不修改磁盘权限。
// 目标不存在时返回 Exists=false, err=nil；若为符号链接、非普通文件、不可读，或在非 root 运行时
// 属主与当前 EUID 不一致，均返回错误。
func AuditPrivateFile(path string) (PathAudit, error) {
	audit, err := AuditReadableFile(path)
	if err != nil || !audit.Exists {
		return audit, err
	}
	euid := currentEUID()
	if euid != 0 && audit.OwnerKnown && audit.UID != euid {
		return audit, fmt.Errorf("managed file %s is owned by uid %d (mode %#o), expected current euid %d", audit.Path, audit.UID, audit.Mode.Perm(), euid)
	}
	return audit, nil
}

// AuditReadableFile 对只读文件（含显式配置的外部 :ro 0444 凭据）执行纯只读审计。
// 不检查单文件挂载点、不要求写权限或属主匹配、不调用 chmod。
// 目标不存在时返回 Exists=false, err=nil。
func AuditReadableFile(path string) (PathAudit, error) {
	path = filepath.Clean(path)
	audit := PathAudit{Path: path, UID: -1, GID: -1}
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return audit, nil
		}
		return audit, fmt.Errorf("inspect file %s: %w", path, err)
	}
	audit = auditFromInfo(path, info)
	if info.Mode()&os.ModeSymlink != 0 {
		return audit, fmt.Errorf("file %s must not be a symlink", path)
	}
	if !info.Mode().IsRegular() {
		return audit, fmt.Errorf("file %s must be a regular file (mode=%s)", path, info.Mode().Type().String())
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return audit, fmt.Errorf("open file %s for reading: %w", path, err)
	}
	statInfo, statErr := f.Stat()
	closeErr := f.Close()
	if statErr != nil {
		return audit, fmt.Errorf("stat file %s: %w", path, statErr)
	}
	if !os.SameFile(info, statInfo) || !statInfo.Mode().IsRegular() {
		return audit, fmt.Errorf("file %s changed during audit", path)
	}
	if closeErr != nil {
		return audit, fmt.Errorf("close file %s: %w", path, closeErr)
	}
	return audit, nil
}

// PrepareConfigsRoot 仅在只读启动审计通过后调用一次：确保专用配置根目录严格为 0700，
// 并经 os.OpenRoot 做最小非持久化写探针，提前拦截 :ro 挂载或无写权限卷。
func PrepareConfigsRoot(path string) error {
	if err := EnsurePrivateDirectory(path); err != nil {
		return err
	}
	root, err := os.OpenRoot(filepath.Clean(path))
	if err != nil {
		return fmt.Errorf("open configuration root %s: %w", path, err)
	}
	defer root.Close()

	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return fmt.Errorf("generate configuration write probe name: %w", err)
	}
	probeName := ".iosbk-preflight-" + hex.EncodeToString(suffix[:])
	f, err := root.OpenFile(probeName, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("configuration directory %s is not writable: %w", path, err)
	}
	closeErr := f.Close()
	removeErr := root.Remove(probeName)
	if closeErr != nil {
		return fmt.Errorf("close configuration write probe: %w", closeErr)
	}
	if removeErr != nil {
		return fmt.Errorf("remove configuration write probe: %w", removeErr)
	}
	return nil
}

// EnsurePrivateDirectory 只收紧专用配置目录自身，不递归修改用户数据。
// 最后一级不得是符号链接或异主 sticky 目录；打开后通过描述符设置 0700 权限，避免跟随替换后的路径。
func EnsurePrivateDirectory(path string) error {
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) || filepath.Clean(path) == string(filepath.Separator) {
		return errors.New("configuration directory must be a dedicated absolute path, not the filesystem root")
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("open configuration directory (symlinks are not allowed): %s", path)
		}
		if !info.IsDir() {
			return errors.New("configuration path must be a directory")
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(path, 0700); err != nil {
			return fmt.Errorf("create configuration directory: %w", err)
		}
	} else {
		return fmt.Errorf("inspect configuration directory: %w", err)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("open configuration directory (symlinks are not allowed): %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("configuration path must be a directory")
	}
	uid, _, ownerKnown := fileOwnerIDs(info)
	euid := currentEUID()
	if info.Mode()&os.ModeSticky != 0 && ownerKnown && uid != euid {
		return fmt.Errorf("configuration directory %s is a sticky directory owned by uid %d (current euid %d)", path, uid, euid)
	}
	if info.Mode().Perm() == 0o700 && info.Mode()&(os.ModeSticky|os.ModeSetuid|os.ModeSetgid) == 0 && ownerKnown && uid == euid {
		return nil
	}
	if err := f.Chmod(0700); err != nil {
		return fmt.Errorf("set configuration directory permissions: %w", err)
	}
	return nil
}

// ReadSecretFile 拒绝符号链接和特殊文件，限长读取。private 用于本实例
// 管理的文件；外部只读挂载的凭据不修改权限。O_NONBLOCK 防止 FIFO 阻塞启动。
func ReadSecretFile(path string, limit int64, private bool) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("secret file must be a regular file, not a symlink or special file")
	}
	if private {
		uid, _, ownerKnown := fileOwnerIDs(info)
		alreadyPrivate := info.Mode().Perm() == 0o600 &&
			info.Mode()&(os.ModeSticky|os.ModeSetuid|os.ModeSetgid) == 0 &&
			ownerKnown && uid == currentEUID()
		if !alreadyPrivate {
			if err := f.Chmod(0600); err != nil {
				return nil, fmt.Errorf("set secret file permissions: %w", err)
			}
		}
	}
	if info.Size() > limit {
		return nil, fmt.Errorf("secret file exceeds the size limit of %d bytes", limit)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("secret file exceeds the size limit of %d bytes", limit)
	}
	return data, nil
}

// CreatePrivateFile 将完整、已刷盘的文件以硬链接原子发布。目标已存在时返回
// false，不覆盖并发初始化的赢家。中断只会留下不可用的临时文件或完整目标。
func CreatePrivateFile(path string, data []byte) (bool, error) {
	dir := filepath.Dir(path)
	if err := EnsurePrivateDirectory(dir); err != nil {
		return false, err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := f.Chmod(0600); err != nil {
		return false, err
	}
	if _, err := f.Write(data); err != nil {
		return false, err
	}
	if err := f.Sync(); err != nil {
		return false, err
	}
	if err := f.Close(); err != nil {
		return false, err
	}
	if err := os.Link(f.Name(), path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		return false, fmt.Errorf("publish secret file (the filesystem must support hard links): %w", err)
	}
	directory, err := os.Open(dir)
	if err != nil {
		return true, err
	}
	defer directory.Close()
	if err := directory.Sync(); err != nil {
		return true, err
	}
	return true, nil
}
