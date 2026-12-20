package backupstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestResolveCopyConcurrencyAdaptive(t *testing.T) {
	if got := resolveCopyConcurrency(0, false); got != 1 {
		t.Fatalf("auto non-clone concurrency = %d, want 1", got)
	}
	if got := resolveCopyConcurrency(0, true); got != 2 {
		t.Fatalf("auto clone concurrency = %d, want 2", got)
	}
	if got := resolveCopyConcurrency(4, false); got != 4 {
		t.Fatalf("explicit concurrency 4 = %d, want 4", got)
	}
	if got := resolveCopyConcurrency(9, true); got != 4 {
		t.Fatalf("clamped concurrency 9 = %d, want 4", got)
	}
}

func TestCopyTreeImmutableFastPathConcurrentAndDirMetadata(t *testing.T) {
	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "out")

	past := time.Date(2025, 11, 2, 12, 0, 0, 0, time.UTC)
	var totalBytes int64
	if err := os.WriteFile(filepath.Join(src, "Info.plist"), []byte("<plist><dict/></plist>"), 0o600); err != nil {
		t.Fatal(err)
	}
	totalBytes += int64(len("<plist><dict/></plist>"))

	for b := 0; b < 16; b++ {
		dir := filepath.Join(src, fmt.Sprintf("%02x", b))
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		for f := 0; f < 4; f++ {
			payload := []byte(fmt.Sprintf("bucket-%02x-file-%d-payload", b, f))
			p := filepath.Join(dir, fmt.Sprintf("%02x%038d", b, f))
			if err := os.WriteFile(p, payload, 0o640); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(p, past, past); err != nil {
				t.Fatal(err)
			}
			totalBytes += int64(len(payload))
		}
		if err := os.Chtimes(dir, past, past); err != nil {
			t.Fatal(err)
		}
	}

	var sawVerifying atomic.Bool
	var phases []string
	report, err := copyTreeWith(
		context.Background(),
		src,
		dst,
		CopyOptions{
			PreferClone:     true,
			Concurrency:     4,
			ImmutableSource: &ImmutableSourceHint{Bytes: totalBytes, BytesKnown: true},
			Progress: func(r CopyReport) {
				if r.Phase == "verifying" {
					sawVerifying.Store(true)
				}
				phases = append(phases, r.Phase)
			},
		},
		func(string) (Capacity, error) {
			return Capacity{Bytes: 1 << 30, BytesKnown: true, Inodes: 1_000_000, InodesKnown: true}, nil
		},
		simulatedClone,
	)
	if err != nil {
		t.Fatalf("copyTreeWith immutable concurrent clone failed: %v", err)
	}
	if sawVerifying.Load() {
		t.Fatalf("immutable fast path should skip Walk 3 verifying phase, phases=%v", phases)
	}
	if report.Files != 65 || report.Bytes != totalBytes || report.Mode != "clone" {
		t.Fatalf("unexpected report: %+v (want files=65 bytes=%d mode=clone)", report, totalBytes)
	}
	for b := 0; b < 16; b++ {
		dir := filepath.Join(dst, fmt.Sprintf("%02x", b))
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat copied dir %s: %v", dir, err)
		}
		if info.Mode().Perm() != 0o750 {
			t.Fatalf("dir %s perm = %o, want 750", dir, info.Mode().Perm())
		}
		if !info.ModTime().UTC().Equal(past) {
			t.Fatalf("dir %s modtime = %v, want %v", dir, info.ModTime().UTC(), past)
		}
		p := filepath.Join(dir, fmt.Sprintf("%02x%038d", b, 0))
		finfo, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat copied file %s: %v", p, err)
		}
		if finfo.Mode().Perm() != 0o640 {
			t.Fatalf("file %s perm = %o, want 640", p, finfo.Mode().Perm())
		}
	}
}

func TestCopyTreeImmutableFastPathRejectsByteMismatchAndLowInodes(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "Info.plist"), []byte("1234567890"), 0o600); err != nil {
		t.Fatal(err)
	}
	abundantCap := func(string) (Capacity, error) {
		return Capacity{Bytes: 1 << 30, BytesKnown: true, Inodes: 1_000_000, InodesKnown: true}, nil
	}
	// Declared Bytes (999) != actual copied bytes (10) -> must return ErrChanged.
	dstMismatch := filepath.Join(t.TempDir(), "dst-mismatch")
	_, err := copyTreeWith(context.Background(), src, dstMismatch, CopyOptions{
		ImmutableSource: &ImmutableSourceHint{Bytes: 999, BytesKnown: true},
	}, abundantCap, cloneFile)
	if !errors.Is(err, ErrChanged) {
		t.Fatalf("expected ErrChanged on byte mismatch, got %v", err)
	}

	// Low free inodes (< 262144) must automatically disable immutableFast and run counting Walk 1 + Walk 3.
	var sawVerifying atomic.Bool
	dstLowInode := filepath.Join(t.TempDir(), "dst-low-inode")
	lowInodeCap := func(string) (Capacity, error) {
		return Capacity{Bytes: 1 << 30, BytesKnown: true, Inodes: 1000, InodesKnown: true}, nil
	}
	_, err = copyTreeWith(context.Background(), src, dstLowInode, CopyOptions{
		ImmutableSource: &ImmutableSourceHint{Bytes: 10, BytesKnown: true},
		Progress: func(r CopyReport) {
			if r.Phase == "verifying" {
				sawVerifying.Store(true)
			}
		},
	}, lowInodeCap, cloneFile)
	if err != nil {
		t.Fatalf("low-inode fallback copy failed: %v", err)
	}
	if !sawVerifying.Load() {
		t.Fatal("expected low-inode fallback to disable immutableFast and run verifying walk")
	}

	// Low-inode counting fallback must ALSO reject a truncated/mismatched baseline against ImmutableSource.Bytes.
	dstLowInodeMismatch := filepath.Join(t.TempDir(), "dst-low-inode-mismatch")
	_, err = copyTreeWith(context.Background(), src, dstLowInodeMismatch, CopyOptions{
		ImmutableSource: &ImmutableSourceHint{Bytes: 999, BytesKnown: true},
	}, lowInodeCap, cloneFile)
	if !errors.Is(err, ErrChanged) {
		t.Fatalf("expected ErrChanged on low-inode fallback byte mismatch, got %v", err)
	}
}

func TestCopyTreeConcurrentProgressMonotonic(t *testing.T) {
	src := t.TempDir()
	var totalBytes int64
	for b := 0; b < 8; b++ {
		dir := filepath.Join(src, fmt.Sprintf("%02x", b))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for f := 0; f < 8; f++ {
			payload := make([]byte, 32<<10)
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f-%d.bin", f)), payload, 0o600); err != nil {
				t.Fatal(err)
			}
			totalBytes += int64(len(payload))
		}
	}
	var lastBytes int64
	var callbacks int
	dst := filepath.Join(t.TempDir(), "out-monotonic")
	_, err := copyTreeWith(context.Background(), src, dst, CopyOptions{
		Concurrency:     4,
		ImmutableSource: &ImmutableSourceHint{Bytes: totalBytes, BytesKnown: true},
		Progress: func(r CopyReport) {
			callbacks++
			if r.Bytes < lastBytes {
				t.Errorf("progress bytes regressed: %d -> %d (phase=%s)", lastBytes, r.Bytes, r.Phase)
			}
			lastBytes = r.Bytes
		},
	}, func(string) (Capacity, error) {
		return Capacity{Bytes: 1 << 30, BytesKnown: true, Inodes: 1_000_000, InodesKnown: true}, nil
	}, cloneFile)
	if err != nil {
		t.Fatalf("concurrent copy failed: %v", err)
	}
	if callbacks == 0 || lastBytes != totalBytes {
		t.Fatalf("unexpected progress callbacks=%d lastBytes=%d want=%d", callbacks, lastBytes, totalBytes)
	}
}

func TestCopyTreeRequireCloneAndConcurrentFallbackCapacityAndReadOnlyDir(t *testing.T) {
	src := t.TempDir()
	for _, b := range []string{"0a", "0b"} {
		dir := filepath.Join(src, b)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "blob.bin"), make([]byte, 40<<10), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	roDir := filepath.Join(src, "0a", "ro")
	if err := os.MkdirAll(roDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roDir, "inner.txt"), []byte("readonly"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(roDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })

	abundantCap := func(string) (Capacity, error) {
		return Capacity{Bytes: 1 << 30, BytesKnown: true, Inodes: 1_000_000, InodesKnown: true}, nil
	}
	dstReq := filepath.Join(t.TempDir(), "dst-req")
	_, err := copyTreeWith(context.Background(), src, dstReq, CopyOptions{
		PreferClone:  true,
		RequireClone: true,
	}, abundantCap, func(*os.File, *os.File) error { return syscall.EXDEV })
	if !errors.Is(err, ErrCloneRequired) {
		t.Fatalf("expected ErrCloneRequired on clone failure, got %v", err)
	}

	var probeDone atomic.Bool
	var capMu sync.Mutex
	avail := uint64(20<<20) + 200000
	dstFallback := filepath.Join(t.TempDir(), "dst-fallback")
	rep, err := copyTreeWith(
		context.Background(),
		src,
		dstFallback,
		CopyOptions{PreferClone: true, Concurrency: 4},
		func(string) (Capacity, error) {
			capMu.Lock()
			defer capMu.Unlock()
			return Capacity{Bytes: avail, BytesKnown: true, Inodes: 1_000_000, InodesKnown: true}, nil
		},
		func(dstF, srcF *os.File) error {
			if !probeDone.Swap(true) {
				if _, err := srcF.Seek(0, 0); err != nil {
					return err
				}
				_, err := io.Copy(dstF, srcF)
				return err
			}
			return syscall.EXDEV
		},
	)
	if err != nil {
		t.Fatalf("fallback copy failed: %v", err)
	}
	if rep.Files != 3 {
		t.Fatalf("copied files = %d, want 3", rep.Files)
	}
	copiedRO := filepath.Join(dstFallback, "0a", "ro")
	t.Cleanup(func() { _ = os.Chmod(copiedRO, 0o700) })
	info, err := os.Stat(copiedRO)
	if err != nil {
		t.Fatalf("stat copied ro dir: %v", err)
	}
	if info.Mode().Perm() != 0o500 {
		t.Fatalf("copied ro dir perm = %o, want 500", info.Mode().Perm())
	}
}
