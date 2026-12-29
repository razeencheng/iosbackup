package app

import (
	"net/http"
	"strings"
	"testing"
)

func TestAutoAuthPageRendersBilingualAndKeepsToolButtonOutOfTopbar(t *testing.T) {
	app := newAutoAuthTestApp(t, nil)

	for _, tc := range []struct {
		locale string
		want   []string
		reject []string
	}{
		{
			locale: "en",
			want:   []string{">Unlock Companion</div>", ">Linked Devices</h2>", ">Flash &amp; Setup Tool</span>", `href="/auto-auth"`, `aria-current="page"`},
			reject: []string{">解锁伴侣</div>"},
		},
		{
			locale: "zh-CN",
			want:   []string{">解锁伴侣</div>", ">已关联设备</h2>", ">刷机与配网工具</span>", `href="/auto-auth"`, `aria-current="page"`},
			reject: []string{">Unlock Companion</div>"},
		},
	} {
		t.Run(tc.locale, func(t *testing.T) {
			rr := shortcutsPageRequest(t, app, "/auto-auth", tc.locale)
			if rr.Code != http.StatusOK {
				t.Fatalf("GET /auto-auth status = %d: %s", rr.Code, rr.Body.String())
			}
			body := rr.Body.String()
			for _, w := range tc.want {
				if !strings.Contains(body, w) {
					t.Errorf("%s missing %q", tc.locale, w)
				}
			}
			for _, r := range tc.reject {
				if strings.Contains(body, r) {
					t.Errorf("%s unexpected wrong-locale text %q", tc.locale, r)
				}
			}
			// The Flash & Setup Tool button must NEVER appear inside <header class="iosbk-topbar">…</header>.
			headerEnd := strings.Index(body, "</header>")
			toolPos := strings.Index(body, `data-i18n="autoauth.openTool"`)
			if headerEnd < 0 || toolPos < 0 || toolPos < headerEnd {
				t.Fatalf("Flash & Setup Tool button must appear only inside page body after </header> (headerEnd=%d toolPos=%d)", headerEnd, toolPos)
			}
			// Dynamic bound badge must not carry bare data-i18n="autoauth.boundCount".
			if strings.Contains(body, `data-i18n="autoauth.boundCount"`) {
				t.Error("interpolated boundCount badge must not use bare data-i18n")
			}
		})
	}
}

func TestAutoAuthEntryIsListedInSettingsMenuAcrossPages(t *testing.T) {
	app := newAutoAuthTestApp(t, nil)
	for _, route := range []string{"/", "/onboarding", "/notifications", "/shortcuts"} {
		rr := shortcutsPageRequest(t, app, route, "en")
		if rr.Code != http.StatusOK {
			t.Fatalf("%s status = %d", route, rr.Code)
		}
		body := rr.Body.String()
		if !strings.Contains(body, `href="/auto-auth"`) || !strings.Contains(body, `data-i18n="menu.autoAuth"`) {
			t.Fatalf("%s settings menu missing Unlock Companion entry", route)
		}
		if strings.Contains(body, `data-i18n="autoauth.openTool"`) {
			t.Fatalf("%s must not expose Flash & Setup Tool button outside /auto-auth", route)
		}
	}
}

func TestAutoAuthPageRequiresSession(t *testing.T) {
	app := newAutoAuthTestApp(t, nil)
	rr := hookRequest(app.setupRoutes(), http.MethodGet, "/auto-auth")
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /auto-auth = %d, want 401", rr.Code)
	}
}
