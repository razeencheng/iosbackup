package app

import (
	"bytes"
	"io/fs"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

func TestSharedProductLogoMatchesApprovedOnboardingLogo(t *testing.T) {
	shared, err := fs.ReadFile(templateFS, "static/logo-mark.png")
	if err != nil {
		t.Fatal(err)
	}
	approved, err := fs.ReadFile(templateFS, "static/onboarding-logo.png")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(shared, approved) {
		t.Fatal("所有页面的共享 Logo 应使用已批准的手机与环形备份箭头版本")
	}
}

func readEmbeddedPage(t *testing.T, name string) string {
	t.Helper()
	data, err := templateFS.ReadFile("templates/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestAllPagesUseSharedFavicon(t *testing.T) {
	for _, name := range []string{"login.html", "index.html", "notifications.html", "onboarding.html", "shortcuts.html", "auto_auth.html", "hook_confirm.html"} {
		markup := readEmbeddedPage(t, name)
		if !strings.Contains(markup, `href="/static/favicon.ico?v={{.Version}}"`) {
			t.Errorf("%s 应引用带版本缓存参数的共享 favicon.ico", name)
		}
	}

	handler := newLoginTestApp(t).setupRoutes()
	rr := performRequest(handler, http.MethodGet, "/static/favicon.ico", nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("favicon 静态资源应可访问，得到 %d", rr.Code)
	}
	if rr.Body.Len() == 0 {
		t.Fatal("favicon 静态资源不能为空")
	}
}

func TestInnerPagesUseProductLogo(t *testing.T) {
	for _, name := range []string{"index.html", "notifications.html", "shortcuts.html", "auto_auth.html", "hook_confirm.html"} {
		markup := readEmbeddedPage(t, name)
		if !strings.Contains(markup, `class="iosbk-brand-logo"`) {
			t.Errorf("%s 缺少统一内页 Logo 容器", name)
		}
		if !strings.Contains(markup, `src="/static/logo-mark.png"`) {
			t.Errorf("%s 未使用正式产品 Logo", name)
		}
	}
}

func TestAllProductLogoContainersShowCompleteApprovedMark(t *testing.T) {
	systemCSS, err := fs.ReadFile(templateFS, "static/ui-system.css")
	if err != nil {
		t.Fatal(err)
	}
	sources := map[string]string{
		"static/ui-system.css": strings.ToLower(string(systemCSS)),
		"templates/login.html": strings.ToLower(readEmbeddedPage(t, "login.html")),
	}
	for name, content := range sources {
		for _, want := range []string{"background:#eef5ff", "width:128%", "left:-14%", "top:-14%"} {
			if !strings.Contains(content, want) {
				t.Errorf("%s 的 Logo 容器缺少完整展示规则 %q", name, want)
			}
		}
	}
}

func TestInnerPagesUseCoolNeutralPalette(t *testing.T) {
	warmNeutrals := []string{
		"#F4F3EE", "#E6E5DF", "#F1F0EA", "#E2E0D8", "#FAF9F5",
		"#FCFBF8", "#ECEBE4", "#EFEEE9", "#DEDCD4", "#E0DFD8",
		"#F0F1ED", "#F7F6F2", "#8C877C", "#D5D4CD",
		"#74767D", "#8A8C92", "#A7A8AD", "#B4B5BA", "#1B1C1E",
		"#2B2D31", "#5B5D63",
	}
	systemCSS, err := fs.ReadFile(templateFS, "static/ui-system.css")
	if err != nil {
		t.Fatalf("读取共享设计系统样式失败: %v", err)
	}
	upperSystem := strings.ToUpper(string(systemCSS))
	if !strings.Contains(upperSystem, "--IOSBK-BG:#EDF2F6") || !strings.Contains(upperSystem, "--IOSBK-INK:#213041") {
		t.Fatal("共享设计系统缺少冷色主题页面背景或主文字色令牌")
	}
	for _, color := range warmNeutrals {
		if strings.Contains(upperSystem, color) {
			t.Errorf("ui-system.css 不应含暖灰色 %s", color)
		}
	}
	for _, name := range []string{"login.html", "index.html", "notifications.html", "onboarding.html", "shortcuts.html", "auto_auth.html", "hook_confirm.html"} {
		markup := readEmbeddedPage(t, name)
		if !strings.Contains(markup, `href="/static/ui-system.css?v={{.Version}}"`) {
			t.Errorf("%s 应加载共享设计系统 /static/ui-system.css", name)
		}
		upper := strings.ToUpper(markup)
		for _, color := range warmNeutrals {
			if strings.Contains(upper, color) {
				t.Errorf("%s 仍含暖灰色 %s", name, color)
			}
		}
	}
}

func TestEmptyStateUsesApprovedDeviceArtwork(t *testing.T) {
	markup := readEmbeddedPage(t, "index.html")
	for _, want := range []string{
		`data-empty-device-icon`,
		`src="/static/empty-device.png"`,
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("空状态缺少已选设备图资源 %q", want)
		}
	}
	if strings.Contains(markup, `data-icon-part="wifi"`) {
		t.Fatal("空状态不应继续使用临时绘制的 Wi-Fi 图标")
	}

	handler := newLoginTestApp(t).setupRoutes()
	rr := performRequest(handler, http.MethodGet, "/static/empty-device.png", nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("空状态设备图应可访问，得到 %d", rr.Code)
	}
	if rr.Body.Len() == 0 {
		t.Fatal("空状态设备图不能为空")
	}
}

func TestPrimaryInterfaceIconsUseReadableVisualScale(t *testing.T) {
	systemCSS, err := fs.ReadFile(templateFS, "static/ui-system.css")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`--iosbk-topbar-ctrl-h:40px`,
		`.ui-icon{width:16px;height:16px`,
		`.toolbar-icon-btn{width:var(--iosbk-topbar-ctrl-h);height:var(--iosbk-topbar-ctrl-h)`,
		`.toolbar-icon-btn .ui-icon{width:18px;height:18px`,
	} {
		if !strings.Contains(string(systemCSS), want) {
			t.Errorf("共享设计系统缺少可读图标比例规则 %q", want)
		}
	}
	markup := readEmbeddedPage(t, "index.html")
	for _, want := range []string{
		`.device-icon-tile{width:52px;height:52px`,
		`.device-icon-svg{width:26px;height:26px`,
		`.snav .ui-icon{width:16px;height:16px`,
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("主界面缺少可读图标比例规则 %q", want)
		}
	}
}

func TestPrimaryPagesUseSemanticSVGIconSprite(t *testing.T) {
	wants := map[string][]string{
		"index.html": {
			`#icon-guide`, `#icon-bell`, `#icon-settings`, `#icon-settings`,
			`#icon-backup-library`, `#icon-lock`, `#icon-restore`, `#icon-folder-check`,
			`#icon-network-check`, `#icon-pair`, `#icon-unpack`, `['lock-open','enc.stateOff'`,
			`#icon-shield-unlock`,
		},
		"notifications.html": {
			`#icon-refresh`, `#icon-arrow-left`, `#icon-save`, `#icon-send`,
			`icon:'telegram'`, `icon:'mail'`, `icon:'message'`, `icon:'webhook'`,
		},
	}
	for name, symbols := range wants {
		markup := readEmbeddedPage(t, name)
		if strings.Contains(markup, `class="fa-`) || strings.Contains(markup, `icon:'fa-`) {
			t.Errorf("%s 不应继续使用会降级成字符的字体图标", name)
		}
		if strings.Contains(markup, `/static/icons.css`) {
			t.Errorf("%s 不应继续加载字符替代图标样式", name)
		}
		for _, symbol := range symbols {
			if !strings.Contains(markup, symbol) {
				t.Errorf("%s 缺少语义图标 %s", name, symbol)
			}
		}
	}

	sprite, err := fs.ReadFile(templateFS, "static/ui-icons.svg")
	if err != nil {
		t.Fatalf("读取 SVG 图标库失败: %v", err)
	}
	for _, id := range []string{
		"icon-guide", "icon-bell", "icon-settings", "icon-backup-settings",
		"icon-backup-library", "icon-lock", "icon-restore", "icon-folder-check",
		"icon-network-check", "icon-pair", "icon-unpack", "icon-lock-open",
		"icon-shield-unlock", "icon-refresh", "icon-log-out", "icon-save",
		"icon-send", "icon-telegram", "icon-mail", "icon-message", "icon-webhook",
	} {
		if !strings.Contains(string(sprite), `id="`+id+`"`) {
			t.Errorf("SVG 图标库缺少 %s", id)
		}
	}

	handler := newLoginTestApp(t).setupRoutes()
	rr := performRequest(handler, http.MethodGet, "/static/ui-icons.svg", nil, nil)
	if rr.Code != http.StatusOK || rr.Body.Len() == 0 {
		t.Fatalf("SVG 图标库应可访问，状态 %d，长度 %d", rr.Code, rr.Body.Len())
	}
}

func TestOnboardingStatusUsesSVGInsteadOfTextGlyphs(t *testing.T) {
	markup := readEmbeddedPage(t, "onboarding.html")
	script, err := fs.ReadFile(templateFS, "static/onboarding.js")
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"onboarding.html": markup, "onboarding.js": string(script)} {
		if strings.Contains(content, "✓") {
			t.Errorf("%s 不应把对勾字符当作图标", name)
		}
	}
	if !strings.Contains(markup, `#icon-check`) {
		t.Fatal("向导状态应使用共享 SVG 对勾图标")
	}
}

func TestDeviceSummaryControlsStayAlignedAndUnambiguous(t *testing.T) {
	markup := readEmbeddedPage(t, "index.html")
	for _, want := range []string{
		`:root{--iosbk-radius:9px}`,
		`.device-heading-row{display:flex;align-items:center`,
		`.device-battery{display:inline-flex;align-items:center`,
		`.battery-icon{width:18px;height:10px`,
		`.device-action-row{display:flex;align-items:center`,
		`.connection-badge,.backup-action{height:42px;border-radius:var(--iosbk-radius)`,
		`.connection-icon{width:16px;height:16px`,
		`id="battery-{{$d.UDID}}" class="device-battery"`,
		`<svg class="device-icon-svg"`,
		`<svg class="battery-icon"`,
		`function batteryIconHTML(color)`,
		`function connectionIconHTML(conn)`,
		`var battery=document.getElementById('battery-'+u)`,
		`setTranslatedHTML(box,badgeHTML(d.conn));`,
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("设备摘要区缺少布局约束 %q", want)
		}
	}

	menuStart := strings.Index(markup, `id="menuBtn"`)
	if menuStart < 0 {
		t.Fatal("缺少设置菜单按钮")
	}
	menuEnd := strings.Index(markup[menuStart:], `</button>`)
	if menuEnd < 0 {
		t.Fatal("设置菜单按钮标记不完整")
	}
	if strings.Contains(markup[menuStart:menuStart+menuEnd], "fa-chevron-down") {
		t.Fatal("设置按钮不应再显示无必要的下拉箭头")
	}
	if strings.Contains(markup, "fa-cloud-arrow-up primary-action-icon") {
		t.Fatal("立即备份按钮不应显示容易被误解为向下箭头的图标")
	}
	if strings.Contains(markup, "fa-battery-") {
		t.Fatal("电量图标不应依赖可能缺字或偏移的字体图标")
	}
	if strings.Contains(markup, `id="bkpill-`) {
		t.Fatal("进度条已经表达备份状态，设备名称旁不应再显示重复的备份中标签")
	}
	if strings.Contains(markup, "fa-circle-notch spin primary-action-icon") {
		t.Fatal("备份中按钮不应再显示与进度条重复的旋转图标")
	}
	for _, oldIcon := range []string{"fa-solid fa-wifi", "fa-solid fa-bolt", "fa-solid fa-power-off"} {
		if strings.Contains(markup, oldIcon+`\"></i><span data-i18n="status.`) {
			t.Fatalf("连接状态不应继续依赖字体图标 %q", oldIcon)
		}
	}
}

func TestPrimaryPagesShareOneCornerRadiusToken(t *testing.T) {
	for _, name := range []string{"index.html", "login.html", "notifications.html", "shortcuts.html", "hook_confirm.html"} {
		markup := readEmbeddedPage(t, name)
		if !strings.Contains(markup, `:root{--iosbk-radius:9px`) {
			t.Errorf("%s 未使用统一的 9px 圆角变量", name)
		}
	}

	css, err := fs.ReadFile(templateFS, "static/onboarding.css")
	if err != nil {
		t.Fatalf("读取向导样式失败: %v", err)
	}
	if !strings.Contains(string(css), `--iosbk-radius:9px`) {
		t.Fatal("向导页未使用统一的 9px 圆角变量")
	}
}

func TestAllPagesShareUnifiedDesignSystemContract(t *testing.T) {
	handler := newLoginTestApp(t).setupRoutes()
	rr := performRequest(handler, http.MethodGet, "/static/ui-system.css", nil, nil)
	if rr.Code != http.StatusOK || rr.Body.Len() == 0 {
		t.Fatalf("共享设计系统 /static/ui-system.css 应可访问，得到状态 %d，长度 %d", rr.Code, rr.Body.Len())
	}

	systemCSS, err := fs.ReadFile(templateFS, "static/ui-system.css")
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{
		`--iosbk-page-max:1120px`,
		`--iosbk-topbar-ctrl-h:40px`,
		`--iosbk-btn-sm-h:32px`,
		`--iosbk-btn-md-h:38px`,
		`--iosbk-btn-lg-h:42px`,
		`--iosbk-radius:9px`,
		`--iosbk-radius-sm:6px`,
	} {
		if !strings.Contains(string(systemCSS), token) {
			t.Errorf("ui-system.css 缺少核心统一令牌 %q", token)
		}
	}

	// 所有独立页面必须加载共享设计系统并保持 EN 在中文之前的语言切换顺序。
	langGroupRe := regexp.MustCompile(`(?s)<div[^>]*class="[^"]*language-switch[^"]*"[^>]*role="group"[^>]*>.*?</div>`)
	for _, name := range []string{"login.html", "index.html", "notifications.html", "onboarding.html", "shortcuts.html", "auto_auth.html", "hook_confirm.html"} {
		markup := readEmbeddedPage(t, name)
		if !strings.Contains(markup, `/static/ui-system.css?v={{.Version}}`) {
			t.Errorf("%s 缺少共享设计系统引用", name)
		}
		seg := langGroupRe.FindString(markup)
		if seg == "" {
			t.Errorf("%s 缺少带 role=\"group\" 的统一语言切换器 .language-switch", name)
			continue
		}
		enPos := strings.Index(seg, `>EN<`)
		zhPos := strings.Index(seg, `>中文<`)
		if enPos < 0 || zhPos < 0 || enPos >= zhPos {
			t.Errorf("%s 语言切换器顺序应统一为 EN | 中文", name)
		}
	}

	// 内页共享统一的 1120px 页面骨架、顶栏、齿轮设置菜单（含语言与底部时区说明）、页脚与无障碍 Toast。
	toastRe := regexp.MustCompile(`<div[^>]*id="toast"[^>]*>`)
	menuBtnRe := regexp.MustCompile(`<button[^>]*id="menuBtn"[^>]*>`)
	for _, name := range []string{"index.html", "notifications.html", "onboarding.html", "shortcuts.html", "auto_auth.html"} {
		markup := readEmbeddedPage(t, name)
		for _, className := range []string{`iosbk-page`, `iosbk-container`, `iosbk-topbar`, `iosbk-brand-logo`, `id="menuBtn"`, `id="menuDropdown"`, `iosbk-lang-compact`, `iosbk-footer`, `iosbk-toast`, `/static/term-hints.js`, `data-term="deployment_tz"`} {
			if !strings.Contains(markup, className) {
				t.Errorf("%s 缺少共享页面骨架或设置菜单项 %q", name, className)
			}
		}
		btnTag := menuBtnRe.FindString(markup)
		if !strings.Contains(btnTag, `aria-controls="menuDropdown"`) || !strings.Contains(btnTag, `aria-expanded="false"`) {
			t.Errorf("%s 的设置按钮应声明 aria-controls=\"menuDropdown\" 与 aria-expanded=\"false\"", name)
		}
		if strings.Contains(btnTag, `aria-haspopup="menu"`) {
			t.Errorf("%s 的设置按钮下拉是展开面板而非方向键 ARIA 菜单，不应声明 aria-haspopup=\"menu\"", name)
		}
		toastTag := toastRe.FindString(markup)
		if !strings.Contains(toastTag, `role="status"`) || !strings.Contains(toastTag, `aria-live="polite"`) {
			t.Errorf("%s 的 Toast 应声明 role=\"status\" 与 aria-live=\"polite\"", name)
		}
		// 品牌 Logo 必须始终位于顶栏第一行最左侧，且部署时区放在设置菜单内部（位于顶栏第二行之前）。
		mainPos := strings.Index(markup, `class="iosbk-topbar-main`)
		brandPos := strings.Index(markup, `class="iosbk-brand`)
		menuPos := strings.Index(markup, `id="menuBtn"`)
		dropdownPos := strings.Index(markup, `id="menuDropdown"`)
		tzPos := strings.Index(markup, `data-term="deployment_tz"`)
		metaPos := strings.Index(markup, `class="iosbk-topbar-meta`)
		if mainPos < 0 || brandPos < 0 || menuPos < 0 || dropdownPos < 0 || tzPos < 0 || metaPos < 0 ||
			!(mainPos < brandPos && brandPos < menuPos && menuPos < dropdownPos && dropdownPos < tzPos && tzPos < metaPos) {
			t.Errorf("%s 顶栏结构应固定为左侧品牌 Logo、右侧设置齿轮，且部署时区放在设置菜单底部", name)
		}
	}

	// 子页返回链接必须固定位于顶栏第二行左侧，且版本号位于次行右侧。
	for _, name := range []string{"notifications.html", "onboarding.html", "shortcuts.html", "auto_auth.html"} {
		markup := readEmbeddedPage(t, name)
		metaPos := strings.Index(markup, `class="iosbk-topbar-meta`)
		leftPos := strings.Index(markup, `class="iosbk-row2-left"`)
		backPos := strings.Index(markup, `data-back-control`)
		rightPos := strings.Index(markup, `class="iosbk-row2-right"`)
		verPos := strings.Index(markup, `iosbk-version`)
		if metaPos < 0 || leftPos < 0 || backPos < 0 || rightPos < 0 || verPos < 0 ||
			!(metaPos < leftPos && leftPos < backPos && backPos < rightPos && rightPos < verPos) {
			t.Errorf("%s 返回链接应位于顶栏次行左侧且版本号位于次行右侧", name)
		}
	}

	// 向导移动端不得隐藏断线提示与版本号，且 ≤600px 窄屏按钮区需改为纵向排布防止英文文案截断。
	onboardingCSSRaw, err := fs.ReadFile(templateFS, "static/onboarding.css")
	if err != nil {
		t.Fatalf("读取 static/onboarding.css 失败: %v", err)
	}
	onboardingCSS := string(onboardingCSSRaw)
	hiddenMobileRe := regexp.MustCompile(`(?i)(?:\.connection-badge|\.status-row\s+\.version)[^{}]*\{[^}]*display\s*:\s*none`)
	if match := hiddenMobileRe.FindString(onboardingCSS); match != "" {
		t.Errorf("onboarding.css 移动端不应隐藏关键状态或版本号: %q", match)
	}
	media600Idx := strings.Index(onboardingCSS, `@media(max-width:600px)`)
	if media600Idx < 0 || !strings.Contains(onboardingCSS[media600Idx:], `.panel-actions{flex-direction:column-reverse;align-items:stretch}`) {
		t.Error("onboarding.css 的 @media(max-width:600px) 应将 .panel-actions 改为纵向堆叠，避免英文按钮裁切")
	}

	// 首页菜单不应保留冗余的部署信息弹窗入口，i18n 目录也不应残留死键且应使用「添加远程设备」文案。
	if strings.Contains(readEmbeddedPage(t, "index.html"), `data-console-action="deployment"`) {
		t.Error("首页齿轮菜单不应保留冗余的部署信息弹窗入口")
	}
	uiMessagesRaw, err := fs.ReadFile(templateFS, "static/ui-messages.json")
	if err != nil {
		t.Fatalf("读取 static/ui-messages.json 失败: %v", err)
	}
	uiMessages := string(uiMessagesRaw)
	for _, want := range []string{`"connector.menuTitle": "Add remote device"`, `"connector.menuTitle": "添加远程设备"`, `"connector.dialogTitle": "Add remote device"`, `"connector.dialogTitle": "添加远程设备"`} {
		if !strings.Contains(uiMessages, want) {
			t.Errorf("ui-messages.json 缺少远程设备入口文案 %s", want)
		}
	}
	for _, deadKey := range []string{`"console.deployment"`, `"console.deploymentHint"`, `"guide.tz"`} {
		if strings.Contains(uiMessages, deadKey) {
			t.Errorf("ui-messages.json 不应保留已废弃的死键 %s", deadKey)
		}
	}

	// 禁止所有模板与样式重新引入非规范圆角、半像素字号或非法的 font 简写 inherit 组合。
	forbidden := []string{
		"border-radius:5px", "border-radius:7px", "border-radius:8px", "border-radius:10px", "border-radius:12px",
		"border-radius: 5px", "border-radius: 7px", "border-radius: 8px", "border-radius: 10px", "border-radius: 12px",
	}
	halfPixelFontRe := regexp.MustCompile(`(?i)font-size\s*:\s*\d+\.5px`)
	invalidFontShorthandRe := regexp.MustCompile(`(?im)\bfont\s*:\s*[^;{}'"\n]+\s+inherit(?:\s*!important)?\s*(?:[;}"']|$)`)
	for _, rel := range []string{
		"templates/login.html", "templates/index.html", "templates/notifications.html", "templates/onboarding.html", "templates/shortcuts.html", "templates/auto_auth.html", "templates/hook_confirm.html",
		"static/ui-system.css", "static/onboarding.css", "static/auto-auth.css", "static/backup-browser.css", "static/backup-history.css", "static/backup-console.css",
	} {
		raw, err := fs.ReadFile(templateFS, rel)
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", rel, err)
		}
		content := string(raw)
		for _, bad := range forbidden {
			if strings.Contains(content, bad) {
				t.Errorf("%s 不应包含非规范视觉值 %q", rel, bad)
			}
		}
		if match := halfPixelFontRe.FindString(content); match != "" {
			t.Errorf("%s 不应包含半像素字号 %q", rel, match)
		}
		if match := invalidFontShorthandRe.FindString(content); match != "" {
			t.Errorf("%s 不应包含非法的 font 简写（inherit 不能与其他子属性混写）: %q", rel, match)
		}
	}
}
