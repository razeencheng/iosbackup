package persistence

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
)

func TestPrivateFileAtomicConcurrentWinners(t *testing.T) {
	root := filepath.Join(t.TempDir(), "configs")
	path := filepath.Join(root, "secret")
	const count = 16
	var wg sync.WaitGroup
	outcomes := make([]bool, count)
	errs := make([]error, count)
	for i := range outcomes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			outcomes[i], errs[i] = CreatePrivateFile(path, bytes.Repeat([]byte{byte(i + 1)}, 2048))
		}(i)
	}
	wg.Wait()
	winner := -1
	for i := range outcomes {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if outcomes[i] {
			if winner >= 0 {
				t.Fatal("多个并发创建者均成为赢家")
			}
			winner = i
		}
	}
	data, err := ReadSecretFile(path, 2048, true)
	if err != nil {
		t.Fatal(err)
	}
	if winner < 0 || !bytes.Equal(data, bytes.Repeat([]byte{byte(winner + 1)}, 2048)) {
		t.Fatal("必须只看到完整赢家内容")
	}
	for p, want := range map[string]os.FileMode{root: 0700, path: 0600} {
		info, err := os.Stat(p)
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("权限错误: %s %v %v", p, info, err)
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 {
		t.Fatalf("不得留下临时文件: %v %v", entries, err)
	}
}

func TestPrivateFileRejectsNonRegularAndOversize(t *testing.T) {
	for _, kind := range []string{"symlink", "dangling", "directory", "fifo", "oversize"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "secret")
			switch kind {
			case "symlink":
				target := filepath.Join(root, "target")
				if err := os.WriteFile(target, []byte("secret"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			case "dangling":
				if err := os.Symlink(filepath.Join(root, "missing"), path); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			case "fifo":
				if err := syscall.Mkfifo(path, 0600); err != nil {
					t.Fatal(err)
				}
			case "oversize":
				if err := os.WriteFile(path, make([]byte, 11), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := ReadSecretFile(path, 10, true); err == nil {
				t.Fatal("不安全文件应拒绝且不能阻塞")
			}
			created, err := CreatePrivateFile(path, []byte("replacement"))
			if err != nil || created {
				t.Fatalf("不得替换既有路径: %v %v", created, err)
			}
		})
	}
}

func TestPrivateDirectoryRejectsSymlinkEvenWithTrailingSlash(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "configs")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{link, link + string(filepath.Separator)} {
		if err := EnsurePrivateDirectory(path); err == nil {
			t.Fatalf("不能跟随配置目录符号链接: %s", path)
		}
	}
}

func TestPrivateDirectoryOnlyRestrictsItsOwnMode(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "configs")
	child := filepath.Join(root, "existing")
	if err := os.MkdirAll(child, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0755); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePrivateDirectory(root); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{parent, child} {
		info, _ := os.Stat(path)
		if info.Mode().Perm() != 0755 {
			t.Fatal("不得递归修改其他目录权限")
		}
	}
	for _, path := range []string{"/", "relative", ""} {
		if err := EnsurePrivateDirectory(path); err == nil {
			t.Fatal("必须使用专用绝对路径")
		}
	}
	file := filepath.Join(parent, "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePrivateDirectory(file); err == nil {
		t.Fatal("文件不能作为配置目录")
	}
	if _, err := CreatePrivateFile(filepath.Join(file, "child"), nil); err == nil {
		t.Fatal("无法创建配置目录必须报错")
	}
}

func TestReadPrivateFileRestrictsModeButExternalFileRemainsReadOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte("value"), 0444); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSecretFile(path, 5, false); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0444 {
		t.Fatal("外部只读秘密不得被修改")
	}
	if _, err := ReadSecretFile(path, 5, true); err != nil {
		t.Fatal(err)
	}
	info, _ = os.Stat(path)
	if info.Mode().Perm() != 0600 {
		t.Fatal("默认秘密文件必须收紧权限")
	}
}

func TestEnsurePrivateDirectoryRejectsForeignStickyAndSkipsChmodWhenAlready0700(t *testing.T) {
	parent := t.TempDir()
	stickyDir := filepath.Join(parent, "sticky")
	if err := os.Mkdir(stickyDir, 0o770); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stickyDir, os.ModeSticky|0o770); err != nil {
		t.Fatal(err)
	}

	origEUID := currentEUID
	t.Cleanup(func() { currentEUID = origEUID })
	// 模拟运行 UID 与目录属主不同（如 10001 访问 root 属主的 1770 sticky 目录）。
	currentEUID = func() int { return os.Geteuid() + 1 }
	if err := EnsurePrivateDirectory(stickyDir); err == nil {
		t.Fatal("EnsurePrivateDirectory must reject foreign-owner sticky directory")
	}

	// 恢复同属主并设为 0700：再次调用应跳过 chmod 并成功。
	currentEUID = origEUID
	privateDir := filepath.Join(parent, "private")
	if err := os.Mkdir(privateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePrivateDirectory(privateDir); err != nil {
		t.Fatalf("EnsurePrivateDirectory on already-0700 dir failed: %v", err)
	}
	info, err := os.Stat(privateDir)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("privateDir mode = %v err=%v, want 0700", info, err)
	}
}

func TestAuditFunctionsArePurelyReadOnlyAndRespectExternalROFiles(t *testing.T) {
	parent := t.TempDir()

	// 1. 不存在的目录不会在只读审计阶段被悄悄创建。
	missingDir := filepath.Join(parent, "not-created-yet")
	audit, err := AuditPrivateDirectory(missingDir)
	if err != nil || audit.Exists {
		t.Fatalf("AuditPrivateDirectory(missing) = %+v err=%v", audit, err)
	}
	if _, statErr := os.Lstat(missingDir); !os.IsNotExist(statErr) {
		t.Fatalf("AuditPrivateDirectory must never mkdir missing directory: %v", statErr)
	}

	// 2. 0755 目录在只读审计阶段不会被悄悄 chmod 成 0700。
	looseDir := filepath.Join(parent, "loose")
	if err := os.Mkdir(looseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	audit, err = AuditPrivateDirectory(looseDir)
	if err != nil || !audit.Exists || audit.Mode.Perm() != 0o755 {
		t.Fatalf("AuditPrivateDirectory(loose) = %+v err=%v", audit, err)
	}
	if info, _ := os.Stat(looseDir); info.Mode().Perm() != 0o755 {
		t.Fatalf("AuditPrivateDirectory must not chmod directory, got %#o", info.Mode().Perm())
	}

	// 3. 异主 0755 目录（非 root 视角）必须拒绝。
	origEUID := currentEUID
	t.Cleanup(func() { currentEUID = origEUID })
	currentEUID = func() int { return os.Geteuid() + 1 }
	if _, err := AuditPrivateDirectory(looseDir); err == nil {
		t.Fatal("AuditPrivateDirectory must reject foreign-owner directory under non-root")
	}

	// 4. 外部只读 0444 文件（即使属主不同）经 AuditReadableFile 必须放行且不改权限；
	//    但托管内部文件经 AuditPrivateFile 在非 root 异主时必须拒绝。
	roFile := filepath.Join(parent, "external-secret")
	if err := os.WriteFile(roFile, []byte("secret-material"), 0o444); err != nil {
		t.Fatal(err)
	}
	roAudit, err := AuditReadableFile(roFile)
	if err != nil || !roAudit.Exists {
		t.Fatalf("AuditReadableFile must allow external 0444 read-only file: %+v err=%v", roAudit, err)
	}
	if info, _ := os.Stat(roFile); info.Mode().Perm() != 0o444 {
		t.Fatalf("AuditReadableFile must not chmod 0444 file, got %#o", info.Mode().Perm())
	}
	if _, err := AuditPrivateFile(roFile); err == nil {
		t.Fatal("AuditPrivateFile must reject foreign-owner managed file under non-root")
	}
	currentEUID = origEUID

	// 5. PrepareConfigsRoot 收紧权限并验证写探针，且不遗留临时文件。
	if err := PrepareConfigsRoot(looseDir); err != nil {
		t.Fatalf("PrepareConfigsRoot(loose) failed: %v", err)
	}
	if info, _ := os.Stat(looseDir); info.Mode().Perm() != 0o700 {
		t.Fatalf("PrepareConfigsRoot must tighten dir to 0700, got %#o", info.Mode().Perm())
	}
	if entries, err := os.ReadDir(looseDir); err != nil || len(entries) != 0 {
		t.Fatalf("PrepareConfigsRoot left probe artifacts: entries=%v err=%v", entries, err)
	}
}

func TestPrepareConfigsRootFailsOnReadOnlyDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses DAC write restrictions")
	}
	dir := filepath.Join(t.TempDir(), "ro-configs")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	// 只读目录在 0500 下 PrepareConfigsRoot 必须先 chmod 或写探针失败？
	// 注：同属主时 f.Chmod(0700) 会恢复 0700；为测试只读目录写探针失败，验证无法在不可写父目录下创建新目录。
	unwritableParent := filepath.Join(t.TempDir(), "ro-parent")
	if err := os.Mkdir(unwritableParent, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(unwritableParent, 0o700) })
	if err := PrepareConfigsRoot(filepath.Join(unwritableParent, "configs")); err == nil {
		t.Fatal("PrepareConfigsRoot must fail when configs root cannot be created/written")
	}
}
