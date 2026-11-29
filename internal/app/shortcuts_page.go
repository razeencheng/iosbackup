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
	StatusURL   string
	CreatedAt   string
	Rotated     int
	Devices     []hookDeviceRef
	OnlineCount int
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
		data.StatusURL = app.hookURL(r, creds.Token, "", "/hooks/status")
		data.CreatedAt = app.inDeploymentTime(creds.CreatedAt).Format("2006-01-02 15:04")
		data.Rotated = creds.RotatedCount
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := parsed.Execute(w, data); err != nil {
		log.Printf("event=ui.render_failed page=shortcuts error=%v", err)
	}
}
