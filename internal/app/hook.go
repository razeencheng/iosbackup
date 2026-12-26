package app

// 快捷指令（Shortcuts）触发接口。
//
// 设计边界：
//   - 令牌是实例级共享凭据，只放在请求头或查询串里，绝不进 Cookie；手机端
//     「获取 URL 内容」动作使用 POST 即可在不保持登录态的情况下触发备份。
//   - 该接口只能「开始一次备份 / 读取备份状态」，不提供停止、删除、改配置等能力，
//     且快捷指令触发的备份以独立来源 "shortcut" 记账，不会解除管理员暂停的自动备份计划。
//   - 路径里的 <device_id> 为设备 UDID 的 SHA-1 摘要，用于绑定目标设备、避免暴露原始硬件 UDID
//     并防止误触发其他手机；同一令牌适用于本实例的全部设备（可查全实例状态及触发任意设备）。
//   - 令牌只写入加密的 secrets.enc，与备份密码同一保护级别；未配置时接口整体不可用。
//   - 令牌比较使用常量时间实现；失败限速只拦截无效凭据，不因共享反代 IP 误伤有效令牌。

import (
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"iosbackup/internal/buildinfo"
	"iosbackup/internal/i18n"
	"iosbackup/internal/persistence"
)

const (
	hookSecretKey       = "hook.backup_token.v1"
	hookSchemaVersion   = 1
	hookTokenBytes      = 32
	hookTokenHeader     = "X-IOSBK-Hook-Token"
	hookFailWindow      = time.Minute
	hookFailLimit       = 10
	hookGuardMaxEntries = 1024
	hookDeviceMinQuery  = 4 // 允许用 SHA-1 设备 ID 前缀指定设备时的最短长度，避免一次匹配到多台
)

const (
	hookCarrierNone   = ""
	hookCarrierBearer = "bearer"
	hookCarrierHeader = "header"
	hookCarrierQuery  = "query"
)

// hookCredentials 是 secrets.enc 里保存的触发凭据。
// 令牌必须可回读，设置页才能始终展示一条可直接粘贴进快捷指令的完整 URL。
type hookCredentials struct {
	SchemaVersion int       `json:"schema_version"`
	Token         string    `json:"token"`
	CreatedAt     time.Time `json:"created_at"`
	RotatedCount  int       `json:"rotated_count"`
}

// hookDeviceID 对设备 UDID 计算 SHA-1 摘要，避免在外部触发链接、二维码和响应中暴露原始硬件 UDID。
func hookDeviceID(udid string) string {
	if udid == "" {
		return ""
	}
	sum := sha1.Sum([]byte(udid))
	return hex.EncodeToString(sum[:])
}

type hookDeviceRef struct {
	UDID       string `json:"-"`
	DeviceID   string `json:"device_id"`
	Name       string `json:"name"`
	Online     bool   `json:"online"`
	Connection string `json:"connection,omitempty"`
}

// hookAmbiguousError 表示省略设备时多台在线，或查询词命中了多台设备。
// 候选列表回给调用方，便于改用绑定设备的链接或完整设备 ID（SHA-1）。
type hookAmbiguousError struct {
	devices []hookDeviceRef
	query   string
}

func (e *hookAmbiguousError) Error() string {
	ids := make([]string, 0, len(e.devices))
	for _, device := range e.devices {
		ids = append(ids, device.DeviceID)
	}
	return "device query is ambiguous: " + strings.Join(ids, ", ")
}

// hookGuard 限制单来源的失败尝试次数，并限制追踪的来源总数以避免内存无界增长。
// 令牌本身是 256 位随机值，无法被穷举；限速仅用于约束错误请求的日志与处理噪声，
// 不会阻断携带有效令牌的正常请求。
type hookGuard struct {
	mu       sync.Mutex
	failures map[string]hookFailureWindow
	now      func() time.Time
}

func (g *hookGuard) currentTime(fallback func() time.Time) time.Time {
	if g != nil && g.now != nil {
		return g.now()
	}
	return fallback()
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
	if !now.Before(window.until) {
		delete(g.failures, ip)
		return true
	}
	return window.count < hookFailLimit
}

func (g *hookGuard) retryAfterSeconds(ip string, now time.Time) int {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	window, ok := g.failures[ip]
	if !ok || !now.Before(window.until) {
		return 0
	}
	remaining := int(window.until.Sub(now).Seconds()) + 1
	if remaining < 1 {
		return 1
	}
	return remaining
}

// fail 记录一次失败尝试；若本次恰好触发限速阈值返回 true。
func (g *hookGuard) fail(ip string, now time.Time) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pruneExpiredLocked(now)
	window, ok := g.failures[ip]
	if !ok || !now.Before(window.until) {
		if !ok && len(g.failures) >= hookGuardMaxEntries {
			g.evictEarliestLocked()
		}
		window = hookFailureWindow{until: now.Add(hookFailWindow)}
	}
	window.count++
	g.failures[ip] = window
	return window.count == hookFailLimit
}

func (g *hookGuard) pruneExpiredLocked(now time.Time) {
	for key, window := range g.failures {
		if !now.Before(window.until) {
			delete(g.failures, key)
		}
	}
}

func (g *hookGuard) evictEarliestLocked() {
	var oldestKey string
	var oldestUntil time.Time
	first := true
	for key, window := range g.failures {
		if first || window.until.Before(oldestUntil) {
			oldestKey = key
			oldestUntil = window.until
			first = false
		}
	}
	if !first {
		delete(g.failures, oldestKey)
	}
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

// enableHookToken 在已存在令牌时保持不变，避免重复启用就把用户快捷指令弄失效。
func (app *application) enableHookToken() (*hookCredentials, bool, error) {
	app.hookMu.Lock()
	defer app.hookMu.Unlock()
	return app.enableHookTokenLocked()
}

func (app *application) enableHookTokenLocked() (*hookCredentials, bool, error) {
	existing, err := app.hookCredentials()
	if err != nil {
		return nil, false, err
	}
	if existing != nil {
		return existing, false, nil
	}
	return app.rotateHookTokenLocked(0)
}

func (app *application) rotateHookToken(rotated int) (*hookCredentials, bool, error) {
	app.hookMu.Lock()
	defer app.hookMu.Unlock()
	return app.rotateHookTokenLocked(rotated)
}

func (app *application) rotateHookTokenLocked(rotated int) (*hookCredentials, bool, error) {
	token, err := newHookToken()
	if err != nil {
		return nil, false, err
	}
	creds := hookCredentials{
		SchemaVersion: hookSchemaVersion,
		Token:         token,
		CreatedAt:     app.nowTime().UTC(),
		RotatedCount:  rotated,
	}
	if err := app.saveHookCredentials(creds); err != nil {
		return nil, false, err
	}
	return &creds, true, nil
}

func (app *application) disableHookToken() error {
	app.hookMu.Lock()
	defer app.hookMu.Unlock()
	return app.disableHookTokenLocked()
}

func (app *application) disableHookTokenLocked() error {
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

type hookTokenCandidate struct {
	carrier string
	value   string
}

// hookProvidedTokens 按优先级收集请求携带的令牌：Authorization Bearer > 专用头 > 查询串。
func hookProvidedTokens(r *http.Request) []hookTokenCandidate {
	candidates := []hookTokenCandidate{
		{carrier: hookCarrierBearer, value: hookBearerToken(r)},
		{carrier: hookCarrierHeader, value: strings.TrimSpace(r.Header.Get(hookTokenHeader))},
		{carrier: hookCarrierQuery, value: hookQueryValue(r, "token")},
	}
	provided := make([]hookTokenCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.value != "" {
			provided = append(provided, candidate)
		}
	}
	return provided
}

// hookMatchToken 依次尝试三种携带方式，返回是否匹配、命中的载体以及请求提供的令牌个数。
func hookMatchToken(r *http.Request, expected string) (matched bool, carrier string, providedCount int) {
	provided := hookProvidedTokens(r)
	if expected == "" {
		return false, hookCarrierNone, len(provided)
	}
	for _, candidate := range provided {
		if constantTokenEqual(candidate.value, expected) {
			return true, candidate.carrier, len(provided)
		}
	}
	return false, hookCarrierNone, len(provided)
}

// authorizeHookRequest 完成「可用性 → 停用态 → 令牌校验 → 失败限速」校验。
// 有效令牌不受同一来源（如反向代理）上其他无效请求的限速影响；错误响应同步遵守 format=text。
func (app *application) authorizeHookRequest(w http.ResponseWriter, r *http.Request, route string) (*hookCredentials, string, bool) {
	creds, err := app.hookCredentials()
	if err != nil {
		log.Printf("event=hook.credentials_failed route=%s error=%v", route, err)
		writeHookError(w, r, http.StatusInternalServerError, i18n.HookUnavailable, nil)
		return nil, hookCarrierNone, false
	}
	if creds == nil {
		writeHookError(w, r, http.StatusNotFound, i18n.HookNotConfigured, nil)
		return nil, hookCarrierNone, false
	}
	matched, carrier, providedCount := hookMatchToken(r, creds.Token)
	if matched {
		return creds, carrier, true
	}
	ip := hookClientIP(r)
	now := app.hookGuard.currentTime(app.nowTime)
	if !app.hookGuard.allow(ip, now) {
		seconds := app.hookGuard.retryAfterSeconds(ip, now)
		if seconds < 1 {
			seconds = int(hookFailWindow.Seconds())
		}
		minutes := (seconds + 59) / 60
		if minutes < 1 {
			minutes = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		writeHookError(w, r, http.StatusTooManyRequests, i18n.HookRateLimited, map[string]any{"minutes": minutes})
		return nil, hookCarrierNone, false
	}
	if app.hookGuard.fail(ip, now) {
		log.Printf("event=hook.rate_limited ip=%q route=%s", ip, route)
	}
	log.Printf("event=hook.auth_failed ip=%q route=%s", ip, route)
	code := i18n.HookTokenRequired
	if providedCount > 0 {
		code = i18n.HookTokenInvalid
	}
	writeHookError(w, r, http.StatusUnauthorized, code, nil)
	return nil, hookCarrierNone, false
}

// hookDeviceRefs 返回全部已知受管设备（含离线，排除已移除或正在移除的设备），按名称与设备 ID 稳定排序。
func (app *application) hookDeviceRefs() []hookDeviceRef {
	app.mu.RLock()
	refs := make([]hookDeviceRef, 0, len(app.devices))
	for udid, device := range app.devices {
		if device == nil || app.isDeviceRemovedUnsafe(udid) || app.deviceRemovalPending[udid] {
			continue
		}
		if ref, ok := app.hookDeviceRefUnsafe(device); ok {
			refs = append(refs, ref)
		}
	}
	app.mu.RUnlock()
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].Name != refs[j].Name {
			return refs[i].Name < refs[j].Name
		}
		return refs[i].DeviceID < refs[j].DeviceID
	})
	return refs
}

// hookDeviceRefUnsafe 复制设备信息并使用统一的连接机器码与 SHA-1 设备 ID；调用方需持有 app.mu。
func (app *application) hookDeviceRefUnsafe(device *device) (hookDeviceRef, bool) {
	if device == nil {
		return hookDeviceRef{}, false
	}
	return hookDeviceRef{
		UDID:       device.UDID,
		DeviceID:   hookDeviceID(device.UDID),
		Name:       device.Name,
		Online:     device.IsOnline,
		Connection: connCode(device),
	}, true
}

// matchHookDevices 按「完整 SHA-1 设备 ID > 精确设备名（收集全部同名）> 4 位以上 SHA-1 前缀」统一匹配设备。
// 返回 0 项表示不存在，1 项表示唯一命中，2 项及以上表示存在歧义，绝不静默挑第一台，也不接受原始 UDID。
func matchHookDevices(refs []hookDeviceRef, query string) []hookDeviceRef {
	lowered := strings.ToLower(strings.TrimSpace(query))
	if lowered == "" {
		return nil
	}
	for _, ref := range refs {
		if strings.ToLower(ref.DeviceID) == lowered {
			return []hookDeviceRef{ref}
		}
	}
	var byName []hookDeviceRef
	for _, ref := range refs {
		if ref.Name != "" && strings.ToLower(ref.Name) == lowered {
			byName = append(byName, ref)
		}
	}
	if len(byName) > 0 {
		return byName
	}
	if len(lowered) < hookDeviceMinQuery {
		return nil
	}
	var byPrefix []hookDeviceRef
	for _, ref := range refs {
		if strings.HasPrefix(strings.ToLower(ref.DeviceID), lowered) {
			byPrefix = append(byPrefix, ref)
		}
	}
	return byPrefix
}

// resolveHookDevice 从给定设备集合中解析目标设备。
// 省略 query 时只在「唯一一台在线设备」时自动选择；多台在线或条件命中多台时均返回歧义错误。
func resolveHookDeviceFromRefs(refs []hookDeviceRef, query string) (hookDeviceRef, error) {
	if strings.TrimSpace(query) == "" {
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
	matches := matchHookDevices(refs, query)
	switch len(matches) {
	case 0:
		return hookDeviceRef{}, i18n.NewError(i18n.HookDeviceMissing, map[string]any{"device": query})
	case 1:
		return matches[0], nil
	default:
		return hookDeviceRef{}, &hookAmbiguousError{devices: matches, query: query}
	}
}

func (app *application) resolveHookDevice(query string) (hookDeviceRef, error) {
	return resolveHookDeviceFromRefs(app.hookDeviceRefs(), query)
}

func hookWantsText(r *http.Request) bool {
	return strings.EqualFold(hookQueryValue(r, "format"), "text")
}

func hookWantsHTML(r *http.Request) bool {
	if hookWantsText(r) {
		return false
	}
	return strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
}

// writeHookResponse 按 format=text 决定返回 JSON 还是纯文本；纯文本便于快捷指令直接朗读或通知。
func writeHookResponse(w http.ResponseWriter, r *http.Request, status int, payload map[string]any) {
	if !hookWantsText(r) {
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

func writeHookError(w http.ResponseWriter, r *http.Request, status int, code string, params map[string]any) {
	payload := apiMessage(w, code, params, true)
	payload["ok"] = false
	writeHookResponse(w, r, status, payload)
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
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET, POST")
		writeHookError(w, r, http.StatusMethodNotAllowed, i18n.MethodNotAllowed, nil)
		return
	}
	creds, carrier, ok := app.authorizeHookRequest(w, r, "/hooks/backup")
	if !ok {
		return
	}

	// GET 不直接触发备份：浏览器（如相机扫码打开 Safari）返回确认页，由用户点按发起 POST；
	// 非浏览器客户端返回 405，明确提示改用 POST，避免链接预览与预取误触发真实备份。
	if r.Method == http.MethodGet {
		if hookWantsHTML(r) {
			app.renderHookConfirmPage(w, r, creds)
			return
		}
		w.Header().Set("Allow", "POST")
		writeHookError(w, r, http.StatusMethodNotAllowed, i18n.HookPostRequired, nil)
		return
	}

	ref, err := app.resolveHookDevice(hookDeviceQuery(r, "/hooks/backup"))
	if err != nil {
		app.writeHookDeviceError(w, r, err)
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

	// 与页面上的「立即备份」共用同一套门禁：离线、正忙（含调度检查）、未充电、电量不足都会立刻返回原因码。
	if code, battery, minBattery := app.backupGateReason(ref.UDID); code != "" {
		payload := apiMessage(w, "api."+code, map[string]any{"battery": battery, "min_battery": minBattery}, true)
		payload["ok"] = false
		payload["error_code"] = code
		payload["battery"], payload["min_battery"] = battery, minBattery
		payload["device"] = hookDevicePayload(ref)
		writeHookResponse(w, r, http.StatusConflict, payload)
		return
	}

	job, err := app.beginShortcutBackupJobWithContext(r.Context(), ref.UDID, request)
	if err != nil {
		status := http.StatusConflict
		payload := operationErrorPayload(w, err, i18n.OperationFailed)
		payload["ok"] = false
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
		payload["device"] = hookDevicePayload(ref)
		writeHookResponse(w, r, status, payload)
		return
	}
	log.Printf("event=hook.backup_triggered udid=%s device_id=%s job_id=%s mode=%s carrier=%s", ref.UDID, ref.DeviceID, job.id, job.request.Mode, carrier)
	app.broadcastStatus()
	go app.runBackupJob(job)

	// 仅当调用方通过查询串传令牌时才把令牌拼进 status_url；使用请求头鉴权时不回显到 URL。
	statusToken := ""
	if carrier == hookCarrierQuery {
		statusToken = creds.Token
	}
	payload := apiMessage(w, i18n.BackupStarted, nil, false)
	payload["ok"] = true
	payload["state"] = "started"
	payload["source"] = "shortcut"
	payload["device"] = hookDevicePayload(ref)
	payload["backup_job_id"] = job.id
	payload["requested_mode"] = job.request.Mode
	payload["status_url"] = app.hookURL(r, statusToken, ref.DeviceID, "/hooks/status")
	writeHookResponse(w, r, http.StatusAccepted, payload)
}

type hookConfirmCandidate struct {
	DeviceID   string
	Name       string
	Online     bool
	PostPath   string
	StatusPath string
}

type hookConfirmPageData struct {
	Locale          string
	Timezone        string
	Version         string
	Commit          string
	SourceURL       string
	Token           string
	Mode            string
	Target          *hookDeviceRef
	PostPath        string
	StatusPath      string
	GateCode        string
	GateParamsJSON  string
	GateMessage     string
	ErrorCode       string
	ErrorParamsJSON string
	ErrorText       string
	Candidates      []hookConfirmCandidate
}

func marshalHookParamsJSON(params map[string]any) string {
	if len(params) == 0 {
		return ""
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return ""
	}
	return string(raw)
}

// renderHookConfirmPage 渲染扫码或浏览器打开触发链接时的二次确认页；绝不在 GET 中启动备份。
func (app *application) renderHookConfirmPage(w http.ResponseWriter, r *http.Request, creds *hookCredentials) {
	markup, err := templateFS.ReadFile("templates/hook_confirm.html")
	if err != nil {
		log.Printf("event=ui.template_read_failed page=hook_confirm error=%v", err)
		writeError(w, http.StatusInternalServerError, i18n.PageRenderFailed)
		return
	}
	parsed, err := template.New("hook_confirm.html").Funcs(template.FuncMap{"t": uiText}).Parse(string(markup))
	if err != nil {
		log.Printf("event=ui.template_parse_failed page=hook_confirm error=%v", err)
		writeError(w, http.StatusInternalServerError, i18n.PageRenderFailed)
		return
	}

	locale := i18n.ResolveRequest(r)
	data := hookConfirmPageData{
		Locale:    locale,
		Timezone:  app.deploymentLocation().String(),
		Version:   buildinfo.Version,
		Commit:    buildinfo.Commit,
		SourceURL: buildinfo.SourceURL,
		Token:     creds.Token,
		Mode:      "auto",
	}

	if mode := hookQueryValue(r, "mode"); mode != "" {
		normalized, err := backupRequest{Mode: mode}.normalized()
		if err != nil {
			data.ErrorCode = i18n.InvalidBackupMode
			data.ErrorText = i18n.Text(locale, i18n.InvalidBackupMode, nil)
		} else {
			data.Mode = normalized.Mode
		}
	}

	if data.ErrorText == "" {
		query := hookDeviceQuery(r, "/hooks/backup")
		ref, err := app.resolveHookDevice(query)
		if err != nil {
			var ambiguous *hookAmbiguousError
			if errors.As(err, &ambiguous) {
				code, params := hookAmbiguousMessage(ambiguous)
				data.ErrorCode = code
				data.ErrorParamsJSON = marshalHookParamsJSON(params)
				data.ErrorText = i18n.Text(locale, code, params)
				for _, candidate := range ambiguous.devices {
					data.Candidates = append(data.Candidates, hookConfirmCandidate{
						DeviceID:   candidate.DeviceID,
						Name:       candidate.Name,
						Online:     candidate.Online,
						PostPath:   hookRelativePath("/hooks/backup", candidate.DeviceID, data.Mode),
						StatusPath: hookRelativePath("/hooks/status", candidate.DeviceID, ""),
					})
				}
			} else {
				var translated *i18n.Error
				if errors.As(err, &translated) {
					data.ErrorCode = translated.Code
					data.ErrorParamsJSON = marshalHookParamsJSON(translated.Params)
					data.ErrorText = i18n.Text(locale, translated.Code, translated.Params)
				} else {
					data.ErrorCode = i18n.OperationFailed
					data.ErrorText = i18n.Text(locale, i18n.OperationFailed, nil)
				}
			}
		} else {
			data.Target = &ref
			data.PostPath = hookRelativePath("/hooks/backup", ref.DeviceID, data.Mode)
			data.StatusPath = hookRelativePath("/hooks/status", ref.DeviceID, "")
			if gateCode, battery, minBattery := app.backupGateReason(ref.UDID); gateCode != "" {
				gateParams := map[string]any{"battery": battery, "min_battery": minBattery}
				data.GateCode = "api." + gateCode
				data.GateParamsJSON = marshalHookParamsJSON(gateParams)
				data.GateMessage = i18n.Text(locale, data.GateCode, gateParams)
			}
		}
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := parsed.Execute(w, data); err != nil {
		log.Printf("event=ui.render_failed page=hook_confirm error=%v", err)
	}
}

func hookAmbiguousMessage(ambiguous *hookAmbiguousError) (string, map[string]any) {
	if ambiguous.query != "" {
		return i18n.HookDeviceQueryAmbiguous, map[string]any{
			"count":  len(ambiguous.devices),
			"device": ambiguous.query,
		}
	}
	return i18n.HookDeviceAmbiguous, map[string]any{"count": len(ambiguous.devices)}
}

func (app *application) writeHookDeviceError(w http.ResponseWriter, r *http.Request, err error) {
	var ambiguous *hookAmbiguousError
	if errors.As(err, &ambiguous) {
		code, params := hookAmbiguousMessage(ambiguous)
		payload := apiMessage(w, code, params, true)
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
	payload := map[string]any{"device_id": ref.DeviceID, "name": ref.Name, "online": ref.Online}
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
		writeHookError(w, r, http.StatusMethodNotAllowed, i18n.MethodNotAllowed, nil)
		return
	}
	if _, _, ok := app.authorizeHookRequest(w, r, "/hooks/status"); !ok {
		return
	}

	snapshot := app.buildStatusSnapshot()
	locale := w.Header().Get("Content-Language")
	query := hookDeviceQuery(r, "/hooks/status")

	selected := snapshot.Devices
	if query != "" {
		refs := make([]hookDeviceRef, 0, len(snapshot.Devices))
		byUDID := make(map[string]deviceStatusDTO, len(snapshot.Devices))
		for _, d := range snapshot.Devices {
			refs = append(refs, hookDeviceRef{UDID: d.UDID, DeviceID: hookDeviceID(d.UDID), Name: d.Name, Online: d.Online, Connection: d.Conn})
			byUDID[d.UDID] = d
		}
		sort.Slice(refs, func(i, j int) bool {
			if refs[i].Name != refs[j].Name {
				return refs[i].Name < refs[j].Name
			}
			return refs[i].DeviceID < refs[j].DeviceID
		})
		ref, err := resolveHookDeviceFromRefs(refs, query)
		if err != nil {
			app.writeHookDeviceError(w, r, err)
			return
		}
		selected = []deviceStatusDTO{byUDID[ref.UDID]}
	}

	entries := make([]map[string]any, 0, len(selected))
	activeBackups := 0
	onlineCount := 0
	for _, device := range selected {
		if device.BackupJobActive {
			activeBackups++
		}
		if device.Online {
			onlineCount++
		}
		entries = append(entries, hookStatusEntry(device, locale))
	}

	payload := map[string]any{
		"ok":                 true,
		"backup_in_progress": activeBackups,
		"devices":            entries,
	}
	var summaryCode string
	var summaryParams map[string]any
	if query != "" {
		payload["device"] = entries[0]
		summaryCode, summaryParams = hookDeviceStatusMessage(selected[0])
	} else {
		summaryCode = i18n.HookStatusFleet
		summaryParams = map[string]any{
			"online": onlineCount,
			"total":  len(selected),
			"active": activeBackups,
		}
	}
	payload["message_code"] = summaryCode
	if len(summaryParams) > 0 {
		payload["params"] = summaryParams
	}
	payload["message"] = i18n.Text(locale, summaryCode, summaryParams)
	writeHookResponse(w, r, http.StatusOK, payload)
}

func hookDeviceStatusMessage(device deviceStatusDTO) (string, map[string]any) {
	name := device.Name
	if name == "" {
		name = hookDeviceID(device.UDID)
	}
	if device.BackupJobActive {
		if device.BackupProgress != nil && device.BackupProgress.OverallPercent != nil {
			percent := strconv.FormatFloat(*device.BackupProgress.OverallPercent, 'f', 1, 64)
			return i18n.HookStatusDeviceRunning, map[string]any{
				"name":    name,
				"percent": percent,
			}
		}
		return i18n.HookStatusDeviceBackingUp, map[string]any{"name": name}
	}
	switch device.BackupState {
	case backupStateFailed, backupStateInterrupted:
		if device.LastBackupMessageCode != "" && i18n.HasCode(device.LastBackupMessageCode) {
			return device.LastBackupMessageCode, device.LastBackupMessageParams
		}
		if device.BackupState == backupStateInterrupted {
			return i18n.BackupCancelled, nil
		}
		return i18n.BackupFailed, nil
	case backupStateStopped:
		return i18n.BackupStoppedByUser, nil
	}
	if device.Online {
		return i18n.HookStatusDeviceOnline, map[string]any{"name": name}
	}
	return i18n.HookStatusDeviceOffline, map[string]any{"name": name}
}

func hookStatusEntry(device deviceStatusDTO, locale string) map[string]any {
	entry := map[string]any{
		"device_id":        hookDeviceID(device.UDID),
		"name":             device.Name,
		"online":           device.Online,
		"connection":       device.Conn,
		"backing_up":       device.BackupJobActive,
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
		if device.BackupProgress.Local != nil {
			progress["local"] = device.BackupProgress.Local
			if device.BackupProgress.Local.ETASeconds != nil {
				progress["eta_seconds"] = *device.BackupProgress.Local.ETASeconds
			}
		}
		entry["progress"] = progress
	}
	if device.LastBackupErrorCode != "" {
		entry["last_backup_error_code"] = device.LastBackupErrorCode
	}
	if device.LastBackupMessageCode != "" {
		entry["last_backup_message_code"] = device.LastBackupMessageCode
		if len(device.LastBackupMessageParams) > 0 {
			entry["last_backup_message_params"] = device.LastBackupMessageParams
		}
		entry["last_backup_message"] = i18n.Text(locale, device.LastBackupMessageCode, device.LastBackupMessageParams)
	}
	return entry
}

func hookRelativePath(basePath, deviceID, mode string) string {
	path := basePath
	if deviceID != "" {
		path += "/" + url.PathEscape(deviceID)
	}
	if mode != "" && mode != "auto" {
		path += "?mode=" + url.QueryEscape(mode)
	}
	return path
}

// validHookHost 校验 Host 头格式，防止伪造或畸形 Host 注入到生成的触发地址中。
func validHookHost(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, " \t\r\n/@?#\\") {
		return false
	}
	host := raw
	if parsedHost, port, err := net.SplitHostPort(raw); err == nil {
		host = parsedHost
		if port == "" {
			return false
		}
		for _, ch := range port {
			if ch < '0' || ch > '9' {
				return false
			}
		}
	} else if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		host = raw[1 : len(raw)-1]
	} else if strings.Contains(raw, ":") {
		return false
	}
	if host == "" {
		return false
	}
	if net.ParseIP(host) != nil {
		return true
	}
	for _, ch := range host {
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '.' {
			continue
		}
		return false
	}
	return !strings.HasPrefix(host, ".") && !strings.HasSuffix(host, ".")
}

func isLoopbackRequestHost(raw string) bool {
	host := raw
	if parsedHost, _, err := net.SplitHostPort(raw); err == nil {
		host = parsedHost
	} else if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		host = raw[1 : len(raw)-1]
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// hookURL 构造可在手机上直接打开的绝对地址；Host 无效时退回相对路径。
// 设备 ID（SHA-1）写进路径（/hooks/backup/<device_id>），这样一条链接就固定对应一台手机且不暴露原始 UDID。
func (app *application) hookURL(r *http.Request, token, deviceID, path string) string {
	if deviceID != "" {
		path += "/" + url.PathEscape(deviceID)
	}
	result := path
	if validHookHost(r.Host) {
		scheme := "http"
		if requestIsSecure(r) {
			scheme = "https"
		}
		result = scheme + "://" + r.Host + path
	}
	if token != "" {
		result += "?token=" + token
	}
	return result
}

// hookDeviceLinks 为每台已知设备生成一条绑定链接，供设置页展示与扫码。
func (app *application) hookDeviceLinks(r *http.Request, token string) []map[string]any {
	refs := app.hookDeviceRefs()
	links := make([]map[string]any, 0, len(refs))
	for _, ref := range refs {
		links = append(links, map[string]any{
			"device_id":  ref.DeviceID,
			"name":       ref.Name,
			"online":     ref.Online,
			"url":        app.hookURL(r, token, ref.DeviceID, "/hooks/backup"),
			"status_url": app.hookURL(r, token, ref.DeviceID, "/hooks/status"),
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
		app.hookMu.Lock()
		creds, err := app.hookCredentials()
		app.hookMu.Unlock()
		if err != nil {
			log.Printf("event=hook.credentials_failed route=/api/hook error=%v", err)
			writeError(w, http.StatusInternalServerError, i18n.HookUnavailable)
			return
		}
		app.writeHookConfigPayload(w, r, creds, "")
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, 1024)
		var request hookActionRequest
		if err := decodeRequestJSON(r, &request); err != nil {
			writeError(w, http.StatusBadRequest, i18n.InvalidJSON)
			return
		}
		action := strings.TrimSpace(request.Action)
		creds, code, status, err := app.applyHookAction(action)
		if err != nil {
			log.Printf("event=hook.action_failed action=%q error=%v", action, err)
			writeError(w, status, code)
			return
		}
		app.writeHookConfigPayload(w, r, creds, code)
	default:
		w.Header().Set("Allow", "GET, POST")
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
	}
}

func (app *application) applyHookAction(action string) (creds *hookCredentials, code string, status int, err error) {
	if !app.hookAvailable() {
		return nil, i18n.HookUnavailable, http.StatusServiceUnavailable, errors.New("secret store is unavailable")
	}
	app.hookMu.Lock()
	defer app.hookMu.Unlock()
	switch action {
	case "enable":
		c, created, err := app.enableHookTokenLocked()
		if err != nil {
			return nil, i18n.OperationFailed, http.StatusInternalServerError, err
		}
		if created {
			log.Printf("event=hook.enabled")
		}
		return c, i18n.HookEnabled, http.StatusOK, nil
	case "rotate":
		existing, err := app.hookCredentials()
		rotated := 0
		if err != nil {
			// 旧凭据损坏时允许直接重新签发覆盖，避免管理员无法自恢复。
			log.Printf("event=hook.credentials_overwritten error=%v", err)
		} else if existing != nil {
			rotated = existing.RotatedCount + 1
		}
		c, _, err := app.rotateHookTokenLocked(rotated)
		if err != nil {
			return nil, i18n.OperationFailed, http.StatusInternalServerError, err
		}
		log.Printf("event=hook.rotated rotated_count=%d", c.RotatedCount)
		return c, i18n.HookRotated, http.StatusOK, nil
	case "disable":
		if err := app.disableHookTokenLocked(); err != nil {
			return nil, i18n.OperationFailed, http.StatusInternalServerError, err
		}
		log.Printf("event=hook.disabled")
		return nil, i18n.HookDisabled, http.StatusOK, nil
	default:
		return nil, i18n.InvalidJSON, http.StatusBadRequest, errors.New("unknown action")
	}
}

func (app *application) writeHookConfigPayload(w http.ResponseWriter, r *http.Request, creds *hookCredentials, code string) {
	w.Header().Set("Cache-Control", "no-store")
	payload := map[string]any{
		"ok":        true,
		"available": app.hookAvailable(),
		"enabled":   creds != nil,
		"devices":   app.hookDeviceRefs(),
	}
	if code != "" {
		msg := apiMessage(w, code, nil, false)
		for k, v := range msg {
			payload[k] = v
		}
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
