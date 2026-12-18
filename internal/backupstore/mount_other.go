//go:build !linux

package backupstore

import (
	"fmt"
	"os"
	"syscall"
)

var mountIdentityFileHook func(*os.File) (string, error)

func mountIdentity(file *os.File) (string, error) {
	if hook := mountIdentityFileHook; hook != nil {
		return hook(file)
	}
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", ErrUnsafe
	}
	return fmt.Sprint(stat.Dev), nil
}
