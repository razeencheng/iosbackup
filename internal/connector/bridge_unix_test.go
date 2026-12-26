//go:build unix

package connector

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func shortBridgeTestDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "iosbk-br-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestBridgePermissionsAcrossConnectDisconnectReconnect(t *testing.T) {
	base := shortBridgeTestDir(t)
	parent := filepath.Join(base, "iosbk-remote")
	sock := filepath.Join(parent, "usbmuxd-remote")

	// 首次建连前 socket 不存在。
	if _, err := os.Lstat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket must not exist before Start: %v", err)
	}

	b1 := NewBridge(sock)
	if err := b1.Start(); err != nil {
		t.Fatalf("first Bridge.Start: %v", err)
	}
	parentInfo, err := os.Lstat(parent)
	if err != nil || parentInfo.Mode().Perm() != 0o700 {
		t.Fatalf("parent dir perm = %v err=%v, want 0700", parentInfo, err)
	}
	sockInfo, err := os.Lstat(sock)
	if err != nil || sockInfo.Mode()&os.ModeSocket == 0 || sockInfo.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode = %v err=%v, want socket 0600", sockInfo, err)
	}
	if conn, err := net.DialTimeout("unix", sock, time.Second); err != nil {
		t.Fatalf("dial first bridge socket: %v", err)
	} else {
		_ = conn.Close()
	}

	// 断连后清理 socket 文件。
	if err := b1.Close(); err != nil {
		t.Fatalf("first Bridge.Close: %v", err)
	}
	if _, err := os.Lstat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket must be removed after Close: %v", err)
	}

	// 模拟父目录权限变松（0755），重连后必须重新收紧到 0700 且 socket 为 0600。
	if err := os.Chmod(parent, 0o755); err != nil {
		t.Fatal(err)
	}
	b2 := NewBridge(sock)
	if err := b2.Start(); err != nil {
		t.Fatalf("second Bridge.Start: %v", err)
	}
	defer b2.Close()

	parentInfo, err = os.Lstat(parent)
	if err != nil || parentInfo.Mode().Perm() != 0o700 {
		t.Fatalf("parent dir perm after reconnect = %v err=%v, want 0700", parentInfo, err)
	}
	sockInfo, err = os.Lstat(sock)
	if err != nil || sockInfo.Mode()&os.ModeSocket == 0 || sockInfo.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode after reconnect = %v err=%v, want socket 0600", sockInfo, err)
	}
}

func TestBridgeRejectsSymlinkForeignOwnerNonSocketAndChmodError(t *testing.T) {
	t.Run("symlink parent rejected", func(t *testing.T) {
		base := shortBridgeTestDir(t)
		realDir := filepath.Join(base, "real")
		if err := os.Mkdir(realDir, 0o700); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(base, "link")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatal(err)
		}
		b := NewBridge(filepath.Join(linkDir, "sock"))
		if err := b.Start(); err == nil {
			_ = b.Close()
			t.Fatal("Bridge.Start must reject symlink parent directory")
		}
	})

	t.Run("foreign owner pre-created directory rejected", func(t *testing.T) {
		base := shortBridgeTestDir(t)
		parent := filepath.Join(base, "precreated")
		if err := os.Mkdir(parent, 0o700); err != nil {
			t.Fatal(err)
		}
		origGeteuid := bridgeGeteuid
		t.Cleanup(func() { bridgeGeteuid = origGeteuid })
		bridgeGeteuid = func() int { return os.Geteuid() + 1 }

		b := NewBridge(filepath.Join(parent, "sock"))
		if err := b.Start(); err == nil {
			_ = b.Close()
			t.Fatal("Bridge.Start must reject parent directory owned by another UID")
		}
	})

	t.Run("existing non-socket path refused and Close preserves it", func(t *testing.T) {
		base := shortBridgeTestDir(t)
		parent := filepath.Join(base, "dir")
		if err := os.Mkdir(parent, 0o700); err != nil {
			t.Fatal(err)
		}
		regular := filepath.Join(parent, "sock")
		if err := os.WriteFile(regular, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		b := NewBridge(regular)
		if err := b.Start(); err == nil {
			_ = b.Close()
			t.Fatal("Bridge.Start must not unlink an existing regular file")
		}
		// 模拟 handleConnectorWS defer Close()：启动失败后 Close 不得删除不属于本 Bridge 的既有文件。
		if err := b.Close(); err != nil {
			t.Fatalf("Bridge.Close after failed Start: %v", err)
		}
		if data, err := os.ReadFile(regular); err != nil || string(data) != "keep" {
			t.Fatalf("existing regular file was modified or deleted: %q %v", data, err)
		}
	})

	t.Run("Close without Start never deletes pre-existing path", func(t *testing.T) {
		base := shortBridgeTestDir(t)
		parent := filepath.Join(base, "dir")
		if err := os.Mkdir(parent, 0o700); err != nil {
			t.Fatal(err)
		}
		regular := filepath.Join(parent, "sock")
		if err := os.WriteFile(regular, []byte("untouched"), 0o600); err != nil {
			t.Fatal(err)
		}
		b := NewBridge(regular)
		if err := b.Close(); err != nil {
			t.Fatalf("Bridge.Close without Start: %v", err)
		}
		if data, err := os.ReadFile(regular); err != nil || string(data) != "untouched" {
			t.Fatalf("unstarted Bridge.Close deleted or altered file: %q %v", data, err)
		}
	})

	t.Run("chmod failure rolls back listener and socket", func(t *testing.T) {
		base := shortBridgeTestDir(t)
		sock := filepath.Join(base, "remote", "sock")
		origChmod := bridgeChmod
		t.Cleanup(func() { bridgeChmod = origChmod })
		bridgeChmod = func(string, os.FileMode) error { return errors.New("chmod denied") }

		b := NewBridge(sock)
		if err := b.Start(); err == nil {
			_ = b.Close()
			t.Fatal("Bridge.Start must fail when socket chmod fails")
		}
		if _, err := os.Lstat(sock); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("socket must be cleaned up after chmod failure: %v", err)
		}
	})
}
