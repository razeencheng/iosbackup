//go:build unix

package connector

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

var (
	bridgeGeteuid = os.Geteuid
	bridgeChmod   = os.Chmod
)

func prepareBridgeSocketPath(socketPath string) error {
	cleanPath := filepath.Clean(socketPath)
	if !filepath.IsAbs(cleanPath) || cleanPath == string(filepath.Separator) {
		return fmt.Errorf("bridge socket path must be a dedicated absolute path: %q", socketPath)
	}
	dir := filepath.Dir(cleanPath)
	if dir == string(filepath.Separator) {
		return fmt.Errorf("bridge socket directory must not be filesystem root: %q", socketPath)
	}
	if err := preparePrivateBridgeDir(dir); err != nil {
		return err
	}
	info, err := os.Lstat(cleanPath)
	if err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("refusing to remove non-socket path at bridge socket %s (mode=%s)", cleanPath, info.Mode().Type().String())
		}
		if err := os.Remove(cleanPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove stale bridge socket: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect bridge socket path: %w", err)
	}
	return nil
}

func preparePrivateBridgeDir(dir string) error {
	dir = filepath.Clean(dir)
	if info, err := os.Lstat(dir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("bridge socket directory must not be a symlink: %s", dir)
		}
		if !info.IsDir() {
			return fmt.Errorf("bridge socket parent path is not a directory: %s", dir)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create bridge socket directory: %w", err)
		}
	} else {
		return fmt.Errorf("inspect bridge socket directory: %w", err)
	}

	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("open bridge socket directory (symlinks are not allowed): %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat bridge socket directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("bridge socket parent path is not a directory: %s", dir)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot verify owner of bridge socket directory: %s", dir)
	}
	euid := bridgeGeteuid()
	if int(st.Uid) != euid {
		return fmt.Errorf("bridge socket directory %s is owned by uid %d, expected current euid %d", dir, st.Uid, euid)
	}
	if info.Mode().Perm() != 0o700 || info.Mode()&(os.ModeSticky|os.ModeSetuid|os.ModeSetgid) != 0 {
		if err := f.Chmod(0o700); err != nil {
			return fmt.Errorf("set bridge socket directory permissions to 0700: %w", err)
		}
	}
	return nil
}

func secureBridgeSocketFile(socketPath string) error {
	info, err := os.Lstat(socketPath)
	if err != nil {
		return fmt.Errorf("stat bridge socket: %w", err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("bridge socket path is not a unix socket: %s", socketPath)
	}
	if err := bridgeChmod(socketPath, 0o600); err != nil {
		return fmt.Errorf("set bridge socket permissions to 0600: %w", err)
	}
	return nil
}
