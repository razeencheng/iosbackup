package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func shortcutsPageRequest(t *testing.T, app *application, path, locale string) *httptest.ResponseRecorder {
	t.Helper()
	return shortcutsPageRequestWithHost(t, app, "10.0.1.5:9000", path, locale)
}

func shortcutsPageRequestWithHost(t *testing.T, app *application, host, path, locale string) *httptest.ResponseRecorder {
	t.Helper()
	app.authManager = testAuthManager("shortcuts-test")
	req := httptest.NewRequest(http.MethodGet, "http://"+host+path, nil)
	req.SetBasicAuth("iosbackup", "shortcuts-test")
	req.Header.Set("Accept-Language", locale)
	rr := httptest.NewRecorder()
	app.setupRoutes().ServeHTTP(rr, req)
	return rr
}

func TestShortcutsPageRendersBeforeJavaScript(t *testing.T) {
	app := newHookTestApp(t)
	app.devices["CONTROL"].Name = "用户命名的 iPhone"

	for _, tc := range []struct {
		locale string
		want   []string
		reject []string
	}{
		{"en", []string{">Trigger backups from Shortcuts</div>", `aria-label="Console"`, ">Create trigger URL</span>", `id="result"`, "用户命名的 iPhone"}, []string{"用快捷指令触发备份"}},
		{"zh-CN", []string{">用快捷指令触发备份</div>", `aria-label="备份控制台"`, ">生成触发链接</span>", `id="result"`, "用户命名的 iPhone"}, []string{">Trigger backups from Shortcuts</div>"}},
	} {
		t.Run(tc.locale, func(t *testing.T) {
			rr := shortcutsPageRequest(t, app, "/shortcuts", tc.locale)
			if rr.Code != http.StatusOK {
				t.Fatalf("页面状态 = %d: %s", rr.Code, rr.Body.String())
			}
			body := rr.Body.String()
			for _, want := range tc.want {
				if !strings.Contains(body, want) {
					t.Errorf("%s 缺少 %q", tc.locale, want)
				}
			}
			for _, reject := range tc.reject {
				if strings.Contains(body, reject) {
					t.Errorf("%s 出现错误语言文案 %q", tc.locale, reject)
				}
			}
			if strings.Contains(body, `id="hookUrl"`) {
				t.Error("未生成令牌时页面不应出现可复制的链接")
			}
			// 动态计数节点不得带无参 data-i18n，避免切语言时把数字覆盖成 {online}/{total}。
			if strings.Contains(body, `data-i18n="shortcuts.onlineCount"`) || strings.Contains(body, `data-i18n="shortcuts.rotatedCount"`) {
				t.Error("带参数的计数节点不应使用无参 data-i18n")
			}
		})
	}
}

func TestShortcutsPageBindsEachDeviceToItsOwnURL(t *testing.T) {
	app := newHookTestApp(t)
	app.devices["SECOND"] = &device{UDID: "SECOND", Name: "Second phone", IsOnline: false}
	creds, _, err := app.rotateHookToken(0)
	if err != nil {
		t.Fatal(err)
	}
	rr := shortcutsPageRequest(t, app, "/shortcuts", "zh-CN")
	body := rr.Body.String()

	for _, udid := range []string{"CONTROL", "SECOND"} {
		deviceID := hookDeviceID(udid)
		if !strings.Contains(body, "/hooks/backup/"+deviceID+"?token="+creds.Token) {
			t.Fatalf("缺少 %s 对应 SHA-1(%s) 的绑定链接", udid, deviceID)
		}
		if !strings.Contains(body, "/hooks/status/"+deviceID+"?token="+creds.Token) {
			t.Fatalf("缺少 %s 对应 SHA-1(%s) 的状态链接", udid, deviceID)
		}
		if !strings.Contains(body, `<code class="iosbk-code">`+deviceID+`</code>`) {
			t.Fatalf("设备区块应展示 SHA-1 设备 ID %s", deviceID)
		}
		if strings.Contains(body, udid) {
			t.Fatalf("快捷指令页面不应暴露原始设备 UDID %q", udid)
		}
	}
	if !strings.Contains(body, `curl -s -X POST -H "Authorization: Bearer `+creds.Token+`" "http://10.0.1.5:9000/hooks/backup/`+hookDeviceID("SECOND")+`"`) &&
		!strings.Contains(body, `curl -s -X POST -H "Authorization: Bearer `+creds.Token+`" "http://10.0.1.5:9000/hooks/backup/`+hookDeviceID("CONTROL")+`"`) {
		t.Fatal("命令行示例应展示 POST 与 Bearer 头写法及 SHA-1 绑定路径")
	}
	if !strings.Contains(body, "所有设备的链接共用同一 Token，通过设备 ID 区分设备，请妥善保管。") {
		t.Fatal("应展示合并后的简洁令牌说明")
	}
	if !strings.Contains(body, "扫码可在 Safari 确认备份，也可复制链接用于 POST 快捷指令，或直接点击“立即试一次”。") {
		t.Fatal("应展示合并后的简洁扫码与试用说明")
	}
	if rr.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("带令牌的页面禁止缓存，得到 %q", rr.Header().Get("Cache-Control"))
	}
}

func TestShortcutsPageRendersOneQRCodePerDeviceAndHandlesOversizedURL(t *testing.T) {
	app := newHookTestApp(t)
	if _, _, err := app.rotateHookToken(0); err != nil {
		t.Fatal(err)
	}
	body := shortcutsPageRequest(t, app, "/shortcuts", "zh-CN").Body.String()
	if got := strings.Count(body, "<svg xmlns=\"http://www.w3.org/2000/svg\""); got != 1 {
		t.Fatalf("单台设备应有 1 张二维码，得到 %d", got)
	}
	if !strings.Contains(body, `class="qrcell" role="img"`) {
		t.Fatal("二维码应带 role=img 与无障碍标签")
	}

	app.devices["SECOND"] = &device{UDID: "SECOND", Name: "Second phone", IsOnline: true}
	body = shortcutsPageRequest(t, app, "/shortcuts", "zh-CN").Body.String()
	if got := strings.Count(body, "<svg xmlns=\"http://www.w3.org/2000/svg\""); got != 2 {
		t.Fatalf("两台设备应有 2 张二维码，得到 %d", got)
	}

	// 超长域名超过 213 字节上限时，不得渲染空的 role="img" 容器，而应显示降级提示。
	longHost := strings.Repeat("subdomain.", 18) + "example.com:9000"
	longBody := shortcutsPageRequestWithHost(t, app, longHost, "/shortcuts", "en").Body.String()
	if strings.Contains(longBody, `class="qrcell"`) {
		t.Fatal("超长链接无法生成二维码时不应渲染空 .qrcell 容器")
	}
	if !strings.Contains(longBody, `data-i18n="shortcuts.qrUnavailable"`) {
		t.Fatal("超长链接应展示二维码不可用提示")
	}
}

func TestShortcutsPageAllowsRecoveryFromCorruptCredentialsAndWarnsOnLoopback(t *testing.T) {
	app := newHookTestApp(t)
	if err := app.secretStore.SetSecret(hookSecretKey, "{corrupt-json"); err != nil {
		t.Fatal(err)
	}
	rr := shortcutsPageRequest(t, app, "/shortcuts", "en")
	if rr.Code != http.StatusOK {
		t.Fatalf("凭据损坏时页面应允许恢复而非 500，得到 %d", rr.Code)
	}
	body := rr.Body.String()
	if !strings.Contains(body, `data-i18n="shortcuts.corruptTitle"`) || !strings.Contains(body, `onclick="act('rotate', this)"`) {
		t.Fatal("凭据损坏时应提供重新生成恢复入口")
	}

	// 恢复正常令牌后，通过 localhost 访问应显示回环地址提醒。
	if _, _, err := app.rotateHookToken(0); err != nil {
		t.Fatal(err)
	}
	loopbackBody := shortcutsPageRequestWithHost(t, app, "127.0.0.1:9000", "/shortcuts", "zh-CN").Body.String()
	if !strings.Contains(loopbackBody, `id="loopbackWarn"`) || !strings.Contains(loopbackBody, "127.0.0.1:9000") {
		t.Fatal("通过回环地址访问时应提示改为局域网地址")
	}
}

func TestShortcutsPageFallsBackToGenericURLWithoutDevices(t *testing.T) {
	app := newHookTestApp(t)
	creds, _, err := app.rotateHookToken(0)
	if err != nil {
		t.Fatal(err)
	}
	delete(app.devices, "CONTROL")
	body := shortcutsPageRequest(t, app, "/shortcuts", "en").Body.String()
	if !strings.Contains(body, `id="hookUrl"`) || !strings.Contains(body, "/hooks/backup?token="+creds.Token) {
		t.Fatal("没有设备时仍应给出通用链接")
	}
	if !strings.Contains(body, "<svg xmlns=\"http://www.w3.org/2000/svg\"") {
		t.Fatal("没有设备时通用链接也应带二维码")
	}
}

func TestShortcutsEntryIsListedInConsoleMenu(t *testing.T) {
	app := newHookTestApp(t)
	for _, route := range []string{"/", "/notifications", "/onboarding"} {
		rr := shortcutsPageRequest(t, app, route, "en")
		if rr.Code != http.StatusOK {
			t.Fatalf("%s 状态 = %d", route, rr.Code)
		}
		if body := rr.Body.String(); !strings.Contains(body, `href="/shortcuts"`) || !strings.Contains(body, `data-i18n="menu.shortcuts"`) {
			t.Fatalf("%s 齿轮菜单应提供快捷指令入口", route)
		}
	}
}

func TestShortcutsPageRequiresSession(t *testing.T) {
	app := newHookTestApp(t)
	rr := hookRequest(app.setupRoutes(), http.MethodGet, "/shortcuts")
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("未登录应 401，得到 %d", rr.Code)
	}
}
