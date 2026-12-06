package app

import (
	"context"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

func TestTrustedDeviceSurvivesRestart(t *testing.T) {
	manager, cfg := newDeviceAuthManager(t, 90, "correct-password")
	token, err := manager.trustDevice(time.Now(), "Mozilla/5.0 iPhone Safari")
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

func TestTrustedDeviceExpiresAfterLifetime(t *testing.T) {
	manager, _ := newDeviceAuthManager(t, 90, "correct-password")
	now := time.Now()
	valid, err := manager.trustDevice(now, "Safari")
	if err != nil {
		t.Fatal(err)
	}
	if !manager.validateDevice(valid, now.Add(89*24*time.Hour)) {
		t.Fatal("有效期内应通过")
	}
	// 滑动续期只看“最后使用时间”，因此验证过期必须换一个期间未被使用的令牌。
	idle, err := manager.trustDevice(now, "iPad")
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
	token, err := manager.trustDevice(now, "Safari")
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

func TestRevokedDeviceIsRejected(t *testing.T) {
	manager, _ := newDeviceAuthManager(t, 90, "correct-password")
	token, err := manager.trustDevice(time.Now(), "Safari")
	if err != nil {
		t.Fatal(err)
	}
	if !manager.revokeDevice(token) {
		t.Fatal("撤销已存在的设备应返回 true")
	}
	if manager.validateDevice(token, time.Now()) {
		t.Fatal("已撤销的设备令牌必须被拒绝")
	}
	if manager.revokeDevice(token) {
		t.Fatal("重复撤销应返回 false")
	}
}

func TestTamperedDeviceSecretIsRejected(t *testing.T) {
	manager, _ := newDeviceAuthManager(t, 90, "correct-password")
	token, err := manager.trustDevice(time.Now(), "Safari")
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

func TestDeviceTrustIsOptIn(t *testing.T) {
	// 默认部署（未开启开关）即使配置了有效期，也不能签发或识别设备凭据。
	if defaults := defaultRuntimeConfig(); defaults.TrustDeviceEnabled {
		t.Fatal("设备信任默认必须关闭")
	}
	manager, cfg := newDeviceAuthManagerWithSwitch(t, false, 90, "correct-password")
	if manager.deviceTrustEnabled() {
		t.Fatal("未开启 IOSBK_TRUST_DEVICE_ENABLED 时不应启用设备信任")
	}
	if _, err := manager.trustDevice(time.Now(), "Safari"); err == nil {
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
	token, err := enabled.trustDevice(time.Now(), "Safari")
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

func TestDeviceTrustHonoursZeroDays(t *testing.T) {
	manager, cfg := newDeviceAuthManager(t, 0, "correct-password")
	if manager.deviceTrustEnabled() {
		t.Fatal("IOSBK_TRUST_DEVICE_DAYS=0 时应关闭设备信任")
	}
	if _, err := manager.trustDevice(time.Now(), "Safari"); err == nil {
		t.Fatal("关闭状态不应签发设备令牌")
	}
	handler := newDeviceTestApp(t, manager, cfg).setupRoutes()
	rr := passwordLoginRequest(handler, "correct-password", "installation-token", "/")
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("关闭设备信任不影响登录，得到 %d", rr.Code)
	}
	if findCookie(rr, authDeviceCookieName) != nil {
		t.Fatal("关闭状态登录响应不应包含设备令牌")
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
	if _, err := manager.trustDevice(time.Now(), "Safari"); err != nil {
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
