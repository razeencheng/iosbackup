package app

// 快捷指令（Shortcuts）触发接口。
//
// 设计边界：
//   - 令牌是唯一的凭据，因此只放在请求头或查询串里，绝不进 Cookie；这样手机端
//     「获取 URL 内容」动作无需登录态即可触发一次备份。
//   - 该接口只能「开始一次备份 / 读取备份状态」，不提供停止、删除、改配置等能力，
//     即便令牌泄露，最坏后果也只是重复备份。
//   - 令牌只写入加密的 secrets.enc，与备份密码同一保护级别；未配置时接口整体不可用。
//   - 令牌比较使用常量时间实现，失败次数按来源 IP 做窗口限速，避免日志与 CPU 被刷。

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"iosbackup/internal/i18n"
	"iosbackup/internal/persistence"
)

const (
	hookSecretKey      = "hook.backup_token.v1"
	hookSchemaVersion  = 1
	hookTokenBytes     = 32
	hookTokenHeader    = "X-IOSBK-Hook-Token"
	hookFailWindow     = time.Minute
	hookFailLimit      = 10
	hookDeviceMinQuery = 4 // 允许用 UDID 前缀指定设备时的最短长度，避免一次匹配到多台
)

// hookCredentials 是 secrets.enc 里保存的触发凭据。
// 令牌必须可回读，设置页才能始终展示一条可直接粘贴进快捷指令的完整 URL。
type hookCredentials struct {
	SchemaVersion int       `json:"schema_version"`
	Token         string    `json:"token"`
	CreatedAt     time.Time `json:"created_at"`
	RotatedCount  int       `json:"rotated_count"`
}

type hookDeviceRef struct {
	UDID       string `json:"udid"`
	Name       string `json:"name"`
	Online     bool   `json:"online"`
	Connection string `json:"connection,omitempty"`
}

// hookAmbiguousError 表示查询串匹配到多台设备；候选列表要回给调用方，便于它补 device 参数。
type hookAmbiguousError struct {
	devices []hookDeviceRef
}

func (e *hookAmbiguousError) Error() string {
	udids := make([]string, 0, len(e.devices))
	for _, device := range e.devices {
		udids = append(udids, device.UDID)
	}
	return "device query is ambiguous: " + strings.Join(udids, ", ")
}

// hookGuard 只限制失败尝试；令牌本身是 256 位随机值，无法被穷举。
type hookGuard struct {
	mu       sync.Mutex
	failures map[string]hookFailureWindow
}

type hookFailureWindow struct {
	count int
	until time.Time
}

func newHookGuard() *hookGuard {
	return &hookGuard{failures: make(map[string]hookFailureWindow)}
}

func (g *hookGuard) allow(ip string, now time.Time) bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	window, ok := g.failures[ip]
	if !ok {
		return true
	}
	if now.After(window.until) {
		delete(g.failures, ip)
		return true
	}
	return window.count < hookFailLimit
}

func (g *hookGuard) fail(ip string, now time.Time) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	window, ok := g.failures[ip]
	if !ok || now.After(window.until) {
		window = hookFailureWindow{until: now.Add(hookFailWindow)}
	}
	window.count++
	g.failures[ip] = window
}

func (g *hookGuard) succeed(ip string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	delete(g.failures, ip)
	g.mu.Unlock()
}

// hookAvailable 报告当前实例能否保存触发令牌。
func (app *application) hookAvailable() bool {
	return app.secretStore != nil && app.secretStore.Available()
}

// hookCredentials 读取已保存的凭据；未配置时返回 (nil, nil)，与读取失败区分开。
func (app *application) hookCredentials() (*hookCredentials, error) {
	if !app.hookAvailable() {
		return nil, nil
	}
	raw, err := app.secretStore.GetSecret(hookSecretKey)
	if errors.Is(err, persistence.ErrSecretNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read hook credentials: %w", err)
	}
	var stored hookCredentials
	if err := decodeStrictJSON([]byte(raw), &stored); err != nil {
		return nil, fmt.Errorf("parse hook credentials: %w", err)
	}
	if stored.SchemaVersion != hookSchemaVersion || stored.Token == "" {
		return nil, errors.New("hook credentials are invalid; regenerate the trigger URL")
	}
	return &stored, nil
}

func (app *application) saveHookCredentials(creds hookCredentials) error {
	if !app.hookAvailable() {
		return errors.New("secret store is unavailable")
	}
	encoded, err := json.Marshal(creds)
	if err != nil {
		return err
	}
	return app.secretStore.SetSecret(hookSecretKey, string(encoded))
}

func newHookToken() (string, error) {
	raw := make([]byte, hookTokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate trigger token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// enableHookToken 在已存在令牌时保持不变，避免重装设置页就把用户快捷指令弄失效。
func (app *application) enableHookToken() (*hookCredentials, bool, error) {
	existing, err := app.hookCredentials()
	if err != nil {
		return nil, false, err
	}
	if existing != nil {
		return existing, false, nil
	}
	return app.rotateHookToken(0)
}

func (app *application) rotateHookToken(rotated int) (*hookCredentials, bool, error) {
	token, err := newHookToken()
	if err != nil {
		return nil, false, err
	}
	creds := hookCredentials{SchemaVersion: hookSchemaVersion, Token: token, CreatedAt: time.Now().UTC(), RotatedCount: rotated}
	if err := app.saveHookCredentials(creds); err != nil {
		return nil, false, err
	}
	return &creds, true, nil
}

func (app *application) disableHookToken() error {
	if !app.hookAvailable() {
		return nil
	}
	err := app.secretStore.DeleteSecret(hookSecretKey)
	if err != nil && !errors.Is(err, persistence.ErrSecretNotFound) {
		return err
	}
	return nil
}

func hookClientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

func hookQueryValue(r *http.Request, key string) string {
	return strings.TrimSpace(r.URL.Query().Get(key))
}

func hookBearerToken(r *http.Request) string {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(header) > 7 && strings.EqualFold(header[:7], "bearer ") {
		return strings.TrimSpace(header[7:])
	}
	return ""
}

// hookProvidedTokens 收集本次请求携带的全部令牌写法（头、专用头、查询串）。
func hookProvidedTokens(r *http.Request) []string {
	provided := make([]string, 0, 3)
	for _, value := range []string{hookBearerToken(r), strings.TrimSpace(r.Header.Get(hookTokenHeader)), hookQueryValue(r, "token")} {
		if value != "" {
			provided = append(provided, value)
		}
	}
	return provided
}

// hookTokenMatches 依次尝试三种携带方式，任何一种匹配即通过。
func hookTokenMatches(r *http.Request, expected string) bool {
	if expected == "" {
		return false
	}
	for _, provided := range hookProvidedTokens(r) {
		if constantTokenEqual(provided, expected) {
			return true
		}
	}
	return false
}

// authorizeHookRequest 完成「可用性 → 停用态 → 限速 → 令牌」四步校验。
func (app *application) authorizeHookRequest(w http.ResponseWriter, r *http.Request) (*hookCredentials, bool) {
	creds, err := app.hookCredentials()
	if err != nil {
		log.Printf("event=hook.credentials_failed path=%s error=%v", r.URL.Path, err)
		writeError(w, http.StatusInternalServerError, i18n.HookUnavailable)
		return nil, false
	}
	if creds == nil {
		writeError(w, http.StatusNotFound, i18n.HookNotConfigured)
		return nil, false
	}
	ip := hookClientIP(r)
	now := time.Now()
	if !app.hookGuard.allow(ip, now) {
		writeJSON(w, http.StatusTooManyRequests, apiMessage(w, i18n.HookRateLimited, map[string]any{"minutes": 1}, true))
		return nil, false
	}
	if !hookTokenMatches(r, creds.Token) {
		app.hookGuard.fail(ip, now)
		log.Printf("event=hook.auth_failed ip=%s path=%s", ip, r.URL.Path)
		code := i18n.HookTokenRequired
		if len(hookProvidedTokens(r)) > 0 {
			code = i18n.HookTokenInvalid
		}
		writeError(w, http.StatusUnauthorized, code)
		return nil, false
	}
	app.hookGuard.succeed(ip)
	return creds, true
}

// hookDeviceRefs 返回全部已知设备（含离线），按名称排序，供选择与报错提示使用。
func (app *application) hookDeviceRefs() []hookDeviceRef {
	app.mu.RLock()
	refs := make([]hookDeviceRef, 0, len(app.devices))
	for _, device := range app.devices {
		ref, _ := app.hookDeviceRefUnsafe(device)
		refs = append(refs, ref)
	}
	app.mu.RUnlock()
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].Name != refs[j].Name {
			return refs[i].Name < refs[j].Name
		}
		return refs[i].UDID < refs[j].UDID
	})
	return refs
}

// hookDeviceRefUnsafe 复制设备信息；调用方需持有 app.mu。
func (app *application) hookDeviceRefUnsafe(device *device) (hookDeviceRef, bool) {
	if device == nil {
		return hookDeviceRef{}, false
	}
	return hookDeviceRef{UDID: device.UDID, Name: device.Name, Online: device.IsOnline, Connection: device.Connection}, true
}

func (app *application) hookDeviceRef(udid string) (hookDeviceRef, bool) {
	app.mu.RLock()
	defer app.mu.RUnlock()
	return app.hookDeviceRefUnsafe(app.devices[udid])
}

type hookMatch int

const (
	hookMatchNone hookMatch = iota
	hookMatchOne
	hookMatchMany
)

// matchHookDevice 支持完整 UDID、设备名，以及长度足够的 UDID 前缀。
func matchHookDevice(refs []hookDeviceRef, query string) (hookDeviceRef, hookMatch) {
	lowered := strings.ToLower(query)
	for _, ref := range refs {
		if strings.ToLower(ref.UDID) == lowered {
			return ref, hookMatchOne
		}
	}
	if ref, ok := matchHookDeviceName(refs, lowered); ok {
		return ref, hookMatchOne
	}
	var matches []hookDeviceRef
	for _, ref := range refs {
		if len(lowered) >= hookDeviceMinQuery && strings.HasPrefix(strings.ToLower(ref.UDID), lowered) {
			matches = append(matches, ref)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], hookMatchOne
	case 0:
		return hookDeviceRef{}, hookMatchNone
	default:
		return hookDeviceRef{}, hookMatchMany
	}
}

func matchHookDeviceName(refs []hookDeviceRef, lowered string) (hookDeviceRef, bool) {
	if lowered == "" {
		return hookDeviceRef{}, false
	}
	for _, ref := range refs {
		if ref.Name != "" && strings.ToLower(ref.Name) == lowered {
			return ref, true
		}
	}
	return hookDeviceRef{}, false
}

// resolveHookDevice 解析触发请求的目标设备。
//
// 省略 device 时只在「唯一一台在线设备」的常见场景下自动选择：多台在线时必须显式指定，
// 否则一次误触会连带备份别的手机。
func (app *application) resolveHookDevice(query string) (hookDeviceRef, error) {
	refs := app.hookDeviceRefs()
	if query == "" {
		online := make([]hookDeviceRef, 0, len(refs))
		for _, ref := range refs {
			if ref.Online {
				online = append(online, ref)
			}
		}
		switch len(online) {
		case 1:
			return online[0], nil
		case 0:
			return hookDeviceRef{}, i18n.NewError(i18n.HookDeviceOffline, nil)
		default:
			return hookDeviceRef{}, &hookAmbiguousError{devices: online}
		}
	}
	ref, match := matchHookDevice(refs, query)
	switch match {
	case hookMatchMany:
		candidates := make([]hookDeviceRef, 0, len(refs))
		for _, candidate := range refs {
			if len(query) >= hookDeviceMinQuery && strings.HasPrefix(strings.ToLower(candidate.UDID), strings.ToLower(query)) {
				candidates = append(candidates, candidate)
			}
		}
		return hookDeviceRef{}, &hookAmbiguousError{devices: candidates}
	case hookMatchNone:
		return hookDeviceRef{}, i18n.NewError(i18n.HookDeviceMissing, map[string]any{"device": query})
	default:
		return ref, nil
	}
}

// writeHookResponse 按 format=text 决定返回 JSON 还是纯文本；纯文本便于快捷指令直接朗读或通知。
func writeHookResponse(w http.ResponseWriter, r *http.Request, status int, payload map[string]any) {
	if !strings.EqualFold(hookQueryValue(r, "format"), "text") {
		writeJSON(w, status, payload)
		return
	}
	message, _ := payload["message"].(string)
	if message == "" {
		if failure, ok := payload["error"].(string); ok {
			message = failure
		}
	}
	if message == "" {
		message = http.StatusText(status)
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(message + "\n"))
}

// hookDeviceQuery 解析目标设备：优先取路径里写死的设备（/hooks/backup/<device>），
// 其次回退到 device 查询参数。路径形式让每台手机各有一条固定链接，快捷指令里不用再拼参数。
func hookDeviceQuery(r *http.Request, prefix string) string {
	escaped := r.URL.EscapedPath()
	if strings.HasPrefix(escaped, prefix+"/") {
		raw := strings.Trim(strings.TrimPrefix(escaped, prefix+"/"), "/")
		if raw != "" {
			// 设备名可能含空格、斜杠或中文，恢复成原样再参与匹配。
			if decoded, err := url.PathUnescape(raw); err == nil {
				return decoded
			}
			return raw
		}
	}
	return hookQueryValue(r, "device")
}

func (app *application) handleHookBackup(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	creds, ok := app.authorizeHookRequest(w, r)
	if !ok {
		return
	}

	ref, err := app.resolveHookDevice(hookDeviceQuery(r, "/hooks/backup"))
	if err != nil {
		app.writeHookDeviceError(w, r, err)
		return
	}

	// 与页面上的「立即备份」共用同一套门禁：离线、正忙、未充电、电量不足都会立刻返回原因码。
	if code, battery, minBattery := app.backupGateReason(ref.UDID); code != "" {
		payload := apiMessage(w, "api."+code, map[string]any{"battery": battery, "min_battery": minBattery}, true)
		payload["ok"] = false
		payload["error_code"] = code
		payload["battery"], payload["min_battery"] = battery, minBattery
		payload["device"] = hookDevicePayload(ref)
		writeHookResponse(w, r, http.StatusConflict, payload)
		return
	}

	request := backupRequest{Mode: "auto"}
	if mode := hookQueryValue(r, "mode"); mode != "" {
		normalized, err := backupRequest{Mode: mode}.normalized()
		if err != nil {
			app.writeHookDeviceError(w, r, err)
			return
		}
		request = normalized
	}

	job, err := app.beginBackupJob(ref.UDID, "", "", false, request)
	if err != nil {
		payload := operationErrorPayload(w, err, i18n.OperationFailed)
		payload["ok"] = false
		if translated, ok := err.(*i18n.Error); ok && translated.Code == i18n.BackupBusy {
			payload["error_code"] = "backup_busy"
		}
		payload["device"] = hookDevicePayload(ref)
		writeHookResponse(w, r, http.StatusConflict, payload)
		return
	}
	app.broadcastStatus()
	go app.runBackupJob(job)

	payload := apiMessage(w, i18n.BackupStarted, nil, false)
	payload["ok"] = true
	payload["state"] = "started"
	payload["device"] = hookDevicePayload(ref)
	payload["backup_job_id"] = job.id
	payload["requested_mode"] = job.request.Mode
	payload["status_url"] = app.hookURL(r, creds.Token, ref.UDID, "/hooks/status")
	writeHookResponse(w, r, http.StatusAccepted, payload)
}

func (app *application) writeHookDeviceError(w http.ResponseWriter, r *http.Request, err error) {
	var ambiguous *hookAmbiguousError
	if errors.As(err, &ambiguous) {
		payload := apiMessage(w, i18n.HookDeviceAmbiguous, map[string]any{"count": len(ambiguous.devices)}, true)
		payload["ok"] = false
		payload["devices"] = ambiguous.devices
		writeHookResponse(w, r, http.StatusConflict, payload)
		return
	}
	var translated *i18n.Error
	if errors.As(err, &translated) {
		status := http.StatusConflict
		if translated.Code == i18n.InvalidBackupMode {
			status = http.StatusBadRequest
		}
		payload := apiMessage(w, translated.Code, translated.Params, true)
		payload["ok"] = false
		writeHookResponse(w, r, status, payload)
		return
	}
	payload := operationErrorPayload(w, err, i18n.OperationFailed)
	payload["ok"] = false
	writeHookResponse(w, r, http.StatusConflict, payload)
}

func hookDevicePayload(ref hookDeviceRef) map[string]any {
	payload := map[string]any{"udid": ref.UDID, "name": ref.Name, "online": ref.Online}
	if ref.Connection != "" {
		payload["connection"] = ref.Connection
	}
	return payload
}

// handleHookStatus 供快捷指令在触发后查询进度；只读，不做任何状态变更。
func (app *application) handleHookStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	if _, ok := app.authorizeHookRequest(w, r); !ok {
		return
	}

	snapshot := app.buildStatusSnapshot()
	query := hookDeviceQuery(r, "/hooks/status")
	entries := make([]map[string]any, 0, len(snapshot.Devices))
	for _, device := range snapshot.Devices {
		if query != "" && !strings.EqualFold(device.UDID, query) && !strings.EqualFold(device.Name, query) {
			continue
		}
		entries = append(entries, hookStatusEntry(device))
	}
	if query != "" && len(entries) == 0 {
		app.writeHookDeviceError(w, r, i18n.NewError(i18n.HookDeviceMissing, map[string]any{"device": query}))
		return
	}
	payload := map[string]any{
		"ok":                 true,
		"backup_in_progress": snapshot.BackupInProgress,
		"devices":            entries,
	}
	if query != "" {
		payload["device"] = entries[0]
	}
	writeHookResponse(w, r, http.StatusOK, payload)
}

func hookStatusEntry(device deviceStatusDTO) map[string]any {
	entry := map[string]any{
		"udid":             device.UDID,
		"name":             device.Name,
		"online":           device.Online,
		"connection":       device.Conn,
		"backing_up":       device.BackingUp,
		"state":            device.BackupState,
		"active_operation": device.ActiveOperation,
	}
	if device.LastBackup != "" {
		entry["last_backup"] = device.LastBackup
	}
	if device.LastBackupAt != "" {
		entry["last_backup_at"] = device.LastBackupAt
	}
	if device.BackupJobID != "" {
		entry["backup_job_id"] = device.BackupJobID
	}
	if device.BackupProgress != nil {
		progress := map[string]any{"state": device.BackupProgress.State, "phase": device.BackupProgress.Phase}
		if device.BackupProgress.OverallPercent != nil {
			progress["percent"] = *device.BackupProgress.OverallPercent
		}
		entry["progress"] = progress
	}
	if device.LastBackupErrorCode != "" {
		entry["last_backup_error_code"] = device.LastBackupErrorCode
	}
	if device.LastBackupError != "" {
		entry["last_backup_error"] = device.LastBackupError
	}
	return entry
}

// hookURL 构造可在手机上直接打开的绝对地址。
// 设备写进路径（/hooks/backup/<udid>），这样一条链接就固定对应一台手机。
func (app *application) hookURL(r *http.Request, token, udid, path string) string {
	scheme := "http"
	if requestIsSecure(r) {
		scheme = "https"
	}
	if udid != "" {
		path += "/" + url.PathEscape(udid)
	}
	absolute := scheme + "://" + r.Host + path
	if token != "" {
		absolute += "?token=" + token
	}
	return absolute
}

// hookDeviceLinks 为每台已知设备生成一条绑定链接，供设置页展示与扫码。
func (app *application) hookDeviceLinks(r *http.Request, token string) []map[string]any {
	refs := app.hookDeviceRefs()
	links := make([]map[string]any, 0, len(refs))
	for _, ref := range refs {
		links = append(links, map[string]any{
			"udid":       ref.UDID,
			"name":       ref.Name,
			"online":     ref.Online,
			"url":        app.hookURL(r, token, ref.UDID, "/hooks/backup"),
			"status_url": app.hookURL(r, token, ref.UDID, "/hooks/status"),
		})
	}
	return links
}

type hookActionRequest struct {
	Action string `json:"action"`
}

// handleHookConfig 是设置页使用的管理接口，走正常会话 + CSRF 校验。
func (app *application) handleHookConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		app.renderHookConfig(w, r, "")
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, 1024)
		var request hookActionRequest
		if err := decodeRequestJSON(r, &request); err != nil {
			writeError(w, http.StatusBadRequest, i18n.InvalidJSON)
			return
		}
		code, status, err := app.applyHookAction(strings.TrimSpace(request.Action))
		if err != nil {
			log.Printf("event=hook.action_failed action=%s error=%v", request.Action, err)
			writeError(w, status, code)
			return
		}
		app.renderHookConfig(w, r, code)
	default:
		w.Header().Set("Allow", "GET, POST")
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
	}
}

func (app *application) applyHookAction(action string) (code string, status int, err error) {
	if !app.hookAvailable() {
		return i18n.HookUnavailable, http.StatusServiceUnavailable, errors.New("secret store is unavailable")
	}
	switch action {
	case "enable":
		if _, _, err := app.enableHookToken(); err != nil {
			return i18n.OperationFailed, http.StatusInternalServerError, err
		}
		return i18n.HookEnabled, http.StatusOK, nil
	case "rotate":
		existing, err := app.hookCredentials()
		if err != nil {
			return i18n.OperationFailed, http.StatusInternalServerError, err
		}
		rotated := 0
		if existing != nil {
			rotated = existing.RotatedCount + 1
		}
		if _, _, err := app.rotateHookToken(rotated); err != nil {
			return i18n.OperationFailed, http.StatusInternalServerError, err
		}
		return i18n.HookRotated, http.StatusOK, nil
	case "disable":
		if err := app.disableHookToken(); err != nil {
			return i18n.OperationFailed, http.StatusInternalServerError, err
		}
		return i18n.HookDisabled, http.StatusOK, nil
	default:
		return i18n.InvalidJSON, http.StatusBadRequest, errors.New("unknown action")
	}
}

func (app *application) renderHookConfig(w http.ResponseWriter, r *http.Request, code string) {
	w.Header().Set("Cache-Control", "no-store")
	creds, err := app.hookCredentials()
	if err != nil {
		log.Printf("event=hook.credentials_failed path=%s error=%v", r.URL.Path, err)
		writeError(w, http.StatusInternalServerError, i18n.HookUnavailable)
		return
	}
	payload := map[string]any{
		"ok":        true,
		"available": app.hookAvailable(),
		"enabled":   creds != nil,
		"devices":   app.hookDeviceRefs(),
	}
	if code != "" {
		payload["code"], payload["message_code"] = code, code
		payload["message"] = i18n.Text(w.Header().Get("Content-Language"), code, nil)
	}
	if creds != nil {
		payload["url"] = app.hookURL(r, creds.Token, "", "/hooks/backup")
		payload["status_url"] = app.hookURL(r, creds.Token, "", "/hooks/status")
		payload["links"] = app.hookDeviceLinks(r, creds.Token)
		payload["created_at"] = creds.CreatedAt
		payload["rotated_count"] = creds.RotatedCount
	}
	writeJSON(w, http.StatusOK, payload)
}
