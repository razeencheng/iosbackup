package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func shortcutsPageRequest(t *testing.T, app *application, path, locale string) *httptest.ResponseRecorder {
	t.Helper()
	app.authManager = testAuthManager("shortcuts-test")
	req := httptest.NewRequest(http.MethodGet, path, nil)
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
		{"en", []string{">Trigger backups from Shortcuts</div>", `aria-label="Console"`, ">Create trigger URL</span>", "用户命名的 iPhone"}, []string{"用快捷指令触发备份"}},
		{"zh-CN", []string{">用快捷指令触发备份</div>", `aria-label="备份控制台"`, ">生成触发链接</span>", "用户命名的 iPhone"}, []string{">Trigger backups from Shortcuts</div>"}},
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
		})
	}
}

func TestShortcutsPageShowsCopyableURLOnceEnabled(t *testing.T) {
	app := newHookTestApp(t)
	creds, _, err := app.rotateHookToken(0)
	if err != nil {
		t.Fatal(err)
	}
	rr := shortcutsPageRequest(t, app, "/shortcuts", "zh-CN")
	body := rr.Body.String()
	if !strings.Contains(body, "/hooks/backup?token="+creds.Token) {
		t.Fatal("启用后页面应展示可直接粘贴的完整链接")
	}
	if !strings.Contains(body, "/hooks/status?token="+creds.Token) {
		t.Fatal("页面应同时给出状态查询链接")
	}
	if rr.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("带令牌的页面禁止缓存，得到 %q", rr.Header().Get("Cache-Control"))
	}
}

func TestShortcutsEntryIsListedInConsoleMenu(t *testing.T) {
	app := newHookTestApp(t)
	rr := shortcutsPageRequest(t, app, "/", "en")
	if rr.Code != http.StatusOK {
		t.Fatalf("控制台状态 = %d", rr.Code)
	}
	if body := rr.Body.String(); !strings.Contains(body, `href="/shortcuts"`) || !strings.Contains(body, `data-i18n="menu.shortcuts"`) {
		t.Fatal("控制台菜单应提供快捷指令入口")
	}
}

func TestShortcutsPageRequiresSession(t *testing.T) {
	app := newHookTestApp(t)
	rr := hookRequest(app.setupRoutes(), http.MethodGet, "/shortcuts")
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("未登录应 401，得到 %d", rr.Code)
	}
}
