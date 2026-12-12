package app

import (
	"html/template"
	"log"
	"net/http"

	"iosbackup/internal/buildinfo"
	"iosbackup/internal/i18n"
)

// shortcutsPageData 是 /shortcuts 页面的服务端渲染数据。
// 页面自身不包含任何逻辑：令牌的生成/轮换/停用全部走 /api/hook。
type shortcutsPageData struct {
	Locale      string
	Timezone    string
	CSRFToken   string
	Version     string
	Commit      string
	SourceURL   string
	AuthEnabled bool

	Available   bool
	Enabled     bool
	HookURL     string
	HookQR      template.HTML
	StatusURL   string
	CreatedAt   string
	Rotated     int
	Devices     []hookDeviceRef
	DeviceLinks []shortcutsLink
	OnlineCount int
}

// shortcutsLink 是一台设备对应的固定链接与二维码：设备写进路径，快捷指令不必再传参数。
type shortcutsLink struct {
	UDID      string
	Name      string
	Online    bool
	URL       string
	StatusURL string
	QRCode    template.HTML
}

func (app *application) handleShortcuts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	markup, err := templateFS.ReadFile("templates/shortcuts.html")
	if err != nil {
		log.Printf("event=ui.template_read_failed page=shortcuts error=%v", err)
		writeError(w, http.StatusInternalServerError, i18n.PageRenderFailed)
		return
	}
	parsed, err := template.New("shortcuts.html").Funcs(template.FuncMap{"t": uiText}).Parse(string(markup))
	if err != nil {
		log.Printf("event=ui.template_parse_failed page=shortcuts error=%v", err)
		writeError(w, http.StatusInternalServerError, i18n.PageRenderFailed)
		return
	}

	creds, err := app.hookCredentials()
	if err != nil {
		log.Printf("event=hook.credentials_failed path=%s error=%v", r.URL.Path, err)
		writeError(w, http.StatusInternalServerError, i18n.HookUnavailable)
		return
	}
	devices := app.hookDeviceRefs()
	data := shortcutsPageData{
		Locale:      i18n.ResolveRequest(r),
		Timezone:    app.deploymentLocation().String(),
		CSRFToken:   app.csrfManager.Token(),
		Version:     buildinfo.Version,
		Commit:      buildinfo.Commit,
		SourceURL:   buildinfo.SourceURL,
		AuthEnabled: app.authManager.Enabled(),
		Available:   app.hookAvailable(),
		Enabled:     creds != nil,
		Devices:     devices,
	}
	for _, device := range devices {
		if device.Online {
			data.OnlineCount++
		}
	}
	if creds != nil {
		data.HookURL = app.hookURL(r, creds.Token, "", "/hooks/backup")
		data.HookQR = qrSVG(data.HookURL)
		data.StatusURL = app.hookURL(r, creds.Token, "", "/hooks/status")
		data.CreatedAt = app.inDeploymentTime(creds.CreatedAt).Format("2006-01-02 15:04")
		data.Rotated = creds.RotatedCount
		data.DeviceLinks = app.shortcutsLinks(r, creds.Token, devices)
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := parsed.Execute(w, data); err != nil {
		log.Printf("event=ui.render_failed page=shortcuts error=%v", err)
	}
}

// shortcutsLinks 为每台已知设备生成固定链接与二维码。
// 二维码生成失败只影响该行图片，其余内容与触发器照常可用。
func (app *application) shortcutsLinks(r *http.Request, token string, devices []hookDeviceRef) []shortcutsLink {
	links := make([]shortcutsLink, 0, len(devices))
	for _, device := range devices {
		link := shortcutsLink{
			UDID:      device.UDID,
			Name:      device.Name,
			Online:    device.Online,
			URL:       app.hookURL(r, token, device.UDID, "/hooks/backup"),
			StatusURL: app.hookURL(r, token, device.UDID, "/hooks/status"),
		}
		link.QRCode = qrSVG(link.URL)
		links = append(links, link)
	}
	return links
}

// qrSVG 把链接渲染成内联 SVG 二维码；失败时返回空值，页面留白而不是报错。
func qrSVG(text string) template.HTML {
	code, err := newQRCode(text)
	if err != nil {
		log.Printf("event=ui.qr_failed error=%v", err)
		return ""
	}
	// 内容是本站生成的 SVG，已由编码器完全控制，不包含任何外部输入。
	return template.HTML(code.svg(4))
}
