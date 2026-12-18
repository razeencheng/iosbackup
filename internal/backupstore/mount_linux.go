//go:build linux

package backupstore

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

var mountIdentityFileHook func(*os.File) (string, error)

// mnt_id 区分同一设备上的 bind mount，也不把 overlayfs 的文件设备号差异当成跨挂载。
// 仅对已打开的目录或文件 FD 读取 /proc/self/fdinfo/<fd>，绝不退回 st_dev。
func mountIdentity(file *os.File) (string, error) {
	if hook := mountIdentityFileHook; hook != nil {
		return hook(file)
	}
	raw, err := file.SyscallConn()
	if err != nil {
		return "", err
	}
	var mountID string
	var innerErr error
	ctrlErr := raw.Control(func(fd uintptr) {
		mountID, innerErr = fdinfoMountID(int(fd))
	})
	if ctrlErr != nil {
		return "", ctrlErr
	}
	return mountID, innerErr
}

func fdinfoMountID(fd int) (string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", fd))
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "mnt_id:" {
			id, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil || id == 0 {
				return "", ErrUnsafe
			}
			return fields[1], nil
		}
	}
	return "", ErrUnsafe
}
