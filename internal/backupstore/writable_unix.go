//go:build unix

package backupstore

import "syscall"

const (
	unixAccessROK = 0x4
	unixAccessWOK = 0x2
	unixAccessXOK = 0x1
)

// probeDirWritable 对目录执行非破坏性内核读写遍历权限探测（R_OK|W_OK|X_OK=0x7），
// 不落盘、不修改 mtime，可准确捕获缺少写/遍历/读权限（如 0500/0600/0300）及只读挂载 EROFS。
func probeDirWritable(path string) error {
	return syscall.Access(path, unixAccessROK|unixAccessWOK|unixAccessXOK)
}
