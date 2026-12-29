package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"iosbackup/internal/buildinfo"
)

var remoteAssetRE = regexp.MustCompile(`(?i)<(?:link|script|img)[^>]+(?:href|src)=["'](?:https?:)?//`)

func TestEmbeddedPagesHaveNoRemoteAssets(t *testing.T) {
	for _, name := range []string{"templates/index.html", "templates/notifications.html", "templates/auto_auth.html"} {
		data, err := templateFS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if match := remoteAssetRE.Find(data); match != nil {
			t.Fatalf("%s contains remote runtime asset: %s", name, match)
		}
	}
}

func TestVersionEndpointContainsSourceIdentity(t *testing.T) {
	app := newApplication()
	rr := httptest.NewRecorder()
	app.handleVersion(rr, httptest.NewRequest(http.MethodGet, "/api/version", nil))
	var response map[string]string
	if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response["source_url"] != buildinfo.SourceURL || response["commit"] != buildinfo.Commit || response["license"] != buildinfo.LicenseID {
		t.Fatalf("missing source identity: %#v", response)
	}
}

func TestSourceLinkIsVisibleOnEveryPage(t *testing.T) {
	for _, name := range []string{
		"templates/index.html",
		"templates/login.html",
		"templates/notifications.html",
		"templates/onboarding.html",
		"templates/auto_auth.html",
	} {
		data, err := templateFS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		page := string(data)
		if !strings.Contains(page, "{{.SourceURL}}/tree/{{.Commit}}") || !strings.Contains(page, "AGPL-3.0-only") {
			t.Fatalf("%s lacks visible source/license footer", name)
		}
	}
}

func TestPublicReleaseRequiredFilesExist(t *testing.T) {
	required := []string{
		"CHANGELOG.md", "SECURITY.md", "CONTRIBUTING.md", "CODE_OF_CONDUCT.md", "SUPPORT.md",
		"compose.yaml", ".dockerignore", "docs/PRIVACY.md", "scripts/check_public_repo.sh", ".github/workflows/ci.yml",
		"third_party/components.lock.json", "third_party/runtime-closure-linux-amd64.txt", "third_party/runtime-closure-linux-arm64.txt",
	}
	for _, name := range required {
		if info, err := os.Stat(repoTestPath(t, name)); err != nil || info.IsDir() {
			t.Errorf("公开发布必需文件缺失: %s (err=%v)", name, err)
		}
	}
}

func TestReleaseMetadataAndLicenseTextHaveNoPlaceholdersOrContradiction(t *testing.T) {
	if buildinfo.SourceURL == "" || strings.Contains(buildinfo.SourceURL, "OWNER") || strings.Contains(buildinfo.SourceURL, "REPO") {
		t.Fatalf("SourceURL 仍是发布占位符: %q", buildinfo.SourceURL)
	}
	readme, err := os.ReadFile(repoTestPath(t, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(readme), "此项目基于 MIT 许可证开源") {
		t.Fatal("README 同时声明 AGPL 与 MIT")
	}
	dockerfile, err := os.ReadFile(repoTestPath(t, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	for _, placeholder := range []string{"github.com/OWNER", "IOSBK_COMMIT=unknown"} {
		if strings.Contains(string(dockerfile), placeholder) {
			t.Fatalf("Dockerfile 含发布占位符 %q", placeholder)
		}
	}
}

func TestDockerBuildDisablesUnusedCythonBindings(t *testing.T) {
	dockerfile, err := os.ReadFile(repoTestPath(t, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(dockerfile)
	if strings.Contains(text, "cython3") || strings.Contains(text, "pip install cython") {
		t.Fatal("正式镜像不应为未使用的 Python bindings 安装 Cython")
	}
	if strings.Count(text, "./autogen.sh --without-cython") < 2 {
		t.Fatal("libplist 与 libimobiledevice 必须显式关闭未使用的 Cython bindings")
	}
}

func TestDockerAndMakeBuildSupportAMD64AndARM64(t *testing.T) {
	dockerfile := readRepoFile(t, "Dockerfile")
	for _, marker := range []string{
		"ARG TARGETOS",
		"ARG TARGETARCH",
		`GOOS="${TARGETOS}" GOARCH="${TARGETARCH}"`,
		"arm64) loader=/lib/ld-linux-aarch64.so.1",
		"target=/final/lib/ld-linux-aarch64.so.1",
	} {
		if !strings.Contains(dockerfile, marker) {
			t.Fatalf("Dockerfile must contain multi-architecture marker %q", marker)
		}
	}
	if strings.Contains(dockerfile, "ENV GOARCH=amd64") {
		t.Fatal("Dockerfile must not hardcode the Go binary to amd64")
	}

	makefile := readRepoFile(t, "Makefile")
	for _, marker := range []string{
		"PLATFORM ?= linux/amd64",
		"MULTI_PLATFORMS ?= linux/amd64,linux/arm64/v8",
		"build-multi:",
		`--output "type=oci,dest=$(OCI_OUTPUT)"`,
	} {
		if !strings.Contains(makefile, marker) {
			t.Fatalf("Makefile must contain multi-architecture marker %q", marker)
		}
	}
}

func readRepoFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(repoTestPath(t, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func repoTestPath(t *testing.T, name string) string {
	t.Helper()
	return filepath.Join(findModuleRoot(t), filepath.FromSlash(name))
}

func TestDockerBuildAppliesLockedLibGlueTCPAutoTuningPatch(t *testing.T) {
	dockerfile := readRepoFile(t, "Dockerfile")
	lock := readRepoFile(t, "third_party/components.lock.json")
	patchPath := "third_party/patches/libimobiledevice-glue/linux-tcp-autotuning.patch"

	if !strings.Contains(dockerfile, "patch -p1 < /build/patches/libimobiledevice-glue-linux-tcp-autotuning.patch") {
		t.Fatal("Dockerfile must apply the locked libimobiledevice-glue Linux TCP auto-tuning patch")
	}
	if !strings.Contains(lock, patchPath) {
		t.Fatalf("component lock must record %s", patchPath)
	}
	patch := readRepoFile(t, patchPath)
	diffIdx := strings.Index(patch, "--- a/src/socket.c\n+++ b/src/socket.c\n")
	if diffIdx < 0 {
		t.Fatal("TCP auto-tuning patch must contain a unified diff against src/socket.c")
	}
	diffBody := patch[diffIdx:]
	if strings.Contains(diffBody, "socket_connect_unix") {
		t.Fatal("TCP auto-tuning patch must not alter socket_connect_unix")
	}

	hunksByFn := map[string]string{}
	for _, chunk := range strings.Split(diffBody, "\n@@ ")[1:] {
		header, _, ok := strings.Cut(chunk, "\n")
		if !ok {
			continue
		}
		for _, fn := range []string{"socket_connect_addr(", "socket_connect("} {
			if strings.Contains(header, fn) {
				hunksByFn[fn] += "\n@@ " + chunk
			}
		}
	}

	for _, fn := range []string{"socket_connect_addr(", "socket_connect("} {
		fnDiff := hunksByFn[fn]
		if fnDiff == "" {
			t.Fatalf("TCP auto-tuning patch must patch %s", fn)
		}
		for _, want := range []string{
			"+#ifndef __linux__\n \tint bufsize = 0x20000;\n+#endif",
			"+#ifndef __linux__\n \tif (setsockopt(sfd, SOL_SOCKET, SO_SNDBUF, (void*)&bufsize, sizeof(int)) == -1) {",
			" \t\tSOCKET_ERR(1, \"Could not set receive buffer for socket: %s\\n\", strerror(errno));\n \t}\n+#endif",
		} {
			if !strings.Contains(fnDiff, want) {
				t.Fatalf("TCP auto-tuning patch for %s must guard buffer override with %q", fn, want)
			}
		}
	}
}

func TestDockerBuildUsesUpstreamAFCReceiveFixWithoutObsoletePatch(t *testing.T) {
	dockerfile := readRepoFile(t, "Dockerfile")
	lock := readRepoFile(t, "third_party/components.lock.json")
	obsoletePatch := "third_party/patches/libimobiledevice/afc-return-after-receive-error.patch"

	if !strings.Contains(dockerfile, "ARG LIBIMD_REF=9d5151f2200f7cc52a2c243df30106b71dfca429") {
		t.Fatal("Dockerfile must pin libimobiledevice to 9d5151f2200f7cc52a2c243df30106b71dfca429 (which includes upstream AFC receive fix 7b3a267)")
	}
	if strings.Contains(dockerfile, "afc-return-after-receive-error.patch") {
		t.Fatal("Dockerfile must not apply obsolete AFC receive patch after upgrading libimobiledevice")
	}
	if strings.Contains(lock, obsoletePatch) {
		t.Fatalf("component lock must not list obsolete patch %s", obsoletePatch)
	}
	if _, err := os.Stat(repoTestPath(t, obsoletePatch)); !os.IsNotExist(err) {
		t.Fatalf("obsolete patch %s should be removed", obsoletePatch)
	}
}

func TestDockerBuildAppliesLockedLibimobiledeviceHandshakePatchesAndDebugArg(t *testing.T) {
	dockerfile := readRepoFile(t, "Dockerfile")
	lockRaw := readRepoFile(t, "third_party/components.lock.json")

	var lock struct {
		Components []struct {
			Name    string   `json:"name"`
			Ref     string   `json:"ref"`
			Patches []string `json:"patches"`
		} `json:"components"`
	}
	if err := json.Unmarshal([]byte(lockRaw), &lock); err != nil {
		t.Fatalf("parse components.lock.json: %v", err)
	}

	const (
		wantLibimdRef     = "9d5151f2200f7cc52a2c243df30106b71dfca429"
		wantLibusbmuxdRef = "93eb168bf6b07472d17781328c21df0c60300524"
	)
	wantPatches := []string{
		"third_party/patches/libimobiledevice/backup-activity-records.patch",
		"third_party/patches/libimobiledevice/mobilebackup2-hello-cleanup.patch",
		"third_party/patches/libimobiledevice/backup-client-initialization.patch",
		"third_party/patches/libimobiledevice/backup-handshake-diagnostics.patch",
	}

	foundLibimd := false
	foundLibusbmuxd := false
	for _, c := range lock.Components {
		switch c.Name {
		case "libimobiledevice":
			foundLibimd = true
			if c.Ref != wantLibimdRef {
				t.Fatalf("libimobiledevice ref = %q, want %q", c.Ref, wantLibimdRef)
			}
			if len(c.Patches) != len(wantPatches) {
				t.Fatalf("libimobiledevice patches = %v, want %v", c.Patches, wantPatches)
			}
			for i, want := range wantPatches {
				if c.Patches[i] != want {
					t.Fatalf("libimobiledevice patch[%d] = %q, want %q", i, c.Patches[i], want)
				}
			}
		case "libusbmuxd":
			foundLibusbmuxd = true
			if c.Ref != wantLibusbmuxdRef {
				t.Fatalf("libusbmuxd ref = %q, want pinned %q (netmuxd Linux sockaddr compatibility)", c.Ref, wantLibusbmuxdRef)
			}
		}
	}
	if !foundLibimd || !foundLibusbmuxd {
		t.Fatalf("missing required components in lockfile: libimobiledevice=%v libusbmuxd=%v", foundLibimd, foundLibusbmuxd)
	}
	if !strings.Contains(dockerfile, "ARG LIBUSBMUXD_REF="+wantLibusbmuxdRef) {
		t.Fatalf("Dockerfile must keep LIBUSBMUXD_REF pinned to %s", wantLibusbmuxdRef)
	}

	applyMarkers := []string{
		"patch -p1 < /build/patches/libimobiledevice-backup-activity-records.patch",
		"patch -p1 < /build/patches/libimobiledevice-mobilebackup2-hello-cleanup.patch",
		"patch -p1 < /build/patches/libimobiledevice-backup-client-initialization.patch",
		"patch -p1 < /build/patches/libimobiledevice-backup-handshake-diagnostics.patch",
	}
	prevIdx := -1
	for _, marker := range applyMarkers {
		idx := strings.Index(dockerfile, marker)
		if idx < 0 {
			t.Fatalf("Dockerfile must apply %q", marker)
		}
		if idx <= prevIdx {
			t.Fatalf("Dockerfile applies %q out of expected order", marker)
		}
		prevIdx = idx
	}

	for _, marker := range []string{
		"COPY tools/backup_activity_test.c /build/iosbk-tools/backup_activity_test.c",
		"COPY tools/backup_handshake_test.c /build/iosbk-tools/backup_handshake_test.c",
		"COPY tools/backup_handshake_library_test.c /build/iosbk-tools/backup_handshake_library_test.c",
		"LD_LIBRARY_PATH=/usr/local/lib /build/iosbk-tools/backup_activity_test",
		"LD_LIBRARY_PATH=/usr/local/lib /build/iosbk-tools/backup_handshake_test",
		"LD_LIBRARY_PATH=/usr/local/lib /build/iosbk-tools/backup_handshake_library_test",
		"ARG LIBIMD_ENABLE_DEBUG=0",
		`case "${LIBIMD_ENABLE_DEBUG:-0}" in`,
		"0) ./autogen.sh --without-cython ;;",
		"1) ./autogen.sh --without-cython --enable-debug ;;",
	} {
		if !strings.Contains(dockerfile, marker) {
			t.Fatalf("Dockerfile must contain %q", marker)
		}
	}
	for _, line := range strings.Split(dockerfile, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		for _, forbidden := range []string{"--disable-debug", "--enable-debug=no"} {
			if strings.Contains(trimmed, forbidden) {
				t.Fatalf("Dockerfile must never pass %q (upstream configure.ac treats any --*-debug flag as enabling debug)", forbidden)
			}
		}
	}
}

func TestDockerBuildAppliesLockedNetmuxdObservabilityPatch(t *testing.T) {
	dockerfile := readRepoFile(t, "Dockerfile")
	lock := readRepoFile(t, "third_party/components.lock.json")
	patchPath := "third_party/patches/netmuxd/observability.patch"

	if !strings.Contains(dockerfile, "pkg-config libssl-dev git cmake patch") {
		t.Fatal("netmuxd builder must install patch in its own build stage")
	}
	if !strings.Contains(dockerfile, "patch -p1 < /build/patches/netmuxd-observability.patch") {
		t.Fatal("Dockerfile must apply the locked netmuxd observability patch")
	}
	if !strings.Contains(lock, patchPath) {
		t.Fatalf("component lock must record %s", patchPath)
	}
	patch := readRepoFile(t, patchPath)
	for _, marker := range []string{
		"event=heartbeat_failed",
		"event=heartbeat_sleep_notification",
		"event=proxy_socket_opened",
		"event=proxy_stream_stopped",
	} {
		if !strings.Contains(patch, marker) {
			t.Fatalf("netmuxd observability patch lacks %q", marker)
		}
	}
	if !strings.Contains(patch, `-                        println!("{}", plist_macro::pretty_print_dictionary(&res));`) {
		t.Fatal("netmuxd observability patch must remove the ListDevices response dump")
	}
	sleepyTimePattern := "Err(IdeviceError::Heartbeat(HeartbeatError::SleepyTime))"
	if !strings.Contains(patch, sleepyTimePattern) {
		t.Fatal("netmuxd patch must keep SleepyTime notifications out of the fatal heartbeat path")
	}
	sleepBranchStart := strings.Index(patch, sleepyTimePattern)
	sleepBranchEnd := strings.Index(patch[sleepBranchStart:], "Err(e) =>")
	if sleepBranchEnd < 0 {
		t.Fatal("netmuxd patch must retain a separate fatal heartbeat receive branch")
	}
	sleepBranch := patch[sleepBranchStart : sleepBranchStart+sleepBranchEnd]
	if !strings.Contains(sleepBranch, "action=send_polo_keep_device_and_streams") {
		t.Fatal("SleepyTime handling must record that Polo keeps the device and streams alive")
	}
	if !strings.Contains(sleepBranch, "heartbeat_client.send_polo().await") {
		t.Fatal("SleepyTime handling must reply with Polo before waiting for the next heartbeat")
	}
}

func TestDockerBuildReconnectsHeartbeatAfterSleepNotification(t *testing.T) {
	dockerfile := readRepoFile(t, "Dockerfile")
	lock := readRepoFile(t, "third_party/components.lock.json")
	patchPath := "third_party/patches/netmuxd/heartbeat-reconnect-after-sleep.patch"

	if !strings.Contains(dockerfile, "patch -p1 < /build/patches/netmuxd-heartbeat-reconnect-after-sleep.patch") {
		t.Fatal("Dockerfile must apply the locked netmuxd heartbeat reconnect patch")
	}
	if !strings.Contains(lock, patchPath) {
		t.Fatalf("component lock must record %s", patchPath)
	}
	patch := readRepoFile(t, patchPath)
	for _, marker := range []string{
		"action=send_polo_and_reconnect_keep_device_and_streams",
		"connect_heartbeat(&device, &pairing_file).await",
		"event=heartbeat_reconnected_after_sleep",
	} {
		if !strings.Contains(patch, marker) {
			t.Fatalf("netmuxd heartbeat reconnect patch lacks %q", marker)
		}
	}
	if !strings.Contains(patch, "device: device.clone()") {
		t.Fatal("initial manager add must clone the device so reconnect can reuse its address")
	}
}

func TestDockerBuildRestoresNetmuxdHelperBinaries(t *testing.T) {
	dockerfile := readRepoFile(t, "Dockerfile")
	lock := readRepoFile(t, "third_party/components.lock.json")
	patchPath := "third_party/patches/netmuxd/restore-helper-binaries.patch"

	if !strings.Contains(dockerfile, "patch -p1 < /build/patches/netmuxd-restore-helper-binaries.patch") {
		t.Fatal("Dockerfile must restore the netmuxd helper binary targets")
	}
	if !strings.Contains(lock, patchPath) {
		t.Fatalf("component lock must record %s", patchPath)
	}
	patch := readRepoFile(t, patchPath)
	for _, binary := range []string{`name = "add_device"`, `name = "passthrough"`} {
		if !strings.Contains(patch, binary) {
			t.Fatalf("netmuxd helper patch lacks %s", binary)
		}
	}
}

func TestDockerBuildUsesOfficialUSBMuxdWithPrivateLockdownPatchAndRuntimeVerify(t *testing.T) {
	dockerfile := readRepoFile(t, "Dockerfile")
	patchPath := "third_party/patches/usbmuxd/lockdown-private-permissions-and-atomic-write.patch"
	for _, marker := range []string{
		"https://github.com/libimobiledevice/usbmuxd.git",
		`git checkout --detach "$USBMUXD_REF"`,
		"patch -p1 < /build/patches/usbmuxd-lockdown-private-permissions-and-atomic-write.patch",
		"./autogen.sh --enable-option-checking=fatal --without-systemd --without-udev --without-preflight",
		"LD_LIBRARY_PATH=/usr/local/lib /build/iosbk-tools/usbmuxd_conf_test",
		"rm -f /usr/local/lib/libplist++-2.0.so*",
		"chmod 0700 /final/configs /final/var/lib/lockdown",
		"chmod 1777 /final/var/run /final/tmp",
		"iosbackup:x:10001:10001:iosbackup:/nonexistent:/sbin/nologin",
		"iosbackup:x:10001:",
		`ENV HOME="/nonexistent"`,
		`ENV TMPDIR="/tmp"`,
		`ENV SQLITE_TMPDIR="/tmp"`,
		"FROM final-prep AS runtime-verify",
		"COPY --from=runtime-verify /final/ /",
		"cmp -s COPYING.GPLv3 /build/licenses/GPL-3.0.txt",
		"chroot /final /usr/local/bin/usbmuxd -V",
		"chroot /final /usr/local/bin/usbmuxd -p -V",
		"chroot --userspec=10001:10001 /final /app/iosbackup --version",
		"chroot --userspec=10001:10001 /final /usr/local/bin/usbmuxd -p -P /tmp/verify-usbmuxd.pid -V",
		"FROM runtime AS nonroot",
		"USER 10001:10001",
		"FROM go-builder AS index-test-builder",
		"FROM runtime AS index-tools-test",
		"FROM runtime AS final",
		"libgeneral.so", "libplist++-2.0.so", "libstdc++.so.6",
	} {
		if !strings.Contains(dockerfile, marker) {
			t.Fatalf("Dockerfile missing official usbmuxd / runtime-verify / nonroot marker %q", marker)
		}
	}
	for _, line := range strings.Split(dockerfile, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") || strings.Contains(trimmed, "test ! -e /final/backup") {
			continue
		}
		if strings.Contains(trimmed, "/final/backup ") || strings.HasSuffix(trimmed, "/final/backup") || strings.Contains(trimmed, "/final/backup\\") {
			t.Fatalf("Dockerfile must not create unused /final/backup directory: %s", trimmed)
		}
	}
	nonrootIdx := strings.Index(dockerfile, "FROM runtime AS nonroot")
	finalIdx := strings.Index(dockerfile, "FROM runtime AS final")
	if nonrootIdx < 0 || finalIdx < 0 || nonrootIdx >= finalIdx {
		t.Fatalf("Dockerfile must place nonroot target before default final target (nonroot=%d final=%d)", nonrootIdx, finalIdx)
	}
	lastFrom := -1
	for _, line := range strings.Split(dockerfile, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "FROM ") {
			lastFrom = strings.Index(dockerfile, line)
		}
	}
	if lastFrom != finalIdx {
		t.Fatalf("default final target must remain the last stage in Dockerfile")
	}
	for _, forbidden := range []string{"usbmuxd2", "USBMUXD2_REF", "LIBGENERAL_REF", "libgeneral.git", "tihmstar"} {
		if strings.Contains(dockerfile, forbidden) {
			t.Fatalf("Dockerfile must not retain legacy usbmuxd2/libgeneral reference %q", forbidden)
		}
	}
	if _, err := os.Stat(repoTestPath(t, "third_party/patches/usbmuxd2/client-disconnect-exception.patch")); !os.IsNotExist(err) {
		t.Fatal("obsolete usbmuxd2 patch should be removed")
	}
	patch := readRepoFile(t, patchPath)
	for _, marker := range []string{"-\t\tif (chmod(userprefdir, 02775) < 0) {", "umask(0077);", "write_plist_atomic_private", "config_cleanup_temp_files"} {
		if !strings.Contains(patch, marker) {
			t.Fatalf("usbmuxd lockdown patch missing %q", marker)
		}
	}
}
