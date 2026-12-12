package app

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func TestConnectorInstallScriptDownloadsVerifiesAndReuses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX install.sh test runs on Unix")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not available")
	}

	scriptBytes, err := templateFS.ReadFile("static/connector/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(scriptBytes), "--connect-timeout 15") || !strings.Contains(string(scriptBytes), "--speed-time 30") {
		t.Fatal("install.sh must configure curl connect and stall timeouts")
	}
	scriptPath := filepath.Join(t.TempDir(), "install.sh")
	if err := os.WriteFile(scriptPath, scriptBytes, 0o755); err != nil {
		t.Fatal(err)
	}

	stubBinary := []byte("#!/bin/sh\nif [ \"$1\" = \"version\" ]; then\n  echo \"iosbk-connector v1.5.7\"\n  exit 0\nfi\necho \"INVOKED:$*\"\n")
	sum := sha256.Sum256(stubBinary)
	assetName := fmt.Sprintf("iosbk-connector-%s-%s", runtime.GOOS, runtime.GOARCH)

	var downloads atomic.Int32
	var tamper atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + assetName:
			downloads.Add(1)
			if tamper.Load() {
				_, _ = w.Write([]byte("corrupted-binary"))
				return
			}
			_, _ = w.Write(stubBinary)
		case "/iosbk-connector-sha256sums.txt":
			// 刻意使用 CRLF 验证 awk 正确剥离 \r。
			_, _ = fmt.Fprintf(w, "%s  %s\r\n", hex.EncodeToString(sum[:]), assetName)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	installDir := filepath.Join(t.TempDir(), "bin")

	t.Run("fresh_download_verifies_sha256_and_connects", func(t *testing.T) {
		cmd := exec.Command("sh", scriptPath, "--server", "http://nas.local:9000", "--code", "ABCD2345", "--version", "v1.5.7", "--download-base", srv.URL)
		cmd.Env = append(os.Environ(), "IOSBK_CONNECTOR_INSTALL_DIR="+installDir)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("install.sh failed: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "SHA-256 verified") || !strings.Contains(string(out), "INVOKED:connect --server http://nas.local:9000 --code ABCD2345") {
			t.Fatalf("unexpected install.sh output:\n%s", out)
		}
		if downloads.Load() != 1 {
			t.Fatalf("expected 1 download, got %d", downloads.Load())
		}
	})

	t.Run("matching_version_reuses_local_binary", func(t *testing.T) {
		cmd := exec.Command("sh", scriptPath, "--server", "http://nas.local:9000", "--code", "EFGH6789", "--version", "v1.5.7", "--download-base", srv.URL)
		cmd.Env = append(os.Environ(), "IOSBK_CONNECTOR_INSTALL_DIR="+installDir)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("reuse run failed: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "reusing installed iosbk-connector v1.5.7") || downloads.Load() != 1 {
			t.Fatalf("expected version reuse without redownload, downloads=%d out=\n%s", downloads.Load(), out)
		}
	})

	t.Run("tampered_binary_rejected_before_install", func(t *testing.T) {
		tamper.Store(true)
		badDir := filepath.Join(t.TempDir(), "badbin")
		cmd := exec.Command("sh", scriptPath, "--server", "http://nas.local:9000", "--code", "ABCD2345", "--version", "v1.5.7", "--download-base", srv.URL)
		cmd.Env = append(os.Environ(), "IOSBK_CONNECTOR_INSTALL_DIR="+badDir)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("tampered download must fail:\n%s", out)
		}
		if !strings.Contains(string(out), "SHA-256 mismatch") {
			t.Fatalf("expected SHA-256 mismatch error:\n%s", out)
		}
		if _, statErr := os.Stat(filepath.Join(badDir, "iosbk-connector")); statErr == nil {
			t.Fatal("tampered binary must not be installed")
		}
	})

	t.Run("missing_flag_value_exits_cleanly", func(t *testing.T) {
		cmd := exec.Command("sh", scriptPath, "--server")
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("missing flag value must fail:\n%s", out)
		}
		if !strings.Contains(string(out), "missing value for --server") {
			t.Fatalf("expected clean missing-value error, got:\n%s", out)
		}
	})
}

func TestConnectorInstallPowerShellScriptContracts(t *testing.T) {
	raw, err := templateFS.ReadFile("static/connector/install.ps1")
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{
		"iosbk-connector-sha256sums.txt",
		"Get-FileHash -Path $partPath -Algorithm SHA256",
		"releases/download/$Version",
		"releases/latest/download",
		"$PSVersionTable.PSVersion.Major -ge 6",
		"ServerCertificateValidationCallback",
		"@($userPath -split ';'",
		"TimeoutSec = 60",
		"'connect', '--server', $Server, '--code', $Code",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("install.ps1 missing required contract %q", want)
		}
	}
	if strings.Contains(text, "iosbk-assistant") || strings.Contains(text, "/assistant/download") {
		t.Fatal("install.ps1 still references legacy assistant paths")
	}
}
