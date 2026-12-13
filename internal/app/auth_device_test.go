package app

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// newDeviceAuthManager 构造一个带设备信任存储的认证管理器。
// 与 testAuthManager 的区别是把设备存储指向临时目录，便于验证落盘与重启后的行为。
func newDeviceAuthManager(t *testing.T, days int, password string) (*authManager, runtimeConfig) {
	t.Helper()
	return newDeviceAuthManagerWithSwitch(t, days > 0, days, password)
}

// newDeviceAuthManagerWithSwitch 显式指定开关状态，用于验证默认关闭时的行为。
func newDeviceAuthManagerWithSwitch(t *testing.T, enabled bool, days int, password string) (*authManager, runtimeConfig) {
	t.Helper()
	cfg := defaultRuntimeConfig()
	cfg.AuthEnabled = true
	cfg.TrustDeviceEnabled = enabled
	cfg.TrustDeviceDays = days
	cfg.ConfigsRoot, cfg.BackupsRoot = t.TempDir(), t.TempDir()
	manager := newBootstrapAuthManager(cfg)
	manager.passwordHash = sha256.Sum256([]byte(password))
	manager.initDeviceStore(enabled, days, newAppPaths(cfg).TrustedDevicesFile)
	return manager, cfg
}

func newDeviceTestApp(t *testing.T, manager *authManager, cfg runtimeConfig) *application {
	t.Helper()
	app := newApplicationWithRuntime(context.Background(), cfg)
	app.authManager = manager
	app.csrfManager = &csrfManager{token: "installation-token"}
	return app
}

func findCookie(rr *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, cookie := range rr.Result().Cookies() {
		if cookie.Name == name {
			return cookie
		}
	}
	return nil
}

func makeReadOnlyDir(t *testing.T, dir string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root 用户下只读目录权限测试不生效")
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(dir, 0o700)
	})
}

func TestLoginTrustsDeviceAndAuthenticatesWithoutSession(t *testing.T) {
	manager, cfg := newDeviceAuthManager(t, 90, "correct-password")
	handler := newDeviceTestApp(t, manager, cfg).setupRoutes()

	rr := passwordLoginRequest(handler, "correct-password", "installation-token", "/")
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("正确密码应跳转，得到 %d", rr.Code)
	}
	device := findCookie(rr, authDeviceCookieName)
	if device == nil {
		t.Fatal("登录成功响应缺少设备令牌 cookie")
	}
	if !device.HttpOnly {
		t.Fatal("设备令牌必须是 HttpOnly，否则脚本可读")
	}
	if device.SameSite != http.SameSiteLaxMode {
		t.Fatalf("设备令牌应为 SameSite=Lax，得到 %v", device.SameSite)
	}
	if want := 90 * 24 * 60 * 60; device.MaxAge != want {
		t.Fatalf("设备令牌 MaxAge 应为 %d 天，得到 %d 秒", 90, device.MaxAge)
	}
	if device.Secure {
		t.Fatal("HTTP 请求下不能设置 Secure，否则 cookie 不会下发")
	}

	// 只带设备令牌、不带会话 cookie，应可访问受保护接口。
	req := httptest.NewRequest(http.MethodGet, "/api/version", nil)
	req.Header.Set("Accept", "application/json")
	req.AddCookie(device)
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("设备令牌应免密通过，得到 %d", rr.Code)
	}
}

func TestTrustedDeviceHTTPRequestSlidesCookieAndMintsSession(t *testing.T) {
	manager, cfg := newDeviceAuthManager(t, 90, "correct-password")
	handler := newDeviceTestApp(t, manager, cfg).setupRoutes()

	login := passwordLoginRequest(handler, "correct-password", "installation-token", "/")
	device := findCookie(login, authDeviceCookieName)
	if device == nil {
		t.Fatal("登录响应缺少设备令牌")
	}

	// 仅携带设备令牌访问受保护接口：应放行、换发新的 12 小时 session 并同步刷新设备 cookie。
	req := httptest.NewRequest(http.MethodGet, "/api/version", nil)
	req.Header.Set("Accept", "application/json")
	req.AddCookie(device)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("设备令牌应免密通过，得到 %d", rr.Code)
	}

	mintedSession := findCookie(rr, authSessionCookieName)
	if mintedSession == nil || mintedSession.Value == "" || !mintedSession.HttpOnly || mintedSession.SameSite != http.SameSiteStrictMode {
		t.Fatalf("设备令牌免密通过后应补发安全的 iosbk_session: %#v", mintedSession)
	}
	refreshedDevice := findCookie(rr, authDeviceCookieName)
	if refreshedDevice == nil || refreshedDevice.Value != device.Value || refreshedDevice.MaxAge != 90*24*60*60 {
		t.Fatalf("设备令牌免密通过后应同步刷新浏览器 cookie 过期时间: %#v", refreshedDevice)
	}

	// 验证新换发的 iosbk_session 单独可用（后续请求不再触发设备校验）。
	sessionReq := httptest.NewRequest(http.MethodGet, "/api/version", nil)
	sessionReq.Header.Set("Accept", "application/json")
	sessionReq.AddCookie(mintedSession)
	sessionRR := httptest.NewRecorder()
	handler.ServeHTTP(sessionRR, sessionReq)
	if sessionRR.Code != http.StatusOK {
		t.Fatalf("补发的 iosbk_session 应可独立访问受保护接口，得到 %d", sessionRR.Code)
	}
	if findCookie(sessionRR, authDeviceCookieName) != nil {
		t.Fatal("已有有效 session 的请求不应重复下发设备 cookie")
	}
}

func TestLogoutWithOnlyDeviceCookieDoesNotMintSessionAndRevokes(t *testing.T) {
	manager, cfg := newDeviceAuthManager(t, 90, "correct-password")
	handler := newDeviceTestApp(t, manager, cfg).setupRoutes()

	login := passwordLoginRequest(handler, "correct-password", "installation-token", "/")
	device := findCookie(login, authDeviceCookieName)
	if device == nil {
		t.Fatal("登录响应缺少设备令牌")
	}

	logout := httptest.NewRequest(http.MethodPost, "/logout", nil)
	logout.Header.Set(csrfHeader, "installation-token")
	logout.Header.Set("Sec-Fetch-Site", "same-origin")
	logout.AddCookie(device)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, logout)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("仅带设备令牌登出应跳转，得到 %d", rr.Code)
	}
	if clearedDevice := findCookie(rr, authDeviceCookieName); clearedDevice == nil || clearedDevice.MaxAge >= 0 {
		t.Fatalf("登出必须清除设备令牌 cookie: %#v", clearedDevice)
	}
	if sessionCookie := findCookie(rr, authSessionCookieName); sessionCookie == nil || sessionCookie.MaxAge >= 0 || sessionCookie.Value != "" {
		t.Fatalf("登出路径不得再签发新的 session cookie: %#v", sessionCookie)
	}
	if manager.trustedDeviceCount() != 0 {
		t.Fatalf("登出后受信设备数应为 0，得到 %d", manager.trustedDeviceCount())
	}
}

func TestTrustedDeviceSurvivesRestart(t *testing.T) {
	manager, cfg := newDeviceAuthManager(t, 90, "correct-password")
	token, err := manager.trustDevice(time.Now(), "Mozilla/5.0 iPhone Safari", "")
	if err != nil {
		t.Fatal(err)
	}

	// 模拟容器重启：重新构造管理器，只从磁盘恢复。
	restarted := newBootstrapAuthManager(cfg)
	restarted.passwordHash = manager.passwordHash
	restarted.initDeviceStore(cfg.TrustDeviceEnabled, cfg.TrustDeviceDays, newAppPaths(cfg).TrustedDevicesFile)
	if !restarted.validateDevice(token, time.Now()) {
		t.Fatal("重启后设备令牌应仍然有效")
	}
	if got := restarted.trustedDeviceCount(); got != 1 {
		t.Fatalf("重启后应恢复 1 个受信设备，得到 %d", got)
	}
}

func TestPasswordRotationInvalidatesTrustedDevices(t *testing.T) {
	dir := t.TempDir()
	pwFile := filepath.Join(dir, "custom_password")
	if err := os.WriteFile(pwFile, []byte("password-alpha-0123456789abcdef\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := defaultRuntimeConfig()
	cfg.AuthEnabled = true
	cfg.TrustDeviceEnabled = true
	cfg.TrustDeviceDays = 90
	cfg.ConfigsRoot = filepath.Join(dir, "configs")
	cfg.BackupsRoot = filepath.Join(dir, "backups")
	cfg.AdminPasswordFile = pwFile
	paths := newAppPaths(cfg)

	managerA, _, err := newAuthManager(cfg, paths)
	if err != nil {
		t.Fatal(err)
	}
	token, err := managerA.trustDevice(time.Now(), "iPhone Safari", "")
	if err != nil {
		t.Fatal(err)
	}

	// 更换管理员密码并重启（重新调用 newAuthManager）。
	if err := os.WriteFile(pwFile, []byte("password-bravo-0123456789abcdef\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	managerB, _, err := newAuthManager(cfg, paths)
	if err != nil {
		t.Fatal(err)
	}
	if got := managerB.trustedDeviceCount(); got != 0 {
		t.Fatalf("管理员密码更换重启后应作废旧受信设备，得到 %d", got)
	}
	if managerB.validateDevice(token, time.Now()) {
		t.Fatal("管理员密码更换后，旧设备令牌必须被拒绝")
	}
}

func TestRepeatLoginReplacesExistingDeviceCredential(t *testing.T) {
	manager, cfg := newDeviceAuthManager(t, 90, "correct-password")
	handler := newDeviceTestApp(t, manager, cfg).setupRoutes()

	first := passwordLoginRequest(handler, "correct-password", "installation-token", "/")
	token1 := findCookie(first, authDeviceCookieName)
	if token1 == nil {
		t.Fatal("首次登录缺少设备令牌")
	}

	// 同浏览器携带旧设备令牌再次表单登录，应原地替换而不增加设备数。
	form := strings.NewReader("password=correct-password&csrf_token=installation-token&next=%2F")
	req := httptest.NewRequest(http.MethodPost, "/login", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.AddCookie(token1)
	second := httptest.NewRecorder()
	handler.ServeHTTP(second, req)
	if second.Code != http.StatusSeeOther {
		t.Fatalf("重复登录应跳转，得到 %d", second.Code)
	}
	token2 := findCookie(second, authDeviceCookieName)
	if token2 == nil || token2.Value == token1.Value {
		t.Fatalf("重复登录应轮换新的设备令牌: %#v", token2)
	}
	if got := manager.trustedDeviceCount(); got != 1 {
		t.Fatalf("重复登录替换后设备数应仍为 1，得到 %d", got)
	}

	// 旧令牌应立即失效，新令牌应有效。
	oldReq := httptest.NewRequest(http.MethodGet, "/api/version", nil)
	oldReq.Header.Set("Accept", "application/json")
	oldReq.AddCookie(token1)
	oldRR := httptest.NewRecorder()
	handler.ServeHTTP(oldRR, oldReq)
	if oldRR.Code != http.StatusUnauthorized {
		t.Fatalf("被替换的旧设备令牌应返回 401，得到 %d", oldRR.Code)
	}

	newReq := httptest.NewRequest(http.MethodGet, "/api/version", nil)
	newReq.Header.Set("Accept", "application/json")
	newReq.AddCookie(token2)
	newRR := httptest.NewRecorder()
	handler.ServeHTTP(newRR, newReq)
	if newRR.Code != http.StatusOK {
		t.Fatalf("轮换后的新设备令牌应返回 200，得到 %d", newRR.Code)
	}
}

func TestTrustedDeviceExpiresAfterLifetime(t *testing.T) {
	manager, _ := newDeviceAuthManager(t, 90, "correct-password")
	now := time.Now()
	valid, err := manager.trustDevice(now, "Safari", "")
	if err != nil {
		t.Fatal(err)
	}
	if !manager.validateDevice(valid, now.Add(89*24*time.Hour)) {
		t.Fatal("有效期内应通过")
	}
	// 滑动续期只看“最后使用时间”，因此验证过期必须换一个期间未被使用的令牌。
	idle, err := manager.trustDevice(now, "iPad", "")
	if err != nil {
		t.Fatal(err)
	}
	if manager.validateDevice(idle, now.Add(90*24*time.Hour+time.Second)) {
		t.Fatal("超过有效期应拒绝")
	}
}

func TestTrustedDeviceSlidesOnUse(t *testing.T) {
	manager, _ := newDeviceAuthManager(t, 90, "correct-password")
	now := time.Now()
	token, err := manager.trustDevice(now, "Safari", "")
	if err != nil {
		t.Fatal(err)
	}
	// 每 60 天使用一次，应持续有效（滑动续期）。
	for _, offset := range []time.Duration{60, 120, 180} {
		if !manager.validateDevice(token, now.Add(offset*24*time.Hour)) {
			t.Fatalf("第 %d 天使用时应通过滑动续期", int(offset))
		}
	}
}

func TestRevokeDeviceRequiresMatchingSecretAndFailsOnPersistError(t *testing.T) {
	manager, cfg := newDeviceAuthManager(t, 90, "correct-password")
	handler := newDeviceTestApp(t, manager, cfg).setupRoutes()

	login := passwordLoginRequest(handler, "correct-password", "installation-token", "/")
	device := findCookie(login, authDeviceCookieName)
	session := findSessionCookie(t, login)
	if device == nil {
		t.Fatal("登录响应缺少设备令牌")
	}

	// 错误的 secret 不应撤销真实记录。
	id, _, _ := strings.Cut(device.Value, ".")
	tampered := id + "." + base64.RawURLEncoding.EncodeToString(make([]byte, authDeviceSecretBytes))
	revoked, err := manager.revokeDevice(tampered, time.Now())
	if err != nil || revoked {
		t.Fatalf("篡改 secret 不得撤销真实设备，got revoked=%v err=%v", revoked, err)
	}
	if manager.trustedDeviceCount() != 1 {
		t.Fatal("篡改 secret 撤销尝试不应减少受信设备数")
	}

	// 将配置目录设为只读，使撤销落盘失败，/logout 应返回 500 且不清除设备 cookie，避免重启复活。
	makeReadOnlyDir(t, cfg.ConfigsRoot)
	logout := httptest.NewRequest(http.MethodPost, "/logout", nil)
	logout.Header.Set(csrfHeader, "installation-token")
	logout.Header.Set("Sec-Fetch-Site", "same-origin")
	logout.AddCookie(session)
	logout.AddCookie(device)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, logout)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("撤销写盘失败时 /logout 应返回 500 以便重试，得到 %d", rr.Code)
	}
	if cleared := findCookie(rr, authDeviceCookieName); cleared != nil {
		t.Fatalf("撤销写盘失败时不得清除设备 cookie: %#v", cleared)
	}
	if manager.trustedDeviceCount() != 1 {
		t.Fatal("撤销写盘失败时内存记录应与磁盘保持一致")
	}
}

func TestRevokedDeviceIsRejected(t *testing.T) {
	manager, _ := newDeviceAuthManager(t, 90, "correct-password")
	token, err := manager.trustDevice(time.Now(), "Safari", "")
	if err != nil {
		t.Fatal(err)
	}
	revoked, err := manager.revokeDevice(token, time.Now())
	if err != nil || !revoked {
		t.Fatalf("撤销已存在的设备应返回 true, nil，得到 %v, %v", revoked, err)
	}
	if manager.validateDevice(token, time.Now()) {
		t.Fatal("已撤销的设备令牌必须被拒绝")
	}
	revoked, err = manager.revokeDevice(token, time.Now())
	if err != nil || revoked {
		t.Fatalf("重复撤销应返回 false, nil，得到 %v, %v", revoked, err)
	}
}

func TestTamperedDeviceSecretIsRejected(t *testing.T) {
	manager, _ := newDeviceAuthManager(t, 90, "correct-password")
	token, err := manager.trustDevice(time.Now(), "Safari", "")
	if err != nil {
		t.Fatal(err)
	}
	id, _, ok := strings.Cut(token, ".")
	if !ok {
		t.Fatal("设备令牌格式应为 id.secret")
	}
	if manager.validateDevice(id+".AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", time.Now()) {
		t.Fatal("secret 被替换后必须拒绝")
	}
	if manager.validateDevice(id, time.Now()) {
		t.Fatal("缺少 secret 的令牌必须拒绝")
	}
	if manager.validateDevice("", time.Now()) {
		t.Fatal("空令牌必须拒绝")
	}
}

func TestTrustedDeviceCapTrimOnLoadAndRollbackOnFullDiskFailure(t *testing.T) {
	manager, cfg := newDeviceAuthManager(t, 90, "correct-password")
	now := time.Now()
	tokens := make([]string, 0, maxTrustedDevices)
	for i := 0; i < maxTrustedDevices; i++ {
		tok, err := manager.trustDevice(now.Add(time.Duration(i)*time.Minute), fmt.Sprintf("Device-%02d", i), "")
		if err != nil {
			t.Fatal(err)
		}
		tokens = append(tokens, tok)
	}
	if got := manager.trustedDeviceCount(); got != maxTrustedDevices {
		t.Fatalf("预期 %d 台设备，得到 %d", maxTrustedDevices, got)
	}

	// 在满额状态下制造写入失败：第 33 次签发失败时，原有 32 台设备必须全部保留。
	makeReadOnlyDir(t, cfg.ConfigsRoot)
	if _, err := manager.trustDevice(now.Add(time.Hour), "Blocked-Device", ""); err == nil {
		t.Fatal("只读目录下签发新设备应返回错误")
	}
	if got := manager.trustedDeviceCount(); got != maxTrustedDevices {
		t.Fatalf("满额写入失败后不应丢失已有设备，期望 %d，得到 %d", maxTrustedDevices, got)
	}
	if !manager.validateDevice(tokens[0], now.Add(time.Hour)) {
		t.Fatal("满额写入失败后最旧的合法设备也应继续保持信任")
	}

	// 恢复目录权限并构造超限（40 条）合法文件，验证加载时确定性裁剪至 32 条。
	if err := os.Chmod(cfg.ConfigsRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	extraList := make([]trustedDevice, 0, maxTrustedDevices+8)
	for i := 0; i < maxTrustedDevices+8; i++ {
		rawID := make([]byte, authDeviceIDBytes)
		rawID[0] = byte(i)
		id := base64.RawURLEncoding.EncodeToString(rawID)
		digest := manager.deviceSecretDigest(fmt.Sprintf("secret-%d", i))
		extraList = append(extraList, trustedDevice{
			ID:         id,
			SecretHash: hex.EncodeToString(digest[:]),
			Label:      fmt.Sprintf("D%d", i),
			CreatedAt:  now,
			LastUsedAt: now.Add(time.Duration(i) * time.Minute),
		})
	}
	encoded, err := json.MarshalIndent(trustedDeviceFile{
		SchemaVersion: authDeviceSchemaVersion,
		AuthBinding:   manager.deviceAuthBinding(),
		Devices:       extraList,
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newAppPaths(cfg).TrustedDevicesFile, encoded, 0o600); err != nil {
		t.Fatal(err)
	}

	reloaded := newBootstrapAuthManager(cfg)
	reloaded.passwordHash = manager.passwordHash
	reloaded.initDeviceStore(true, 90, newAppPaths(cfg).TrustedDevicesFile)
	if got := reloaded.trustedDeviceCount(); got != maxTrustedDevices {
		t.Fatalf("超限文件加载后应裁剪到 %d 条，得到 %d", maxTrustedDevices, got)
	}
	// 最旧的 8 条（0..7）应被裁掉，最新的（8..39）保留。
	for i := 0; i < 8; i++ {
		if _, exists := reloaded.devices[extraList[i].ID]; exists {
			t.Fatalf("超限裁剪应移除较旧记录 %d", i)
		}
	}
	for i := 8; i < len(extraList); i++ {
		if _, exists := reloaded.devices[extraList[i].ID]; !exists {
			t.Fatalf("超限裁剪应保留较新记录 %d", i)
		}
	}
}

func TestTrustedDeviceFlushThrottleBackoffAndMonotonicLastUsed(t *testing.T) {
	manager, cfg := newDeviceAuthManager(t, 90, "correct-password")
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	token, err := manager.trustDevice(t0, "Safari", "")
	if err != nil {
		t.Fatal(err)
	}
	id, _, _ := strings.Cut(token, ".")

	// 10 分钟内的验证在节流窗口内，不应触发刷盘；先推进 10 分钟再传入更早时间 t0+2m，LastUsedAt 不得倒退。
	t10 := t0.Add(10 * time.Minute)
	if !manager.validateDevice(token, t10) {
		t.Fatal("t10 验证应通过")
	}
	if !manager.validateDevice(token, t0.Add(2*time.Minute)) {
		t.Fatal("乱序时间验证应通过")
	}
	manager.deviceMu.Lock()
	gotLastUsed := manager.devices[id].LastUsedAt
	flushedAt := manager.deviceFlushedAt
	manager.deviceMu.Unlock()
	if !gotLastUsed.Equal(t10) {
		t.Fatalf("LastUsedAt 不得倒退，期望 %v，得到 %v", t10, gotLastUsed)
	}
	if !flushedAt.Equal(t0) {
		t.Fatalf("节流窗口内不应刷盘，deviceFlushedAt 应仍为 %v，得到 %v", t0, flushedAt)
	}

	// 超过 30 分钟后（且模拟未来时间而非真实 time.Now()），应以入参 t35 精确刷盘并更新 deviceFlushedAt。
	t35 := t0.Add(35 * time.Minute)
	if !manager.validateDevice(token, t35) {
		t.Fatal("t35 验证应通过")
	}
	manager.deviceMu.Lock()
	flushedAt = manager.deviceFlushedAt
	dirty := manager.deviceDirty
	manager.deviceMu.Unlock()
	if !flushedAt.Equal(t35) || dirty {
		t.Fatalf("超过节流窗口后应使用传入时间刷盘并清除 dirty: flushedAt=%v dirty=%v", flushedAt, dirty)
	}

	// 写入失败应设置 5 分钟退避，退避期内不再重复尝试写盘。
	makeReadOnlyDir(t, cfg.ConfigsRoot)
	t70 := t35.Add(35 * time.Minute)
	if !manager.validateDevice(token, t70) {
		t.Fatal("写盘失败不应阻断设备认证")
	}
	manager.deviceMu.Lock()
	retryAfter := manager.deviceFlushRetryAfter
	manager.deviceMu.Unlock()
	if !retryAfter.Equal(t70.Add(authDeviceFlushBackoff)) {
		t.Fatalf("写盘失败应设置 5 分钟退避，期望 %v，得到 %v", t70.Add(authDeviceFlushBackoff), retryAfter)
	}

	// 并发读写竞态测试（配合 -race 验证）。
	_ = os.Chmod(cfg.ConfigsRoot, 0o700)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			manager.validateDevice(token, t70.Add(time.Duration(idx+10)*time.Minute))
			_, _ = manager.trustDevice(t70.Add(time.Duration(idx+20)*time.Minute), "Worker", "")
		}(i)
	}
	wg.Wait()
}

func TestTrustedDeviceFilePermissionsNoPlaintextAndHTTPSCookie(t *testing.T) {
	manager, cfg := newDeviceAuthManager(t, 90, "correct-password")
	handler := newDeviceTestApp(t, manager, cfg).setupRoutes()

	form := strings.NewReader("password=correct-password&csrf_token=installation-token&next=%2F")
	req := httptest.NewRequest(http.MethodPost, "/login", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("X-Forwarded-Proto", "https")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	device := findCookie(rr, authDeviceCookieName)
	if device == nil || !device.Secure {
		t.Fatalf("HTTPS 代理请求应设置 Secure=true: %#v", device)
	}

	paths := newAppPaths(cfg)
	info, err := os.Stat(paths.TrustedDevicesFile)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("受信设备文件权限应为 0600，得到 %o", perm)
	}
	raw, err := os.ReadFile(paths.TrustedDevicesFile)
	if err != nil {
		t.Fatal(err)
	}
	_, secret, ok := strings.Cut(device.Value, ".")
	if !ok || strings.Contains(string(raw), secret) {
		t.Fatal("持久化文件不得包含设备明文 secret")
	}
	if strings.Contains(string(raw), "correct-password") {
		t.Fatal("持久化文件不得包含管理员密码")
	}
}

func TestDeviceTrustIsOptIn(t *testing.T) {
	// 默认部署（未开启开关）即使配置了有效期，也不能签发或识别设备凭据。
	if defaults := defaultRuntimeConfig(); defaults.TrustDeviceEnabled {
		t.Fatal("设备信任默认必须关闭")
	}
	manager, cfg := newDeviceAuthManagerWithSwitch(t, false, 90, "correct-password")
	if manager.deviceTrustEnabled() {
		t.Fatal("未开启 IOSBK_TRUST_DEVICE_ENABLED 时不应启用设备信任")
	}
	if _, err := manager.trustDevice(time.Now(), "Safari", ""); err == nil {
		t.Fatal("未开启开关时不应签发设备令牌")
	}
	if manager.trustedDeviceCount() != 0 {
		t.Fatal("未开启开关时不应加载设备文件")
	}
	handler := newDeviceTestApp(t, manager, cfg).setupRoutes()
	login := passwordLoginRequest(handler, "correct-password", "installation-token", "/")
	if login.Code != http.StatusSeeOther {
		t.Fatalf("关闭设备信任不影响登录，得到 %d", login.Code)
	}
	if findCookie(login, authDeviceCookieName) != nil {
		t.Fatal("关闭状态登录响应不应包含设备令牌")
	}

	// 打开开关后同一份配置立即可用（重启生效）。
	enabled, enabledCfg := newDeviceAuthManagerWithSwitch(t, true, 90, "correct-password")
	if !enabled.deviceTrustEnabled() {
		t.Fatal("开启开关后应启用设备信任")
	}
	token, err := enabled.trustDevice(time.Now(), "Safari", "")
	if err != nil || token == "" {
		t.Fatalf("开启开关后应能签发设备令牌，得到 %v", err)
	}
	if !enabled.validateDevice(token, time.Now()) {
		t.Fatal("开启开关后签发的令牌应有效")
	}
	if enabledCfg.TrustDeviceDays != 90 {
		t.Fatalf("有效期应沿用配置值，得到 %d", enabledCfg.TrustDeviceDays)
	}
}

func TestDeviceTrustDisabledWhenAuthDisabled(t *testing.T) {
	cfg := defaultRuntimeConfig()
	cfg.AuthEnabled = false
	cfg.TrustDeviceEnabled = true
	cfg.TrustDeviceDays = 90
	cfg.ConfigsRoot, cfg.BackupsRoot = t.TempDir(), t.TempDir()
	paths := newAppPaths(cfg)

	manager, _, err := newAuthManager(cfg, paths)
	if err != nil {
		t.Fatal(err)
	}
	if manager.deviceTrustEnabled() {
		t.Fatal("关闭认证时不应启用设备信任")
	}
	if _, err := os.Stat(paths.TrustedDevicesFile); !os.IsNotExist(err) {
		t.Fatalf("关闭认证时不应创建或读取设备文件，得到 %v", err)
	}
}

func TestDefaultOffLogoutDoesNotEmitDeviceCookieClearHeader(t *testing.T) {
	manager, cfg := newDeviceAuthManagerWithSwitch(t, false, 90, "correct-password")
	handler := newDeviceTestApp(t, manager, cfg).setupRoutes()

	login := passwordLoginRequest(handler, "correct-password", "installation-token", "/")
	session := findSessionCookie(t, login)

	logout := httptest.NewRequest(http.MethodPost, "/logout", nil)
	logout.Header.Set(csrfHeader, "installation-token")
	logout.Header.Set("Sec-Fetch-Site", "same-origin")
	logout.AddCookie(session)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, logout)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("默认关闭时登出应跳转，得到 %d", rr.Code)
	}
	if findCookie(rr, authDeviceCookieName) != nil {
		t.Fatal("默认关闭且请求未携带设备 cookie 时，登出不应多余下发设备 cookie 清除头")
	}
}

func TestLogoutRevokesDeviceToken(t *testing.T) {
	manager, cfg := newDeviceAuthManager(t, 90, "correct-password")
	handler := newDeviceTestApp(t, manager, cfg).setupRoutes()

	login := passwordLoginRequest(handler, "correct-password", "installation-token", "/")
	device := findCookie(login, authDeviceCookieName)
	session := findSessionCookie(t, login)
	if device == nil {
		t.Fatal("登录响应缺少设备令牌")
	}

	logout := httptest.NewRequest(http.MethodPost, "/logout", nil)
	logout.Header.Set(csrfHeader, "installation-token")
	logout.Header.Set("Sec-Fetch-Site", "same-origin")
	logout.AddCookie(session)
	logout.AddCookie(device)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, logout)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("登出应跳转，得到 %d", rr.Code)
	}
	if cleared := findCookie(rr, authDeviceCookieName); cleared == nil || cleared.MaxAge >= 0 {
		t.Fatal("登出必须清除设备令牌 cookie")
	}

	// 复用被撤销的令牌访问受保护接口，必须重新登录。
	after := httptest.NewRequest(http.MethodGet, "/api/version", nil)
	after.Header.Set("Accept", "application/json")
	after.AddCookie(device)
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, after)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("登出后设备令牌应失效，得到 %d", rr.Code)
	}
}

func TestCorruptDeviceFileDoesNotBlockStartup(t *testing.T) {
	cfg := defaultRuntimeConfig()
	cfg.AuthEnabled = true
	cfg.TrustDeviceEnabled = true
	cfg.ConfigsRoot, cfg.BackupsRoot = t.TempDir(), t.TempDir()
	paths := newAppPaths(cfg)
	if err := os.MkdirAll(filepath.Dir(paths.TrustedDevicesFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.TrustedDevicesFile, []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}

	manager, _, err := newAuthManager(cfg, paths)
	if err != nil {
		t.Fatalf("设备文件损坏不应阻断启动，得到 %v", err)
	}
	if manager.trustedDeviceCount() != 0 {
		t.Fatal("损坏文件应按无受信设备处理")
	}
	// 降级后仍应能重新信任设备，并覆盖损坏文件。
	if _, err := manager.trustDevice(time.Now(), "Safari", ""); err != nil {
		t.Fatalf("降级后应能重新签发设备令牌，得到 %v", err)
	}
	if manager.trustedDeviceCount() != 1 {
		t.Fatal("重新信任后应有 1 个受信设备")
	}
}

func TestDeviceLabelStripsControlCharactersAndTruncates(t *testing.T) {
	if got := deviceLabel("Safari\x00\x1b[31m"); strings.ContainsAny(got, "\x00\x1b") {
		t.Fatalf("设备标签不应包含控制字符: %q", got)
	}
	long := strings.Repeat("a", authDeviceLabelLimit+50)
	if got := deviceLabel(long); len(got) != authDeviceLabelLimit {
		t.Fatalf("超长 UA 应截断到 %d，得到 %d", authDeviceLabelLimit, len(got))
	}
}
