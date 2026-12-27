package app

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"iosbackup/internal/buildinfo"
	"iosbackup/internal/i18n"
)

// P4 长操作的有界超时：防止 idevicebackup2 在设备侧等待（如改密/关加密需在设备上输锁屏密码
// 确认）时无限挂起、长期占用备份槽锁死设备。超时即取消、释放槽。
const (
	encryptionOpTimeout = 3 * time.Minute // encryption on/off、changepw
	restoreOpTimeout    = 2 * time.Hour   // restore 是真长操作（整机恢复）
)

func (app *application) requireExperimentalOperations(w http.ResponseWriter) bool {
	if app.enableExperimentalOperations {
		return true
	}
	writeError(w, http.StatusForbidden, i18n.ExperimentalDisabled)
	return false
}

func (app *application) rejectRemovedDeviceOperation(w http.ResponseWriter, udid string) bool {
	if err := app.deviceRemovalBlock(udid); err != nil {
		writeOperationError(w, http.StatusConflict, err, i18n.OperationFailed)
		return true
	}
	return false
}

// 设置路由
func (app *application) setupRoutes() http.Handler {
	mux := http.NewServeMux()

	// 加载嵌入的HTML模板
	tmpl, err := templateFS.ReadFile("templates/index.html")
	if err != nil {
		log.Fatal("event=ui.template_read_failed page=console error=", err)
	}
	app.htmlTemplate = template.Must(template.New("index.html").Funcs(template.FuncMap{
		"contains": strings.Contains,
		"t":        uiText,
	}).Parse(string(tmpl)))
	loginMarkup, err := templateFS.ReadFile("templates/login.html")
	if err != nil {
		log.Fatal("event=ui.template_read_failed page=login error=", err)
	}
	app.loginTemplate = template.Must(template.New("login.html").Funcs(template.FuncMap{"t": uiText}).Parse(string(loginMarkup)))
	onboardingMarkup, err := templateFS.ReadFile("templates/onboarding.html")
	if err != nil {
		log.Fatal("event=ui.template_read_failed page=onboarding error=", err)
	}
	app.onboardingTemplate = template.Must(template.New("onboarding.html").Funcs(template.FuncMap{"t": uiText}).Parse(string(onboardingMarkup)))

	// 静态资源随二进制嵌入，容器与断网环境不依赖工作目录或 CDN。
	staticFS, err := fs.Sub(templateFS, "static")
	if err != nil {
		log.Fatal("event=ui.assets_read_failed error=", err)
	}
	// 主页
	mux.HandleFunc("/", app.handleHome)
	mux.HandleFunc("/onboarding", app.handleOnboarding)
	mux.HandleFunc("/logout", app.handleLogout)

	// 通知设置页面
	mux.HandleFunc("/notifications", app.handleNotifications)

	// API路由
	mux.HandleFunc("/api/version", app.handleVersion)
	mux.HandleFunc("/api/status", app.handleStatus)
	mux.HandleFunc("/api/events", app.handleEvents) // SSE 实时状态推送
	mux.HandleFunc("/api/refresh", app.handleRefresh)
	mux.HandleFunc("/api/restart-usbmuxd", app.handleRestartUSBMuxD)
	mux.HandleFunc("/api/backup/", app.handleBackup)
	mux.HandleFunc("/api/backup-jobs/", app.handleBackupJobs)
	mux.HandleFunc("/api/backup-history/", app.handleBackupHistory)
	mux.HandleFunc("/api/backup-point/", app.handleBackupPoint)
	mux.HandleFunc("/api/backup-export/", app.handleBackupExport)
	mux.HandleFunc("/api/backup-check/", app.handleBackupCheck)
	mux.HandleFunc("/api/backup-job/", app.handleBackupJob)
	mux.HandleFunc("/api/backup-stop/", app.handleBackupStop)
	mux.HandleFunc("/api/backup-resume/", app.handleBackupResume)
	mux.HandleFunc("/api/backup-hold-retry/", app.handleBackupHoldRetry)
	mux.HandleFunc("/api/save-config/", app.handleSaveConfig)
	mux.HandleFunc("/api/test-ip/", app.handleTestDeviceIP)
	mux.HandleFunc("/api/check-dir", app.handleCheckBackupDir)
	mux.HandleFunc("/api/delete-backup/", app.handleDeleteBackup)
	mux.HandleFunc("/api/encryption-status/", app.handleEncryptionStatus)
	mux.HandleFunc("/api/pair/", app.handlePairDevice)
	mux.HandleFunc("/api/removed-devices", app.handleRemovedDevices)
	mux.HandleFunc("/api/remove-device/", app.handleRemoveDevice)
	mux.HandleFunc("/api/restore-device/", app.handleRestoreDevice)

	// 备份查看类（P3，只读 + unback 长操作）
	mux.HandleFunc("/api/backup-index/", app.handleBackupIndex)
	mux.HandleFunc("/api/backup-info/", app.handleBackupInfo)
	mux.HandleFunc("/api/backup-list/", app.handleBackupList)
	mux.HandleFunc("/api/backup-unback/", app.handleBackupUnback)

	// 加密管理 + 恢复（P4，状态变更/破坏性，要求 CSRF 头）
	mux.HandleFunc("/api/encryption/", app.handleEncryption)
	mux.HandleFunc("/api/backup-changepw/", app.handleChangePassword)
	mux.HandleFunc("/api/restore/", app.handleRestore)

	// 通知相关API
	mux.HandleFunc("/api/notifications/config", app.handleNotificationConfig)
	mux.HandleFunc("/api/notifications/test", app.handleNotificationTest)
	mux.HandleFunc("/api/notifications/status", app.handleNotificationStatus)

	mux.HandleFunc("/api/connector/session", app.handleConnectorSessionCreate)
	mux.HandleFunc("/api/connector/session/", app.handleConnectorSessionStatus)
	mux.HandleFunc("/api/connector/disconnect", app.handleConnectorDisconnect)

	// 快捷指令（Shortcuts）设置页与令牌管理；触发入口在 root 上单独注册（令牌鉴权、无会话）
	mux.HandleFunc("/shortcuts", app.handleShortcuts)
	mux.HandleFunc("/api/hook", app.handleHookConfig)

	// 解锁伴侣（Unlock Companion）专用管理页与受保护 API
	mux.HandleFunc("/auto-auth", app.handleAutoAuthPage)
	mux.HandleFunc("/api/auto-auth/state", app.handleAutoAuthState)
	mux.HandleFunc("/api/auto-auth/devices/", app.handleAutoAuthDevice)

	protected := bodyLimitMiddleware(mux)
	protected = app.csrfManager.Middleware(protected)
	protected = app.authManager.Middleware(protected)
	root := http.NewServeMux()
	root.HandleFunc("/static/api-messages.js", handleAPIMessages)
	root.HandleFunc("/static/ui-messages.js", handleUIMessages)
	root.Handle("/static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))
	root.Handle("/login", bodyLimitMiddleware(http.HandlerFunc(app.handleLogin)))
	root.Handle("/api/connector/exchange", bodyLimitMiddleware(http.HandlerFunc(app.handleConnectorExchange)))
	root.Handle("/connector/ws", http.HandlerFunc(app.handleConnectorWS))
	root.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	// 快捷指令触发入口：手机端没有 Cookie 与 CSRF token，改用独立的长随机令牌鉴权。
	// 只暴露「开始备份 / 查询状态」两件事，令牌泄露的最坏后果是重复备份。
	// 带设备后缀的注册让每台手机有一条固定链接，不必在快捷指令里拼 device 参数。
	root.HandleFunc("/hooks/backup", app.handleHookBackup)
	root.HandleFunc("/hooks/backup/", app.handleHookBackup)
	root.HandleFunc("/hooks/status", app.handleHookStatus)
	root.HandleFunc("/hooks/status/", app.handleHookStatus)
	root.Handle("/", protected)
	return securityHeadersMiddleware(localeMiddleware(root))
}

type loginPageData struct {
	Locale      string
	Timezone    string
	ErrorCode   string
	ErrorParams string
	CSRFToken   string
	Next        string
	Error       string
	Insecure    bool
	Version     string
	Commit      string
	SourceURL   string
}

func (app *application) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !app.authManager.Enabled() {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	next := safeLoginNext(r.URL.Query().Get("next"))
	if r.Method == http.MethodGet {
		if method, deviceToken := app.authManager.authenticateCookieWithMethod(r); method != authMethodNone {
			if method == authMethodDevice {
				app.authManager.refreshTrustedDeviceSession(w, r, deviceToken, app.authManager.nowTime())
			}
			http.Redirect(w, r, next, http.StatusSeeOther)
			return
		}
		app.renderLogin(w, r, http.StatusOK, next, "", nil)
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
		writeError(w, http.StatusForbidden, i18n.CrossSiteRejected)
		return
	}
	if err := r.ParseForm(); err != nil {
		writeError(w, http.StatusBadRequest, i18n.InvalidForm)
		return
	}
	next = safeLoginNext(r.Form.Get("next"))
	if !constantTokenEqual(r.Form.Get("csrf_token"), app.csrfManager.Token()) {
		writeError(w, http.StatusForbidden, i18n.CSRFInvalid)
		return
	}
	now := app.authManager.nowTime()
	clientIP := requestIP(r)
	password := r.Form.Get("password")
	authenticated, rateLimited, retryAfter := app.authManager.rateLimiter.Verify(clientIP, now, func() bool {
		return len(password) <= maxAuthCredentialBytes && app.authManager.AuthenticatePassword(password)
	})
	if rateLimited {
		secs := retryAfterSeconds(retryAfter)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		log.Printf("event=auth.rate_limited method=login ip=%s retry_after_s=%d", normalizeRateLimitIP(clientIP), secs)
		app.renderLogin(w, r, http.StatusTooManyRequests, next, i18n.AuthRateLimited, map[string]any{"seconds": secs})
		return
	}
	if !authenticated {
		app.renderLogin(w, r, http.StatusUnauthorized, next, i18n.LoginInvalidCredentials, nil)
		return
	}
	token, err := app.authManager.createSession(now)
	if err != nil {
		log.Printf("event=auth.session_create_failed error=%v", err)
		writeError(w, http.StatusInternalServerError, i18n.LoginUnavailable)
		return
	}
	setAuthSessionCookie(w, r, token)
	if app.authManager.deviceTrustEnabled() {
		replaceToken := ""
		if cookie, err := r.Cookie(authDeviceCookieName); err == nil {
			replaceToken = cookie.Value
		}
		if deviceToken, deviceErr := app.authManager.trustDevice(now, r.UserAgent(), replaceToken); deviceErr != nil {
			log.Printf("event=auth.device_trust_failed error=%v", deviceErr)
		} else {
			setAuthDeviceCookie(w, r, deviceToken, app.authManager.deviceDays)
			log.Printf("event=auth.device_trusted days=%d devices=%d", app.authManager.deviceDays, app.authManager.trustedDeviceCount())
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (app *application) renderLogin(w http.ResponseWriter, r *http.Request, status int, next, message string, params map[string]any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	var errorParamsJSON string
	if len(params) > 0 {
		if encoded, err := json.Marshal(params); err == nil {
			errorParamsJSON = string(encoded)
		}
	}
	data := loginPageData{
		Locale:      i18n.ResolveRequest(r),
		Timezone:    app.deploymentLocation().String(),
		ErrorCode:   message,
		ErrorParams: errorParamsJSON,
		CSRFToken:   app.csrfManager.Token(),
		Next:        safeLoginNext(next),
		Error:       localizedLoginError(r, message, params),
		Insecure:    !requestIsSecure(r),
		Version:     buildinfo.Version,
		Commit:      buildinfo.Commit,
		SourceURL:   buildinfo.SourceURL,
	}
	if err := app.loginTemplate.Execute(w, data); err != nil {
		log.Printf("event=ui.template_render_failed page=login error=%v", err)
	}
}

func (app *application) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	// 先持久化撤销设备信任；若写盘失败，返回错误让浏览器保留凭据并允许重试，避免重启后恢复。
	deviceCookie, deviceErr := r.Cookie(authDeviceCookieName)
	if deviceErr == nil {
		revoked, revokeErr := app.authManager.revokeDevice(deviceCookie.Value, time.Now())
		if revokeErr != nil {
			log.Printf("event=auth.device_revoke_failed error=%v", revokeErr)
			writeError(w, http.StatusInternalServerError, i18n.OperationFailed)
			return
		}
		if revoked {
			log.Printf("event=auth.device_revoked devices=%d", app.authManager.trustedDeviceCount())
		}
	}
	if cookie, err := r.Cookie(authSessionCookieName); err == nil {
		app.authManager.revokeSession(cookie.Value)
	}
	clearAuthSessionCookie(w, r)
	if app.authManager.deviceTrustEnabled() || deviceErr == nil {
		clearAuthDeviceCookie(w, r)
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func safeLoginNext(raw string) string {
	if raw == "" {
		return "/"
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || !strings.HasPrefix(parsed.Path, "/") || strings.HasPrefix(parsed.Path, "//") || parsed.Path == "/login" {
		return "/"
	}
	return parsed.RequestURI()
}

func requestIsSecure(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func setAuthSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     authSessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   requestIsSecure(r),
		SameSite: http.SameSiteStrictMode,
	})
}

func clearAuthSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     authSessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   requestIsSecure(r),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
		Expires:  time.Unix(1, 0),
	})
}

func clearAuthDeviceCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     authDeviceCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   requestIsSecure(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
		Expires:  time.Unix(1, 0),
	})
}

// setAuthDeviceCookie 写入长期设备凭据。
//
// 与 session cookie 不同，这里使用 SameSite=Lax：从外部链接（微信、通知）首次打开
// 控制台时属于跨站顶级导航，Strict 不会携带 cookie，用户会先看到登录页。Lax 不为
// 跨站 POST 携带 cookie，而所有变更请求仍需要 CSRF token 与 Sec-Fetch-Site 校验。
func setAuthDeviceCookie(w http.ResponseWriter, r *http.Request, token string, days int) {
	if days <= 0 || token == "" {
		return
	}
	lifetime := time.Duration(days) * 24 * time.Hour
	http.SetCookie(w, &http.Cookie{
		Name:     authDeviceCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   requestIsSecure(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(lifetime / time.Second),
		Expires:  time.Now().Add(lifetime),
	})
}

// HTTP辅助函数
func writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

func writeError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, apiMessage(w, code, nil, true))
}

func writeSuccess(w http.ResponseWriter, code string) {
	writeJSON(w, http.StatusOK, apiMessage(w, code, nil, false))
}

func extractUDIDFromPath(path string, prefix string) string {
	if strings.HasPrefix(path, prefix) {
		return strings.TrimPrefix(path, prefix)
	}
	return ""
}

type removedDeviceDTO struct {
	UDID            string `json:"udid"`
	Name            string `json:"name"`
	DeviceType      string `json:"device_type"`
	RemovedAt       string `json:"removed_at"`
	LastBackup      string `json:"last_backup"`
	BackupPreserved bool   `json:"backup_preserved"`
}

func removedDeviceDisplayName(config *backupConfig) string {
	if name := strings.TrimSpace(config.Name); name != "" {
		return name
	}
	if len(config.UDID) > 8 {
		return config.UDID[:8] + "…"
	}
	return config.UDID
}

func (app *application) removedDevices() []removedDeviceDTO {
	app.mu.RLock()
	devices := make([]removedDeviceDTO, 0)
	for _, config := range app.configs {
		if config == nil || config.RemovedAt == nil {
			continue
		}
		devices = append(devices, removedDeviceDTO{
			UDID:            config.UDID,
			Name:            removedDeviceDisplayName(config),
			DeviceType:      config.DeviceType,
			RemovedAt:       app.formatTimestamp(*config.RemovedAt),
			LastBackup:      app.formatTimestamp(config.LastBackup),
			BackupPreserved: true,
		})
	}
	app.mu.RUnlock()
	sort.Slice(devices, func(i, j int) bool {
		if devices[i].RemovedAt == devices[j].RemovedAt {
			return devices[i].UDID < devices[j].UDID
		}
		return devices[i].RemovedAt > devices[j].RemovedAt
	})
	return devices
}

func writeDeviceRemovalError(w http.ResponseWriter, status int, code string) {
	key := map[string]string{"not_found": i18n.DeviceNotFound, "busy": i18n.Busy, "removal_pending": i18n.RemovalPending, "persistence_failed": i18n.DeviceStateSaveFailed, "csrf_required": i18n.CSRFRequired, "invalid_udid": i18n.InvalidUDID}[code]
	if key == "" {
		key = i18n.OperationFailed
	}
	payload := apiMessage(w, key, nil, true)
	payload["code"] = code
	payload["error_code"] = code
	writeJSON(w, status, payload)
}

func writeDeviceRemovalOperationError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errDeviceNotFound):
		writeDeviceRemovalError(w, http.StatusNotFound, "not_found")
	case errors.Is(err, errDeviceBusy):
		writeDeviceRemovalError(w, http.StatusConflict, "busy")
	case errors.Is(err, errDeviceRemovalPending):
		writeDeviceRemovalError(w, http.StatusConflict, "removal_pending")
	default:
		payload := operationErrorPayload(w, err, i18n.DeviceStateSaveFailed)
		payload["code"] = "persistence_failed"
		payload["error_code"] = "persistence_failed"
		writeJSON(w, http.StatusInternalServerError, payload)
	}
}

func (app *application) handleRemovedDevices(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	devices := app.removedDevices()
	writeJSON(w, http.StatusOK, map[string]interface{}{"count": len(devices), "devices": devices})
}

func (app *application) handleRemoveDevice(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	if !csrfOK(r) {
		writeDeviceRemovalError(w, http.StatusForbidden, "csrf_required")
		return
	}
	udid := extractUDIDFromPath(r.URL.Path, "/api/remove-device/")
	if !udidPattern.MatchString(udid) {
		writeDeviceRemovalError(w, http.StatusBadRequest, "invalid_udid")
		return
	}
	removedAt, err := app.removeDevice(udid)
	if err != nil {
		writeDeviceRemovalOperationError(w, err)
		return
	}
	payload := apiMessage(w, i18n.DeviceRemoved, nil, false)
	payload["removed_at"] = app.formatTimestamp(removedAt)
	writeJSON(w, http.StatusOK, payload)
}

func (app *application) handleRestoreDevice(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	if !csrfOK(r) {
		writeDeviceRemovalError(w, http.StatusForbidden, "csrf_required")
		return
	}
	udid := extractUDIDFromPath(r.URL.Path, "/api/restore-device/")
	if !udidPattern.MatchString(udid) {
		writeDeviceRemovalError(w, http.StatusBadRequest, "invalid_udid")
		return
	}
	if err := app.restoreRemovedDevice(udid); err != nil {
		writeDeviceRemovalOperationError(w, err)
		return
	}
	go func() {
		if err := app.RefreshDevices(); err != nil {
			app.addWarnLog(udid, fmt.Sprintf("event=device.refresh_after_reinstatement_failed error=%v", err))
		}
	}()
	writeSuccess(w, i18n.DeviceRestored)
}

// HTTP处理函数
func (app *application) handleHome(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		writeError(w, http.StatusNotFound, i18n.NotFound)
		return
	}

	// 不在请求路径上同步探测设备：每台 Wi-Fi 设备需 4 次 ideviceinfo 往返 lockdownd，
	// 同步执行曾让首页 ~3s 才返回。设备状态由后台 statusPoller 持续刷新
	// （presence 每 4s / detail 每 30s），并经 SSE 首帧即时对齐 + 实时推送，
	// 故这里直接用内存缓存渲染（秒开）。需要强制刷新时走「刷新设备状态」(/api/refresh)。
	app.mu.RLock()
	devices := make([]*device, 0, len(app.devices))
	configs := make(map[string]*backupConfig)
	backupStatuses := make(map[string]bool)
	activeOperations := make(map[string]string)
	hasBackupInProgress := len(app.backupInProgress) > 0

	for udid, device := range app.devices {
		// 创建设备副本并使用部署时区
		deviceCopy := *device
		deviceCopy.LastBackup = app.inDeploymentTime(device.LastBackup)
		devices = append(devices, &deviceCopy)
		if config, exists := app.configs[udid]; exists {
			configs[udid] = cloneBackupConfig(config)
			app.overlayBackupHoldUnsafe(configs[udid])
		} else {
			// 模板始终需要一份配置（避免 nil 解引用）；用安全默认值兜底
			configs[udid] = &backupConfig{
				UDID:            udid,
				Name:            device.Name,
				StartTime:       "18:00",
				EndTime:         "06:00",
				BackupInterval:  24,
				MinBatteryLevel: 20,
				BackupDirectory: dirBackups,
			}
		}
		// 记录备份状态
		backupStatuses[udid] = app.backupInProgress[udid]
		activeOperations[udid] = app.activeOperationUnsafe(udid)
	}
	app.mu.RUnlock()

	// 按在线状态和设备名称排序，避免每次显示乱序
	sort.Slice(devices, func(i, j int) bool {
		// 首先按在线状态排序（在线设备优先）
		if devices[i].IsOnline != devices[j].IsOnline {
			return devices[i].IsOnline // true排在false前面
		}
		// 然后按设备名称排序
		if devices[i].Name == devices[j].Name {
			return devices[i].UDID < devices[j].UDID
		}
		return devices[i].Name < devices[j].Name
	})

	// 网络设备「自动发现的 IP」（经 netmuxd usbmux ListDevices）；netmuxd 不可达时为空
	discoveredIPs := app.discoveredNetworkIPs()
	staleAlertDays := app.slaStore.AllStaleAlertDays()

	data := struct {
		Locale                        string
		Timezone                      string
		Devices                       []*device
		Configs                       map[string]*backupConfig
		StaleAlertDays                map[string]int
		BackupStatuses                map[string]bool
		ActiveOperations              map[string]string
		HasBackupInProgress           bool
		EncryptionAvailable           bool
		ExperimentalOperationsEnabled bool
		DiscoveredIPs                 map[string]string
		InitialStatus                 statusSnapshot
		Version                       string
		Commit                        string
		SourceURL                     string
		CSRFToken                     string
		AuthEnabled                   bool
		ConnectorEnabled              bool
		ConnectorDownloadBaseURL      string
	}{
		Locale:                        i18n.ResolveRequest(r),
		Timezone:                      app.deploymentLocation().String(),
		InitialStatus:                 app.buildStatusSnapshot(),
		Devices:                       devices,
		Configs:                       configs,
		StaleAlertDays:                staleAlertDays,
		BackupStatuses:                backupStatuses,
		ActiveOperations:              activeOperations,
		HasBackupInProgress:           hasBackupInProgress,
		EncryptionAvailable:           app.secretStore != nil && app.secretStore.Available(),
		ExperimentalOperationsEnabled: app.enableExperimentalOperations,
		DiscoveredIPs:                 discoveredIPs,
		Version:                       buildinfo.Version,
		Commit:                        buildinfo.Commit,
		SourceURL:                     buildinfo.SourceURL,
		CSRFToken:                     app.csrfManager.Token(),
		AuthEnabled:                   app.authManager.Enabled(),
		ConnectorEnabled:              app.remoteBridgeEnabled(),
		ConnectorDownloadBaseURL:      app.runtimeConfig.ConnectorDownloadBaseURL,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := app.htmlTemplate.Execute(w, data); err != nil {
		log.Printf("event=ui.template_render_failed page=console error=%v", err)
		writeError(w, http.StatusInternalServerError, i18n.PageRenderFailed)
		return
	}
}

func (app *application) handleOnboarding(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	data := struct {
		Locale           string
		Timezone         string
		CSRFToken        string
		Version          string
		Commit           string
		SourceURL        string
		ConnectorEnabled bool
	}{
		Locale:           i18n.ResolveRequest(r),
		Timezone:         app.deploymentLocation().String(),
		CSRFToken:        app.csrfManager.Token(),
		Version:          buildinfo.Version,
		Commit:           buildinfo.Commit,
		SourceURL:        buildinfo.SourceURL,
		ConnectorEnabled: app.remoteBridgeEnabled(),
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := app.onboardingTemplate.Execute(w, data); err != nil {
		log.Printf("event=ui.template_render_failed page=onboarding error=%v", err)
		writeError(w, http.StatusInternalServerError, i18n.PageRenderFailed)
	}
}

func (app *application) handleVersion(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{
		"version":     buildinfo.Version,
		"build_date":  buildinfo.BuildDate,
		"description": buildinfo.Description,
		"commit":      buildinfo.Commit,
		"source_url":  buildinfo.SourceURL,
		"license":     buildinfo.LicenseID,
	})
}

func (app *application) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}

	app.mu.RLock()
	connectionServices := app.connectionServicesUnsafe()
	canRefresh := app.connectionAdmissionUnsafe(nil) == nil
	backupCount := len(app.backupInProgress)
	backupDevices := make([]string, 0, backupCount)
	backupUDIDs := make([]string, 0, backupCount)
	for udid := range app.backupInProgress {
		backupUDIDs = append(backupUDIDs, udid)
		if device, exists := app.devices[udid]; exists {
			backupDevices = append(backupDevices, device.Name)
		} else {
			backupDevices = append(backupDevices, udid[:8]+"...")
		}
	}
	app.mu.RUnlock()

	// 加密能力（缺密钥时降级；UI 据此灰置加密/恢复相关控件）
	encAvailable := app.secretStore != nil && app.secretStore.Available()

	snapshot := app.buildStatusSnapshot()
	payload := map[string]interface{}{
		"connection_services":       connectionServices,
		"timezone":                  app.deploymentLocation().String(),
		"devices":                   snapshot.Devices,
		"backup_jobs_revision":      snapshot.BackupJobsRevision,
		"backup_in_progress_count":  backupCount,
		"backup_devices":            backupDevices,
		"backup_udids":              backupUDIDs,
		"can_refresh":               backupCount == 0 && canRefresh,
		"encryption_available":      encAvailable,
		"encryption_key_configured": encAvailable,
	}
	if app.remoteBridgeEnabled() {
		active := snapshot.ActiveConnectors
		if active == nil {
			active = []connectorTunnelView{}
		}
		payload["active_connectors"] = active
	}
	writeJSON(w, http.StatusOK, payload)
}

func (app *application) handleRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}

	// 检查是否有设备在备份中
	app.mu.RLock()
	backupCount := len(app.backupInProgress)
	app.mu.RUnlock()

	if backupCount > 0 {
		// 有备份在进行中，使用轻量级刷新
		app.RefreshDevicesStatus()
		writeSuccess(w, i18n.RefreshLightweight)
	} else {
		// 没有备份在进行中，使用完整刷新
		if err := app.RefreshDevices(); err != nil {
			writeOperationError(w, http.StatusConflict, err, i18n.OperationFailed)
			return
		}
		writeSuccess(w, i18n.RefreshComplete)
	}
}

// handleRestartUSBMuxD 重启「设备连接服务」—— usbmuxd(USB) + netmuxd(Wi-Fi) 两个守护进程。
// 端点名保持 /api/restart-usbmuxd 兼容旧调用方，但行为已扩为重启两者。
func (app *application) handleRestartUSBMuxD(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}

	targets := app.connectionTargets()
	if err := app.reserveConnectionRecovery(targets, true); err != nil {
		writeOperationError(w, http.StatusConflict, err, i18n.OperationFailed)
		return
	}
	go func() { _ = app.executeConnectionRecovery(app.rootCtx, targets, true) }()

	writeSuccess(w, i18n.ConnectionRestartStarted)
}

func (app *application) handleBackup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}

	udid := extractUDIDFromPath(r.URL.Path, "/api/backup/")
	if udid == "" {
		writeError(w, http.StatusBadRequest, i18n.InvalidUDID)
		return
	}

	request, err := readBackupRequest(w, r)
	if err != nil {
		writeOperationError(w, http.StatusBadRequest, err, i18n.InvalidJSON)
		return
	}

	// 同步预检：被限制（离线/正忙/未充电/电量不足）时立即返回原因码，前端据此本地化提示，
	// 避免「点了立即备份却被静默跳过」。PerformBackup 内部仍会再校验作为防御。
	if code, batt, minB := app.backupGateReason(udid); code != "" {
		payload := apiMessage(w, "api."+code, map[string]any{"battery": batt, "min_battery": minB}, true)
		payload["error_code"], payload["battery"], payload["min_battery"] = code, batt, minB
		writeJSON(w, http.StatusConflict, payload)
		return
	}

	job, err := app.beginBackupJobWithOptions(udid, "", "", backupJobOptions{
		ctx:              r.Context(),
		automatic:        false,
		source:           "manual",
		resumeHold:       true,
		checkBusyProbe:   true,
		checkBatteryGate: true,
		request:          request,
	})
	if err != nil {
		status := http.StatusConflict
		payload := operationErrorPayload(w, err, i18n.OperationFailed)
		if admissionStatus, code, ok := historyAdmissionHTTPStatus(err); ok {
			status = admissionStatus
			payload["error_code"] = code
		} else {
			var translated *i18n.Error
			if errors.As(err, &translated) {
				switch translated.Code {
				case i18n.BackupBusy:
					payload["error_code"] = "backup_busy"
				case i18n.NotCharging:
					payload["error_code"] = "not_charging"
				case i18n.LowBattery:
					payload["error_code"] = "low_battery"
				case i18n.Offline:
					payload["error_code"] = "offline"
				}
			}
		}
		writeJSON(w, status, payload)
		return
	}
	app.broadcastStatus()
	go app.runBackupJob(job)
	payload := apiMessage(w, i18n.BackupStarted, nil, false)
	payload["backup_state"] = backupStateStarting
	payload["backup_job_id"] = job.id
	payload["requested_mode"] = job.request.Mode
	payload["backup_storage_mode"] = job.storageMode()
	writeJSON(w, http.StatusAccepted, payload)
}

// handleSaveConfig 保存设备备份配置（改为 merge 模式）。
//
// merge 语义：
//   - 请求 JSON 中「未出现的字段」→ 保留旧值（旧前端不带 network_address 时不清空已存值）
//   - 请求 JSON 中「显式传入的字段」→ 覆盖（包括显式传空字符串）
//
// 实现：先解析为 map[string]json.RawMessage，再逐字段写入旧配置。
func (app *application) handleSaveConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}

	udid := extractUDIDFromPath(r.URL.Path, "/api/save-config/")
	if udid == "" {
		writeError(w, http.StatusBadRequest, i18n.InvalidUDID)
		return
	}
	if app.rejectRemovedDeviceOperation(w, udid) {
		return
	}

	// 解析请求体为原始 JSON map，保留字段出现信息
	var rawFields map[string]json.RawMessage
	if err := decodeRequestJSON(r, &rawFields); err != nil {
		writeError(w, http.StatusBadRequest, i18n.InvalidJSON)
		return
	}

	// stale_alert_days 独立持久化至 sla_alerts.json，严禁写入 backup_configs.json（保持 v1.6.1 100% 无损回滚）。
	var (
		hasStaleAlertDays bool
		staleAlertDays    int
	)
	configFields := rawFields
	if rawStale, ok := rawFields["stale_alert_days"]; ok {
		hasStaleAlertDays = true
		if err := decodeStrictIntJSON(rawStale, &staleAlertDays); err != nil {
			writeOperationError(w, http.StatusBadRequest, &i18n.Error{
				Code:   i18n.ConfigFieldInvalid,
				Params: map[string]any{"field": "stale_alert_days"},
				Detail: err.Error(),
				Cause:  err,
			}, i18n.ConfigInvalid)
			return
		}
		if err := validateStaleAlertDays(staleAlertDays); err != nil {
			writeOperationError(w, http.StatusBadRequest, err, i18n.ConfigInvalid)
			return
		}
		configFields = make(map[string]json.RawMessage, len(rawFields)-1)
		for k, v := range rawFields {
			if k != "stale_alert_days" {
				configFields[k] = v
			}
		}
	}

	app.configPersistMu.Lock()
	candidate, oldDirectory, oldIP, existedInConfigs, status, err := app.prepareSaveConfigCandidateLocked(udid, configFields)
	if err != nil {
		app.configPersistMu.Unlock()
		writeOperationError(w, status, err, i18n.ConfigInvalid)
		return
	}
	if oldDirectory != candidate.BackupDirectory {
		if candidate.HistoryPolicyPending {
			app.configPersistMu.Unlock()
			writeError(w, http.StatusConflict, i18n.Busy)
			return
		}
		// 改目录需在释放 configPersistMu 后预占设备并扫描待提交副本，避免持配置锁等待 Store.opMu，
		// 同时绝不提前调用 acquireHistoryMutation，防止 409/503 时产生取消索引扫描/清缓存副作用。
		app.configPersistMu.Unlock()

		app.mu.Lock()
		if err := app.deviceRemovalBlockedUnsafe(udid); err != nil {
			app.mu.Unlock()
			writeOperationError(w, http.StatusConflict, err, i18n.OperationFailed)
			return
		}
		if app.backupInProgress[udid] || app.sealingInProgress[udid] || app.checkInProgress[udid] || app.deviceRemovalPending[udid] {
			app.mu.Unlock()
			writeOperationError(w, http.StatusConflict, errDeviceBusy, i18n.Busy)
			return
		}
		app.backupInProgress[udid] = true
		app.mu.Unlock()
		defer func() {
			app.mu.Lock()
			delete(app.backupInProgress, udid)
			app.mu.Unlock()
			app.broadcastStatus()
			app.warmController().wakeIfPending()
		}()

		releaseWarm, wErr := app.invalidateAndPreemptWarmWork(r.Context(), udid)
		if wErr != nil {
			writeOperationError(w, http.StatusConflict, wErr, i18n.Busy)
			return
		}
		defer releaseWarm()

		if err := app.checkDeviceSealingAdmission(r.Context(), udid, true, !candidate.History.Enabled); err != nil {
			status := http.StatusConflict
			payload := operationErrorPayload(w, err, i18n.HistoryUnavailable)
			if admissionStatus, code, ok := historyAdmissionHTTPStatus(err); ok {
				status = admissionStatus
				payload["error_code"] = code
			}
			writeJSON(w, status, payload)
			return
		}

		// 扫描通过后重新获取配置锁，基于最新配置重做 merge、默认值、校验与 pending 检查，保留并发写入的其他字段。
		app.configPersistMu.Lock()
		candidate, oldDirectory, oldIP, existedInConfigs, status, err = app.prepareSaveConfigCandidateLocked(udid, configFields)
		if err != nil {
			app.configPersistMu.Unlock()
			writeOperationError(w, status, err, i18n.ConfigInvalid)
			return
		}
		if oldDirectory != candidate.BackupDirectory && candidate.HistoryPolicyPending {
			app.configPersistMu.Unlock()
			writeError(w, http.StatusConflict, i18n.Busy)
			return
		}
	}
	if hasStaleAlertDays {
		if err := app.slaStore.CheckWritable(); err != nil {
			app.configPersistMu.Unlock()
			writeOperationError(w, http.StatusInternalServerError, err, i18n.ConfigSaveFailed)
			return
		}
	}

	var (
		prevConfig  backupConfig
		hadPrevious bool
	)
	app.mu.RLock()
	if prev, ok := app.configs[udid]; ok && prev != nil {
		prevConfig = *prev
		hadPrevious = true
	}
	held := app.backupHoldUnsafe(udid).Held
	app.mu.RUnlock()

	wroteConfig := false
	if len(configFields) > 0 || !existedInConfigs {
		if err := app.configStore.Put(candidate); err != nil {
			app.configPersistMu.Unlock()
			writeOperationError(w, http.StatusInternalServerError, err, i18n.ConfigSaveFailed)
			return
		}
		wroteConfig = true
	}

	activeNow := candidate.AutoBackupEnabled && !held
	shouldSyncSLA := hasStaleAlertDays || !hadPrevious || prevConfig.AutoBackupEnabled != candidate.AutoBackupEnabled
	if shouldSyncSLA && app.slaStore != nil {
		var daysPtr *int
		if hasStaleAlertDays {
			daysPtr = &staleAlertDays
		}
		if err := app.slaStore.UpdatePolicyAndActiveState(udid, daysPtr, &activeNow, app.nowTime()); err != nil {
			if hasStaleAlertDays {
				if wroteConfig {
					if hadPrevious {
						_ = app.configStore.Put(prevConfig)
					} else {
						app.mu.RLock()
						rollbackConfigs := app.backupConfigsSnapshotUnsafe()
						app.mu.RUnlock()
						_ = app.configStore.Replace(rollbackConfigs)
					}
				}
				app.configPersistMu.Unlock()
				writeOperationError(w, http.StatusInternalServerError, err, i18n.ConfigSaveFailed)
				return
			}
			app.addWarnLog(udid, fmt.Sprintf("event=sla.state_sync_failed error=%v", err))
		}
	}

	if wroteConfig {
		app.mu.Lock()
		app.overlayBackupHoldUnsafe(&candidate)
		app.configs[udid] = &candidate
		app.mu.Unlock()
	}
	app.configPersistMu.Unlock()

	if hasStaleAlertDays {
		app.broadcastStatus()
	}
	if oldDirectory != candidate.BackupDirectory {
		app.invalidateBackupIndexDevice(udid)
	}

	// netmuxd 同步：IP 改址/清空 → 重启 netmuxd 清掉旧条目再重放当前 IP（netmuxd 不更新已存
	// UDID 的地址，否则旧 IP 残留）；仅新增/不变 → add_device 重放（幂等）。均异步，不阻塞响应。
	newIP := candidate.NetworkAddress
	switch netmuxdSyncDecision(oldIP, newIP) {
	case netmuxdReset:
		app.addInfoLog(udid, fmt.Sprintf("event=network.address_changed old_ip=%q new_ip=%q Restarting netmuxd", oldIP, newIP))
		app.queueNetworkServiceRestart()
	case netmuxdReplay:
		go app.replayAddDevice()
	}

	writeSuccess(w, i18n.ConfigSaved)
}

// prepareSaveConfigCandidateLocked 必须在持有 app.configPersistMu 时调用。
func (app *application) prepareSaveConfigCandidateLocked(udid string, rawFields map[string]json.RawMessage) (backupConfig, string, string, bool, int, error) {
	app.mu.RLock()
	if err := app.deviceRemovalBlockedUnsafe(udid); err != nil {
		app.mu.RUnlock()
		return backupConfig{}, "", "", false, http.StatusConflict, err
	}

	// 取出旧配置（或创建新配置）
	old, exists := app.configs[udid]
	candidate := *app.defaultBackupConfig(udid, "")
	if !exists {
		old = &candidate
	} else {
		candidate = *old
	}
	oldDirectory := old.BackupDirectory
	oldIP := old.NetworkAddress // merge 前捕获旧 IP，用于判断 netmuxd 是否需重置
	deviceName := ""
	if device, ok := app.devices[udid]; ok {
		deviceName = device.Name
	}
	app.mu.RUnlock()

	// merge：只更新请求中明确出现的字段
	if err := mergeBackupConfig(&candidate, rawFields); err != nil {
		return backupConfig{}, "", "", exists, http.StatusBadRequest, err
	}

	// UDID 始终以 URL 路径为准
	candidate.UDID = udid

	// 设备名称以运行时最新为准
	if deviceName != "" {
		candidate.Name = deviceName
	}
	app.applyBackupConfigDefaults(&candidate)
	app.mu.RLock()
	app.overlayBackupHoldUnsafe(&candidate)
	app.mu.RUnlock()
	if err := validateBackupConfig(candidate, []string{app.paths.BackupsRoot}); err != nil {
		return backupConfig{}, "", "", exists, http.StatusBadRequest, err
	}
	return candidate, oldDirectory, oldIP, exists, http.StatusOK, nil
}

func decodeStrictIntJSON(raw json.RawMessage, dst *int) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return errors.New("integer value required")
	}
	if err := json.Unmarshal([]byte(trimmed), dst); err != nil {
		return err
	}
	return nil
}

// handleCheckBackupDir 校验「保存位置」是否可用（可创建+可写，未被文件占用）。不限制目录范围。
func (app *application) handleCheckBackupDir(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, i18n.CSRFRequired)
		return
	}
	var body struct {
		Path string `json:"path"`
	}
	if err := decodeRequestJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, i18n.InvalidJSON)
		return
	}
	ok, err := checkBackupDir(body.Path)
	if ok {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	payload := operationErrorPayload(w, err, i18n.OperationFailed)
	payload["ok"], payload["reason"] = false, payload["error"]
	writeJSON(w, http.StatusOK, payload)
}

// handleDeleteBackup 删除该设备在本机的整份备份（破坏性）。需 CSRF + 设备名二次确认。
func (app *application) handleDeleteBackup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, i18n.CSRFRequired)
		return
	}
	if !app.requireExperimentalOperations(w) {
		return
	}
	udid := extractUDIDFromPath(r.URL.Path, "/api/delete-backup/")
	if app.rejectRemovedDeviceOperation(w, udid) {
		return
	}
	var body struct {
		ConfirmName string `json:"confirm_name"`
	}
	if err := decodeRequestJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, i18n.InvalidJSON)
		return
	}
	app.mu.RLock()
	dev, ok := app.devices[udid]
	name := ""
	if ok {
		name = dev.Name
	}
	app.mu.RUnlock()
	if !ok {
		writeError(w, http.StatusNotFound, i18n.DeviceNotFound)
		return
	}
	if strings.TrimSpace(body.ConfirmName) != name {
		writeError(w, http.StatusConflict, i18n.ConfirmNameMismatch)
		return
	}
	if err := app.DeleteDeviceBackup(udid); err != nil {
		writeOperationError(w, http.StatusConflict, err, i18n.OperationFailed)
		return
	}
	writeSuccess(w, i18n.BackupDeleted)
}

// handleEncryptionStatus 返回设备当前是否启用备份加密（WillEncrypt），供加密页显示当前状态。
func (app *application) handleEncryptionStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	udid := extractUDIDFromPath(r.URL.Path, "/api/encryption-status/")
	app.mu.RLock()
	currentDevice, ok := app.devices[udid]
	var devCopy device
	online := false
	if ok {
		devCopy = *currentDevice
		online = currentDevice.IsOnline
	}
	app.mu.RUnlock()
	if !ok || !online {
		writeJSON(w, http.StatusOK, map[string]interface{}{"online": false})
		return
	}
	release, taskErr := app.beginConnectionTask(&devCopy)
	if taskErr != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"online": online, "unknown": true})
		return
	}
	defer release()
	out, err := app.runIdeviceCmd(r.Context(), cmdKindShort, &devCopy, cmdIdeviceInfo, "-q", "com.apple.mobile.backup", "-k", "WillEncrypt")
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"online": true, "unknown": true})
		return
	}
	will := strings.TrimSpace(strings.ToLower(string(out))) == "true"
	writeJSON(w, http.StatusOK, map[string]interface{}{"online": true, "will_encrypt": will})
}

// handleTestDeviceIP 探测「设备 IP」是否可达（lockdown over Wi-Fi: 62078）。
// 等待 netmuxd 注册并确认设备上线后才返回成功，同时返回状态供页面立即更新。
func (app *application) handleTestDeviceIP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, i18n.CSRFRequired)
		return
	}
	udid := extractUDIDFromPath(r.URL.Path, "/api/test-ip/")
	if udid == "" {
		writeError(w, http.StatusBadRequest, i18n.InvalidUDID)
		return
	}
	if app.rejectRemovedDeviceOperation(w, udid) {
		return
	}
	var body struct {
		IP string `json:"ip"`
	}
	if err := decodeRequestJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, i18n.InvalidJSON)
		return
	}
	ip := strings.TrimSpace(body.IP)
	if ip == "" {
		payload := apiMessage(w, i18n.IPRequired, nil, true)
		payload["ok"], payload["reason"] = false, payload["error"]
		writeJSON(w, http.StatusBadRequest, payload)
		return
	}
	addr, err := parseDeviceNetworkAddress(ip)
	if err != nil {
		payload := operationErrorPayload(w, err, i18n.IPInvalid)
		payload["ok"], payload["reason"] = false, payload["error"]
		writeJSON(w, http.StatusBadRequest, payload)
		return
	}
	ip = addr.String()
	if err := app.callAddDevice(udid, ip); err != nil {
		payload := operationErrorPayload(w, err, i18n.IPConnectionFailed)
		payload["ok"], payload["reason"], payload["ip"] = false, payload["error"], ip
		writeJSON(w, http.StatusOK, payload)
		return
	}
	if app.refreshPresence() {
		app.refreshDetails()
	}
	snapshot := app.buildStatusSnapshot()
	connected := false
	for _, device := range snapshot.Devices {
		if device.UDID == udid {
			connected = device.Online
			break
		}
	}
	payload := map[string]any{"ok": connected, "reason": "", "ip": ip, "status": snapshot}
	if !connected {
		for key, value := range apiMessage(w, i18n.IPDeviceOffline, nil, true) {
			payload[key] = value
		}
		payload["reason"] = payload["error"]
	}
	app.broadcastStatus()
	writeJSON(w, http.StatusOK, payload)
}

// mergeBackupConfig 将 rawFields 中出现的字段合并到 dst。
// 未出现的字段保留 dst 的原值。
func mergeBackupConfig(dst *backupConfig, rawFields map[string]json.RawMessage) error {
	known := map[string]any{
		"name": &dst.Name, "start_time": &dst.StartTime, "end_time": &dst.EndTime,
		"backup_interval": &dst.BackupInterval, "min_battery_level": &dst.MinBatteryLevel,
		"only_when_charging": &dst.OnlyWhenCharging, "backup_directory": &dst.BackupDirectory,
		"auto_backup_enabled": &dst.AutoBackupEnabled, "network_address": &dst.NetworkAddress,
		"last_backup_connection": &dst.LastBackupConnection, "restore_enabled": &dst.RestoreEnabled,
	}
	for field, value := range rawFields {
		target, ok := known[field]
		if !ok {
			return i18n.NewError(i18n.ConfigUnknownField, map[string]any{"field": field})
		}
		if err := json.Unmarshal(value, target); err != nil {
			return &i18n.Error{Code: i18n.ConfigFieldInvalid, Params: map[string]any{"field": field}, Detail: err.Error(), Cause: err}
		}
	}
	return nil
}

func (app *application) handlePairDevice(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}

	udid := extractUDIDFromPath(r.URL.Path, "/api/pair/")
	if udid == "" {
		writeError(w, http.StatusBadRequest, i18n.InvalidUDID)
		return
	}
	if app.rejectRemovedDeviceOperation(w, udid) {
		return
	}

	// 检查设备是否存在
	app.mu.RLock()
	device, exists := app.devices[udid]
	device = cloneDevice(device)
	app.mu.RUnlock()

	if !exists {
		writeError(w, http.StatusNotFound, i18n.DeviceNotFound)
		return
	}

	release, err := app.beginConnectionTask(device)
	if err != nil {
		writeOperationError(w, http.StatusConflict, err, i18n.OperationFailed)
		return
	}
	if isLocalUSBDevice(device) {
		app.mu.Lock()
		delete(app.usbPairingRetry, udid)
		acquired, usbGen := app.acquireLocalUSBPairingSlotUnsafe(udid)
		app.mu.Unlock()
		if !acquired {
			release()
			payload := apiMessage(w, i18n.PairingStarted, nil, false)
			payload["pairing_state"] = pairingStateChecking
			writeJSON(w, http.StatusAccepted, payload)
			return
		}
		app.broadcastStatus()
		go func() {
			defer release()
			var check uint64
			defer func() {
				app.releaseLocalUSBPairingSlot(udid, check)
			}()
			state, errCode, issuedCheck := app.pairDeviceInTaskWithOptions(device, true)
			check = issuedCheck
			if state != "" {
				app.recordLocalUSBPairingOutcome(udid, state, errCode, usbGen)
			}
		}()
	} else {
		app.setPairingState(udid, pairingStateChecking, "", "")
		go func() { defer release(); app.pairDeviceInTask(device) }()
	}

	payload := apiMessage(w, i18n.PairingStarted, nil, false)
	payload["pairing_state"] = pairingStateChecking
	writeJSON(w, http.StatusAccepted, payload)
}

// handleNotificationConfig 处理通知配置
func (app *application) handleNotificationConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		// 获取通知配置
		config, err := app.notificationConfigStore.Public()
		if err != nil {
			writeOperationError(w, http.StatusInternalServerError, err, i18n.NotificationConfigLoadFailed)
			return
		}
		writeJSON(w, http.StatusOK, config)

	case http.MethodPost:
		// 保存通知配置
		var config notificationConfig
		if err := decodeRequestJSON(r, &config); err != nil {
			writeError(w, http.StatusBadRequest, i18n.InvalidJSON)
			return
		}

		// 先在内存中合并现有秘密并验证所有已启用通知器；验证失败不得落盘。
		preview, err := app.notificationConfigStore.Preview(&config)
		if err != nil {
			writeOperationError(w, http.StatusBadRequest, err, i18n.NotificationConfigInvalid)
			return
		}
		notificationManager, err := newNotificationManagerFromConfig(preview, app.runtimeConfig.WebhookAllowCIDRs, app.nowTime)
		if err != nil {
			writeOperationError(w, http.StatusBadRequest, err, i18n.NotificationConfigInvalid)
			return
		}

		// 保存配置
		if err := app.notificationConfigStore.Save(&config); err != nil {
			notificationManager.Close()
			writeOperationError(w, http.StatusInternalServerError, err, i18n.NotificationConfigSaveFailed)
			return
		}

		// 发布已验证、已落盘的通知管理器。
		oldManager := app.replaceNotificationManager(notificationManager)
		if oldManager != nil {
			oldManager.Close()
		}

		writeSuccess(w, i18n.NotificationConfigSaved)

	default:
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
	}
}

// handleNotificationTest 处理通知测试
func (app *application) handleNotificationTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}

	var testData struct {
		NotifierName string `json:"notifier_name"`
		MessageType  string `json:"message_type"`
	}

	if err := decodeRequestJSON(r, &testData); err != nil {
		writeError(w, http.StatusBadRequest, i18n.InvalidJSON)
		return
	}

	manager := app.notificationManagerSnapshot()
	if manager == nil {
		writeError(w, http.StatusServiceUnavailable, i18n.NotificationUnavailable)
		return
	}

	message := manager.NewTestMessage(notificationType(testData.MessageType))
	if message == nil {
		writeError(w, http.StatusBadRequest, i18n.NotificationTypeUnsupported)
		return
	}
	if message.Type == notificationBackupWaitingAuthorization && app.runtimeConfig.BackupAuthorizationTimeout > 0 {
		secs := int64(app.runtimeConfig.BackupAuthorizationTimeout / time.Second)
		if secs == 0 {
			secs = 1
		}
		if message.Params == nil {
			message.Params = map[string]string{}
		}
		message.Params["timeout_seconds"] = fmt.Sprintf("%d", secs)
	}

	// 测试发送必须等待真实结果，不能把“已入队/零通知器”回报成已送达。
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	result := manager.SendAndWait(ctx, message)
	switch {
	case result.Attempted == 0:
		writeJSON(w, http.StatusConflict, result)
	case result.Succeeded == 0:
		writeJSON(w, http.StatusBadGateway, result)
	case result.Failed > 0:
		writeJSON(w, http.StatusMultiStatus, result)
	default:
		writeJSON(w, http.StatusOK, result)
	}
}

// handleNotificationStatus 处理通知状态查询
func (app *application) handleNotificationStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}

	manager := app.notificationManagerSnapshot()
	if manager == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"enabled":   false,
			"notifiers": []map[string]interface{}{},
		})
		return
	}

	status := map[string]interface{}{
		"enabled":   manager.IsEnabled(),
		"notifiers": manager.GetNotifiers(),
		"dropped":   manager.Dropped(),
	}

	writeJSON(w, http.StatusOK, status)
}

// handleBackupInfo 读取设备备份信息（只读）。GET /api/backup-info/{udid}
func (app *application) handleBackupInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	udid := extractUDIDFromPath(r.URL.Path, "/api/backup-info/")
	if udid == "" {
		writeError(w, http.StatusBadRequest, i18n.InvalidUDID)
		return
	}
	if app.rejectRemovedDeviceOperation(w, udid) {
		return
	}
	// 占用空间来自磁盘（遍历备份目录），与设备无关——即便下面取设备 info 失败也照样返回
	sizeHuman := humanSize(dirSizeBytes(app.deviceBackupPath(udid)))

	out, err := app.BackupInfo(r.Context(), udid)
	if err != nil {
		// 加密备份查询明确错误直接返回 409 稳定错误码；其他非密码故障（如离线/无备份）保留磁盘 size_human 降级。
		if isEncryptedBackupQueryError(err) {
			writeOperationError(w, http.StatusConflict, err, i18n.BackupInfoFailed)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"udid": udid, "info": "", "size_human": sizeHuman,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"udid": udid, "info": string(out), "size_human": sizeHuman,
	})
}

// handleBackupList 列出备份内文件（只读，CSV→JSON）。GET /api/backup-list/{udid}
func (app *application) handleBackupList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	udid := extractUDIDFromPath(r.URL.Path, "/api/backup-list/")
	if udid == "" {
		writeError(w, http.StatusBadRequest, i18n.InvalidUDID)
		return
	}
	if app.rejectRemovedDeviceOperation(w, udid) {
		return
	}
	// format=csv：命令输出逐行清洗并直接编码到响应；客户端断开时 context 会取消子进程。
	if r.URL.Query().Get("format") == "csv" {
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"backup-list-%s.csv\"", udid))
		cw := csv.NewWriter(w)
		started := false
		_, err := app.streamBackupList(r.Context(), udid, func(fields []string) error {
			started = true
			if err := cw.Write(fields); err != nil {
				return err
			}
			cw.Flush()
			return cw.Error()
		})
		if err != nil {
			if started {
				app.addWarnLog(udid, fmt.Sprintf("event=backup.list_export_failed error=%v", err))
				panic(http.ErrAbortHandler)
			}
			if !app.emptyBackupList(udid, err) {
				w.Header().Del("Content-Disposition")
				writeOperationError(w, http.StatusConflict, err, i18n.BackupListFailed)
			}
		}
		return
	}

	const maxJSONEntries = 5000
	entries, total, truncated, err := app.BackupListLimited(r.Context(), udid, maxJSONEntries)
	if err != nil {
		// 设备还没有任何本地备份 → 友好返回空清单（empty=true），而不是把 idevicebackup2 的
		// exit status 51 原始错误抛给用户。有备份但报错（加密无密码 / 离线等）仍照常返回错误。
		if total == 0 && app.emptyBackupList(udid, err) {
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"udid": udid, "entries": []backupListEntry{}, "count": 0, "truncated": false, "empty": true,
			})
			return
		}
		writeOperationError(w, http.StatusConflict, err, i18n.BackupListFailed)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"udid":      udid,
		"entries":   entries,
		"count":     total,
		"truncated": truncated,
		"empty":     false,
	})
}

// handleBackupUnback 解包备份（长操作，后台执行）。POST /api/backup-unback/{udid}
func (app *application) handleBackupUnback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, i18n.CSRFRequired)
		return
	}
	if !app.requireExperimentalOperations(w) {
		return
	}
	udid := extractUDIDFromPath(r.URL.Path, "/api/backup-unback/")
	if udid == "" {
		writeError(w, http.StatusBadRequest, i18n.InvalidUDID)
		return
	}
	if app.rejectRemovedDeviceOperation(w, udid) {
		return
	}
	// 纯本地操作：设备离线也可执行；只要求本地存在完整备份。
	if !app.hasLocalBackup(udid) {
		writeError(w, http.StatusConflict, i18n.BackupMissing)
		return
	}
	backupPath := app.deviceBackupPath(udid)
	if backupPath == "" {
		writeError(w, http.StatusConflict, i18n.BackupMissing)
		return
	}
	if err := requirePlainSQLiteManifest(filepath.Join(backupPath, "Manifest.db")); err != nil {
		writeOperationError(w, http.StatusConflict, err, i18n.OperationFailed)
		return
	}
	go func() {
		if err := app.Unback(context.Background(), udid); err != nil {
			message := fmt.Sprintf("event=unpack.request_failed error=%v", err)
			app.addErrorLog(udid, message)
			app.notifySystemEvent("unpack_failed", map[string]string{"device_udid": udid, "diagnostics": message})
		}
	}()
	writeSuccess(w, i18n.UnpackStarted)
}

// csrfHeader 状态变更端点要求的自定义头（拒绝简单跨站表单 POST）。前端所有 P4 POST 须带它。
const csrfHeader = "X-IOSBK-CSRF"

// csrfOK 简单 CSRF 防护：要求自定义头存在。跨站简单表单 POST 无法设置自定义头。
func csrfOK(r *http.Request) bool {
	return r.Header.Get(csrfHeader) != ""
}

// handleEncryption 开/关备份加密（改设备状态，后台执行）。POST /api/encryption/{udid}
func (app *application) handleEncryption(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, i18n.CSRFRequired)
		return
	}
	udid := extractUDIDFromPath(r.URL.Path, "/api/encryption/")
	if udid == "" {
		writeError(w, http.StatusBadRequest, i18n.InvalidUDID)
		return
	}
	if app.rejectRemovedDeviceOperation(w, udid) {
		return
	}
	var req struct {
		Enable   bool   `json:"enable"`
		Password string `json:"password"`
	}
	if err := decodeRequestJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, i18n.InvalidJSON)
		return
	}
	if req.Password == "" {
		writeError(w, http.StatusBadRequest, i18n.EncryptionPasswordRequired)
		return
	}
	if err := app.checkDeviceSealingAdmission(r.Context(), udid, false, true); err != nil {
		status := http.StatusConflict
		payload := operationErrorPayload(w, err, i18n.OperationFailed)
		if admissionStatus, code, ok := historyAdmissionHTTPStatus(err); ok {
			status = admissionStatus
			payload["error_code"] = code
		}
		writeJSON(w, status, payload)
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), encryptionOpTimeout)
		defer cancel()
		if err := app.SetBackupEncryption(ctx, udid, req.Enable, req.Password); err != nil {
			message := fmt.Sprintf("event=encryption.request_failed error=%v", err)
			app.addErrorLog(udid, message)
			app.notifySystemEvent("encryption_failed", map[string]string{"device_udid": udid, "diagnostics": message})
		}
	}()
	writeSuccess(w, i18n.EncryptionSubmitted)
}

// handleChangePassword 改备份密码（改设备状态，后台执行）。POST /api/backup-changepw/{udid}
func (app *application) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, i18n.CSRFRequired)
		return
	}
	udid := extractUDIDFromPath(r.URL.Path, "/api/backup-changepw/")
	if udid == "" {
		writeError(w, http.StatusBadRequest, i18n.InvalidUDID)
		return
	}
	if app.rejectRemovedDeviceOperation(w, udid) {
		return
	}
	var req struct {
		Old string `json:"old"`
		New string `json:"new"`
	}
	if err := decodeRequestJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, i18n.InvalidJSON)
		return
	}
	if req.Old == "" || req.New == "" {
		writeError(w, http.StatusBadRequest, i18n.PasswordsRequired)
		return
	}
	if err := app.checkDeviceSealingAdmission(r.Context(), udid, false, true); err != nil {
		status := http.StatusConflict
		payload := operationErrorPayload(w, err, i18n.OperationFailed)
		if admissionStatus, code, ok := historyAdmissionHTTPStatus(err); ok {
			status = admissionStatus
			payload["error_code"] = code
		}
		writeJSON(w, status, payload)
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), encryptionOpTimeout)
		defer cancel()
		if err := app.ChangeBackupPassword(ctx, udid, req.Old, req.New); err != nil {
			message := fmt.Sprintf("event=encryption.password_change_failed error=%v", err)
			app.addErrorLog(udid, message)
			app.notifySystemEvent("password_change_failed", map[string]string{"device_udid": udid, "diagnostics": message})
		}
	}()
	writeSuccess(w, i18n.PasswordChangeSubmitted)
}

// restoreReq 恢复请求体（多重确认 + 选项）。
type restoreReq struct {
	Confirmations struct {
		Understand bool   `json:"understand"`  // 理解破坏性
		DeviceName string `json:"device_name"` // 用户手输，trim 后须与设备名精确匹配
	} `json:"confirmations"`
	Password string         `json:"password"` // 加密备份需要（经 env，不入 argv）
	Options  restoreOptions `json:"options"`
}

// handleRestore 恢复备份到设备（**破坏性**，默认禁用 + 多重确认 + CSRF + 审计）。POST /api/restore/{udid}
func (app *application) handleRestore(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, i18n.CSRFRequired)
		return
	}
	udid := extractUDIDFromPath(r.URL.Path, "/api/restore/")
	if udid == "" {
		writeError(w, http.StatusBadRequest, i18n.InvalidUDID)
		return
	}
	if app.rejectRemovedDeviceOperation(w, udid) {
		return
	}

	app.mu.RLock()
	cfg, cfgOk := app.configs[udid]
	dev, devOk := app.devices[udid]
	restoreEnabled := cfgOk && cfg.RestoreEnabled
	devName := ""
	devOnline := false
	if devOk {
		devName = dev.Name
		devOnline = dev.IsOnline
	}
	app.mu.RUnlock()

	// 默认禁用：未开启恢复直接 403（审计）
	if !restoreEnabled {
		app.addWarnLog(udid, "event=restore.rejected reason=restore_disabled")
		writeError(w, http.StatusForbidden, i18n.RestoreDisabled)
		return
	}

	var req restoreReq
	if err := decodeRequestJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, i18n.InvalidJSON)
		return
	}
	if !req.Confirmations.Understand {
		writeError(w, http.StatusBadRequest, i18n.RestoreConfirmationRequired)
		return
	}
	if !devOk || !devOnline {
		writeError(w, http.StatusConflict, i18n.DeviceOffline)
		return
	}
	// 设备名 trim 后精确匹配
	if strings.TrimSpace(req.Confirmations.DeviceName) != devName {
		app.addWarnLog(udid, "event=restore.rejected reason=device_name_mismatch")
		writeError(w, http.StatusBadRequest, i18n.ConfirmNameMismatch)
		return
	}

	app.addWarnLog(udid, "event=restore.authorized Destructive restore confirmed by acknowledgement, device name and CSRF")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), restoreOpTimeout)
		defer cancel()
		if err := app.Restore(ctx, udid, req.Password, req.Options); err != nil {
			message := fmt.Sprintf("event=restore.failed error=%v", err)
			app.addErrorLog(udid, message)
			app.notifySystemEvent("restore_failed", map[string]string{"device_udid": udid, "diagnostics": message})
		}
	}()
	writeSuccess(w, i18n.RestoreStarted)
}

// handleNotifications 处理通知设置页面
func (app *application) handleNotifications(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}

	// 读取通知设置页面模板
	tmpl, err := templateFS.ReadFile("templates/notifications.html")
	if err != nil {
		log.Printf("event=ui.template_read_failed page=notifications error=%v", err)
		writeError(w, http.StatusInternalServerError, i18n.PageRenderFailed)
		return
	}

	parsed, err := template.New("notifications.html").Funcs(template.FuncMap{"t": uiText}).Parse(string(tmpl))
	if err != nil {
		log.Printf("event=ui.template_parse_failed page=notifications error=%v", err)
		writeError(w, http.StatusInternalServerError, i18n.PageRenderFailed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	data := struct {
		Locale      string
		Timezone    string
		CSRFToken   string
		Version     string
		Commit      string
		SourceURL   string
		AuthEnabled bool
	}{i18n.ResolveRequest(r), app.deploymentLocation().String(), app.csrfManager.Token(), buildinfo.Version, buildinfo.Commit, buildinfo.SourceURL, app.authManager.Enabled()}
	if err := parsed.Execute(w, data); err != nil {
		log.Printf("event=ui.template_render_failed page=notifications error=%v", err)
	}
}
