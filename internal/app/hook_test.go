package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"iosbackup/internal/i18n"
)

// newHookTestApp 构造一个带可用密钥库的实例，并声称设备 CONTROL 在线且已充电。
func newHookTestApp(t *testing.T) *application {
	t.Helper()
	app := newBackupControlTestApp(t)
	store, err := newAESSecretStore(testKey32(), tempSecretsPath(t))
	if err != nil {
		t.Fatal(err)
	}
	app.secretStore = store
	app.authManager = testAuthManager("hook-test")
	return app
}

func hookRequest(handler http.Handler, method, target string) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(method, target, nil))
	return rr
}

func hookPayload(t *testing.T, rr *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("解析响应失败: %v (%s)", err, rr.Body.String())
	}
	return payload
}

// waitForBackupIdle 等待设备退出占用态且任务完全结束，避免收尾写盘与 t.TempDir 清理竞争。
func waitForBackupIdle(t *testing.T, app *application, udid string) {
	t.Helper()
	for i := 0; i < 1000; i++ {
		app.mu.RLock()
		busy := app.backupInProgress[udid]
		job := app.backupJobs[udid]
		finished := job == nil || job.finished
		app.mu.RUnlock()
		if !busy && finished {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("设备 %s 的备份任务未在预期时间内结束", udid)
}

func TestHookBackupIsUnavailableUntilATokenExists(t *testing.T) {
	app := newHookTestApp(t)
	handler := app.setupRoutes()

	rr := hookRequest(handler, http.MethodPost, "/hooks/backup")
	if rr.Code != http.StatusNotFound {
		t.Fatalf("未配置令牌时应 404，得到 %d: %s", rr.Code, rr.Body.String())
	}
	payload := hookPayload(t, rr)
	if payload["message_code"] != "api.hook_not_configured" || payload["ok"] != false {
		t.Fatalf("unexpected 404 payload: %+v", payload)
	}

	// format=text 在未配置时也应返回纯文本。
	rr = hookRequest(handler, http.MethodPost, "/hooks/backup?format=text")
	if rr.Code != http.StatusNotFound || !strings.HasPrefix(rr.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("未配置 format=text 异常: %d %q", rr.Code, rr.Header().Get("Content-Type"))
	}

	// 没有可用密钥库时同样保持关闭，且不能悄悄降级成明文保存。
	app.secretStore = nil
	if _, _, err := app.enableHookToken(); err == nil {
		t.Fatal("密钥库不可用时不应生成令牌")
	}
	if rr := hookRequest(handler, http.MethodPost, "/hooks/backup"); rr.Code != http.StatusNotFound {
		t.Fatalf("不可用时应保持 404，得到 %d", rr.Code)
	}
}

func TestHookBackupRequiresTheToken(t *testing.T) {
	app := newHookTestApp(t)
	creds, _, err := app.rotateHookToken(0)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.setupRoutes()

	rr := hookRequest(handler, http.MethodPost, "/hooks/backup")
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("缺少令牌应 401，得到 %d", rr.Code)
	}
	if got := rr.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Fatalf("缺少令牌响应应声明 UTF-8 JSON，得到 Content-Type=%q", got)
	}
	if code := hookPayload(t, rr)["message_code"]; code != "api.hook_token_required" {
		t.Fatalf("缺少令牌的 message_code = %v", code)
	}

	rr = hookRequest(handler, http.MethodPost, "/hooks/backup?token="+strings.Repeat("a", len(creds.Token)))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("错误令牌应 401，得到 %d", rr.Code)
	}
	if code := hookPayload(t, rr)["message_code"]; code != "api.hook_token_invalid" {
		t.Fatalf("错误令牌的 message_code = %v", code)
	}

	// 登录会话本身不能替代令牌：快捷指令入口只认令牌。
	req := httptest.NewRequest(http.MethodPost, "/hooks/backup", nil)
	req.SetBasicAuth("iosbackup", "hook-test")
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("会话凭据不应授权触发接口，得到 %d", rr.Code)
	}
}

func TestHookBackupGETShowsConfirmPageForBrowserAndRejectsNonHTML(t *testing.T) {
	app := newHookTestApp(t)
	creds, _, err := app.rotateHookToken(0)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.setupRoutes()
	controlID := hookDeviceID("CONTROL")

	// 非浏览器客户端（例如快捷指令误选 GET 或 curl）必须返回 405，绝不触发备份。
	rr := hookRequest(handler, http.MethodGet, "/hooks/backup/"+controlID+"?token="+creds.Token)
	if rr.Code != http.StatusMethodNotAllowed || rr.Header().Get("Allow") != "POST" {
		t.Fatalf("非浏览器 GET 应 405 且 Allow=POST，得到 %d Allow=%q", rr.Code, rr.Header().Get("Allow"))
	}
	if got := rr.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Fatalf("405 JSON 响应应带 charset=utf-8，得到 %q", got)
	}
	if payload := hookPayload(t, rr); payload["message_code"] != i18n.HookPostRequired {
		t.Fatalf("message_code = %v", payload["message_code"])
	}
	if app.backupInProgress["CONTROL"] {
		t.Fatal("GET 请求绝不应启动备份")
	}

	// 浏览器（例如 iPhone 相机扫码打开 Safari）得到二次确认页面，且不启动备份、不暴露原始 UDID、不擦除地址栏 token。
	req := httptest.NewRequest(http.MethodGet, "/hooks/backup/"+controlID+"?token="+creds.Token, nil)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	req.Header.Set("Accept-Language", "zh-CN")
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("浏览器 GET 应返回确认页 200，得到 %d: %s", rr.Code, rr.Body.String())
	}
	if rr.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(rr.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("确认页响应头异常: %v", rr.Header())
	}
	body := rr.Body.String()
	if !strings.Contains(body, "确认开始备份") || !strings.Contains(body, `data-path="/hooks/backup/`+controlID+`"`) || !strings.Contains(body, controlID) {
		t.Fatalf("确认页内容缺少预期按钮或 SHA-1 路径: %s", body)
	}
	if strings.Contains(body, "CONTROL") {
		t.Fatal("确认页不应暴露设备原始 UDID")
	}
	if strings.Contains(body, "replaceState") {
		t.Fatal("确认页不应通过 history.replaceState 擦除查询串里的 token，否则刷新会 401")
	}
	app.mu.RLock()
	started := app.backupInProgress["CONTROL"] || app.backupJobs["CONTROL"] != nil
	app.mu.RUnlock()
	if started {
		t.Fatal("打开确认页绝不能自动开始备份")
	}
}

func TestHookBackupStartsAJobWithAnyTokenCarrierAndProtectsStatusURL(t *testing.T) {
	for name, tc := range map[string]struct {
		decorate       func(*http.Request, string) *http.Request
		expectTokenURL bool
	}{
		"query": {
			decorate: func(r *http.Request, token string) *http.Request {
				r.URL.RawQuery = "token=" + token
				return r
			},
			expectTokenURL: true,
		},
		"bearer": {
			decorate: func(r *http.Request, token string) *http.Request {
				r.Header.Set("Authorization", "Bearer "+token)
				return r
			},
			expectTokenURL: false,
		},
		"hook-header": {
			decorate: func(r *http.Request, token string) *http.Request {
				r.Header.Set(hookTokenHeader, token)
				return r
			},
			expectTokenURL: false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			app := newHookTestApp(t)
			creds, _, err := app.rotateHookToken(0)
			if err != nil {
				t.Fatal(err)
			}
			handler := app.setupRoutes()
			req := tc.decorate(httptest.NewRequest(http.MethodPost, "/hooks/backup", nil), creds.Token)
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			if rr.Code != http.StatusAccepted {
				t.Fatalf("有效令牌应 202，得到 %d: %s", rr.Code, rr.Body.String())
			}
			payload := hookPayload(t, rr)
			jobID, ok := payload["backup_job_id"].(string)
			if payload["state"] != "started" || !ok || jobID == "" {
				t.Fatalf("响应缺少有效任务标识: %+v", payload)
			}
			if payload["source"] != "shortcut" {
				t.Fatalf("source = %v，期望 shortcut", payload["source"])
			}
			device, ok := payload["device"].(map[string]any)
			if !ok || device["device_id"] != hookDeviceID("CONTROL") || device["connection"] != "usb" {
				t.Fatalf("响应应指明 SHA-1 设备 ID 与统一连接码: %+v", payload["device"])
			}
			if _, leaked := device["udid"]; leaked {
				t.Fatalf("响应不应泄露原始 udid: %+v", device)
			}
			statusURL, _ := payload["status_url"].(string)
			if !strings.Contains(statusURL, "/hooks/status/"+hookDeviceID("CONTROL")) {
				t.Fatalf("status_url 应使用 SHA-1 设备 ID: %q", statusURL)
			}
			hasToken := strings.Contains(statusURL, "?token=")
			if hasToken != tc.expectTokenURL {
				t.Fatalf("status_url=%q hasToken=%v, want %v", statusURL, hasToken, tc.expectTokenURL)
			}
			waitForBackupIdle(t, app, "CONTROL")
		})
	}
}

func TestHookBackupPreservesAutoBackupHoldAndRecordsShortcutSource(t *testing.T) {
	app := newHookTestApp(t)
	jobDir := t.TempDir()
	app.backupJobRecords = openJobTestStore(t, jobDir, defaultBackupJobLimits())
	app.configs["CONTROL"].AutoBackupEnabled = true
	app.configs["CONTROL"].AutoBackupHold = true
	app.configs["CONTROL"].AutoBackupHoldVersion = "hold-1"
	app.backupHolds = map[string]backupHold{
		"CONTROL": {Held: true, Version: "hold-1", Persistence: "saved"},
	}
	creds, _, err := app.rotateHookToken(0)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.setupRoutes()

	rr := hookRequest(handler, http.MethodPost, "/hooks/backup/"+hookDeviceID("CONTROL")+"?token="+creds.Token)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("暂停自动计划时快捷指令仍应允许单次备份，得到 %d: %s", rr.Code, rr.Body.String())
	}
	jobID, _ := hookPayload(t, rr)["backup_job_id"].(string)
	waitForBackupIdle(t, app, "CONTROL")

	// 快捷指令绝不能解除管理员设置的自动备份暂缓。
	app.mu.RLock()
	held := app.backupHoldUnsafe("CONTROL").Held
	cfgHeld := app.configs["CONTROL"].AutoBackupHold
	app.mu.RUnlock()
	if !held || !cfgHeld {
		t.Fatalf("快捷指令触发后自动备份暂缓被意外解除: held=%v cfgHeld=%v", held, cfgHeld)
	}

	// 任务记录必须标记为 shortcut 来源，且重启重新加载后保持可读。
	summary, _, ok := app.backupJobRecords.events(jobID, 0, 10)
	if !ok {
		t.Fatalf("未找到任务记录 %s", jobID)
	}
	if summary.Source != "shortcut" {
		t.Fatalf("任务来源 = %q，期望 shortcut", summary.Source)
	}
	if !validBackupJobSummary(summary) {
		t.Fatalf("shortcut 来源的任务摘要未通过 validBackupJobSummary: %+v", summary)
	}
	if err := app.backupJobRecords.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	reloaded := openJobTestStore(t, jobDir, defaultBackupJobLimits())
	persisted, _, ok := reloaded.events(jobID, 0, 10)
	if !ok || persisted.Source != "shortcut" {
		t.Fatalf("重启后 shortcut 任务记录应保持完整: ok=%v summary=%+v", ok, persisted)
	}
}

func TestHookBackupDeviceSelectionIsExplicitAndRejectsDuplicateNames(t *testing.T) {
	app := newHookTestApp(t)
	app.devices["CONTROL"].Name = "iPhone"
	app.devices["SECOND"] = &device{UDID: "SECOND", Name: "Second phone", IsOnline: true, IsCharging: true, BatteryLevel: 88, Connection: connectionTypeDesc(connectTypeNetwork)}
	app.configs["SECOND"] = &backupConfig{UDID: "SECOND", OnlyWhenCharging: false, MinBatteryLevel: 20}
	creds, _, err := app.rotateHookToken(0)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.setupRoutes()

	// 两台在线：不带 device 必须拒绝，并给出候选。
	rr := hookRequest(handler, http.MethodPost, "/hooks/backup?token="+creds.Token)
	if rr.Code != http.StatusConflict {
		t.Fatalf("多台在线时应 409，得到 %d: %s", rr.Code, rr.Body.String())
	}
	payload := hookPayload(t, rr)
	if payload["message_code"] != i18n.HookDeviceAmbiguous {
		t.Fatalf("message_code = %v", payload["message_code"])
	}
	devices, ok := payload["devices"].([]any)
	if !ok || len(devices) != 2 {
		t.Fatalf("应返回两台候选设备: %+v", payload["devices"])
	}

	// 同名设备（一离线一在线）：触发与状态查询都必须返回 409 歧义，不得静默挑第一台。
	app.devices["SECOND"].Name = "iPhone"
	app.devices["CONTROL"].IsOnline = false
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/hooks/backup/iPhone?token=" + creds.Token},
		{http.MethodGet, "/hooks/status/iPhone?token=" + creds.Token},
	} {
		rr = hookRequest(handler, tc.method, tc.path)
		if rr.Code != http.StatusConflict {
			t.Fatalf("%s %s 重名应 409，得到 %d: %s", tc.method, tc.path, rr.Code, rr.Body.String())
		}
		p := hookPayload(t, rr)
		if p["message_code"] != i18n.HookDeviceQueryAmbiguous {
			t.Fatalf("%s message_code = %v，期望 %s", tc.path, p["message_code"], i18n.HookDeviceQueryAmbiguous)
		}
		if cands, ok := p["devices"].([]any); !ok || len(cands) != 2 {
			t.Fatalf("%s 应返回 2 台同名候选: %+v", tc.path, p["devices"])
		}
	}

	// 用唯一名称指定可以正常触发。
	app.devices["SECOND"].Name = "Second phone"
	rr = hookRequest(handler, http.MethodPost, "/hooks/backup?token="+creds.Token+"&device=Second+phone")
	if rr.Code != http.StatusAccepted {
		t.Fatalf("按名称指定设备应 202，得到 %d: %s", rr.Code, rr.Body.String())
	}
	waitForBackupIdle(t, app, "SECOND")

	// 不存在的设备名明确报错。
	rr = hookRequest(handler, http.MethodPost, "/hooks/backup?token="+creds.Token+"&device=ghost")
	if rr.Code != http.StatusConflict || hookPayload(t, rr)["message_code"] != i18n.HookDeviceMissing {
		t.Fatalf("未知设备响应异常: %d %s", rr.Code, rr.Body.String())
	}
}

func TestHookBackupGatesAndModes(t *testing.T) {
	app := newHookTestApp(t)
	creds, _, err := app.rotateHookToken(0)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.setupRoutes()
	controlID := hookDeviceID("CONTROL")

	// 非法 mode -> 400
	rr := hookRequest(handler, http.MethodPost, "/hooks/backup/"+controlID+"?token="+creds.Token+"&mode=bogus")
	if rr.Code != http.StatusBadRequest || hookPayload(t, rr)["message_code"] != i18n.InvalidBackupMode {
		t.Fatalf("非法 mode 应 400，得到 %d: %s", rr.Code, rr.Body.String())
	}

	// 正在执行调度检查 -> 409 busy
	app.checkInProgress["CONTROL"] = true
	rr = hookRequest(handler, http.MethodPost, "/hooks/backup/"+controlID+"?token="+creds.Token)
	if rr.Code != http.StatusConflict || hookPayload(t, rr)["error_code"] != "busy" {
		t.Fatalf("调度检查期间应 409 busy，得到 %d: %s", rr.Code, rr.Body.String())
	}
	delete(app.checkInProgress, "CONTROL")

	// 未充电 -> 409 not_charging
	app.configs["CONTROL"].OnlyWhenCharging = true
	app.devices["CONTROL"].IsCharging = false
	rr = hookRequest(handler, http.MethodPost, "/hooks/backup/"+controlID+"?token="+creds.Token)
	if rr.Code != http.StatusConflict || hookPayload(t, rr)["error_code"] != "not_charging" {
		t.Fatalf("未充电应 409 not_charging，得到 %d: %s", rr.Code, rr.Body.String())
	}
	app.devices["CONTROL"].IsCharging = true

	// 低电量 -> 409 low_battery
	app.configs["CONTROL"].MinBatteryLevel = 50
	app.devices["CONTROL"].BatteryLevel = 30
	rr = hookRequest(handler, http.MethodPost, "/hooks/backup/"+controlID+"?token="+creds.Token)
	if rr.Code != http.StatusConflict || hookPayload(t, rr)["error_code"] != "low_battery" {
		t.Fatalf("低电量应 409 low_battery，得到 %d: %s", rr.Code, rr.Body.String())
	}
	app.devices["CONTROL"].BatteryLevel = 90

	// 离线 -> 409
	app.devices["CONTROL"].IsOnline = false
	rr = hookRequest(handler, http.MethodPost, "/hooks/backup?token="+creds.Token)
	if rr.Code != http.StatusConflict || hookPayload(t, rr)["message_code"] != i18n.HookDeviceOffline {
		t.Fatalf("无在线设备应报 hook_device_offline，得到 %d: %s", rr.Code, rr.Body.String())
	}
	rr = hookRequest(handler, http.MethodPost, "/hooks/backup/"+controlID+"?token="+creds.Token)
	if rr.Code != http.StatusConflict || hookPayload(t, rr)["error_code"] != "offline" {
		t.Fatalf("显式指定离线设备应报 offline，得到 %d: %s", rr.Code, rr.Body.String())
	}
	app.devices["CONTROL"].IsOnline = true

	// mode=full 正常触发
	rr = hookRequest(handler, http.MethodPost, "/hooks/backup/"+controlID+"?token="+creds.Token+"&mode=full")
	if rr.Code != http.StatusAccepted || hookPayload(t, rr)["requested_mode"] != "full" {
		t.Fatalf("mode=full 应 202，得到 %d: %s", rr.Code, rr.Body.String())
	}
	waitForBackupIdle(t, app, "CONTROL")
}

func TestHookRateLimitProtectsValidTokensAndBoundsMemory(t *testing.T) {
	app := newHookTestApp(t)
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	app.hookGuard.now = func() time.Time { return now }
	creds, _, err := app.rotateHookToken(0)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.setupRoutes()

	// 同源（如反代 IP）连续 10 次失败后，第 11 次无效请求返回 429 + Retry-After。
	for i := 0; i < hookFailLimit; i++ {
		req := httptest.NewRequest(http.MethodPost, "/hooks/backup?token=wrong", nil)
		req.RemoteAddr = "192.0.2.10:12345"
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("第 %d 次失败应 401，得到 %d", i+1, rr.Code)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/hooks/backup?token=wrong&format=text", nil)
	req.RemoteAddr = "192.0.2.10:12346"
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusTooManyRequests || rr.Header().Get("Retry-After") == "" {
		t.Fatalf("超限应返回 429 且带 Retry-After，得到 %d Retry-After=%q", rr.Code, rr.Header().Get("Retry-After"))
	}
	if !strings.HasPrefix(rr.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("429 应遵守 format=text，得到 %q", rr.Header().Get("Content-Type"))
	}

	// 同源携带有效令牌仍必须通过（反代下无效请求不能锁死合法快捷指令）。
	validReq := httptest.NewRequest(http.MethodGet, "/hooks/status/"+hookDeviceID("CONTROL")+"?token="+creds.Token, nil)
	validReq.RemoteAddr = "192.0.2.10:12347"
	validRR := httptest.NewRecorder()
	handler.ServeHTTP(validRR, validReq)
	if validRR.Code != http.StatusOK {
		t.Fatalf("同源有效令牌不应被他人无效请求锁死，得到 %d: %s", validRR.Code, validRR.Body.String())
	}

	// 窗口过期后恢复计数。
	now = now.Add(hookFailWindow + time.Second)
	req = httptest.NewRequest(http.MethodPost, "/hooks/backup?token=wrong", nil)
	req.RemoteAddr = "192.0.2.10:12348"
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("窗口过期后应回到 401，得到 %d", rr.Code)
	}

	// 验证大量不同源 IP 不会让 hookGuard.failures 超过上限。
	guard := newHookGuard()
	for i := 0; i < hookGuardMaxEntries+200; i++ {
		guard.fail("10.0."+strconv.Itoa(i/256)+"."+strconv.Itoa(i%256), now.Add(time.Duration(i)*time.Millisecond))
	}
	if len(guard.failures) > hookGuardMaxEntries {
		t.Fatalf("hookGuard 条目数=%d，超过上限 %d", len(guard.failures), hookGuardMaxEntries)
	}
}

func TestHookBackupSupportsPlainTextResponses(t *testing.T) {
	app := newHookTestApp(t)
	creds, _, err := app.rotateHookToken(0)
	if err != nil {
		t.Fatal(err)
	}
	rr := hookRequest(app.setupRoutes(), http.MethodPost, "/hooks/backup?token="+creds.Token+"&format=text")
	if rr.Code != http.StatusAccepted {
		t.Fatalf("应 202，得到 %d: %s", rr.Code, rr.Body.String())
	}
	if contentType := rr.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "text/plain") {
		t.Fatalf("format=text 应返回纯文本，得到 %q", contentType)
	}
	if strings.TrimSpace(rr.Body.String()) == "" {
		t.Fatal("纯文本响应不应为空")
	}
	waitForBackupIdle(t, app, "CONTROL")
}

func TestHookStatusReportsDevicesPrefixIsolationAndSafeErrors(t *testing.T) {
	app := newHookTestApp(t)
	app.devices["SECOND-9999"] = &device{UDID: "SECOND-9999", Name: "Work iPhone", IsOnline: true, Connection: connectionTypeDesc(connectTypeNetwork)}
	// 模拟 CONTROL 正在做非备份互斥操作（如解包）：backupInProgress=true 但没有活跃 backupJob。
	app.backupInProgress["CONTROL"] = true
	app.deviceOperationStates["CONTROL"] = deviceOperationState{
		BackupState:           backupStateFailed,
		BackupErrorCode:       "storage_unavailable",
		LastBackupError:       "open /secret/host/path/Manifest.db: permission denied",
		LastBackupMessageCode: i18n.StorageUnavailable,
	}
	// 模拟 SECOND-9999 正在运行真实备份任务。
	app.backupInProgress["SECOND-9999"] = true
	app.backupJobs = map[string]*backupJob{"SECOND-9999": {id: "bkp-000000000001", udid: "SECOND-9999"}}
	pct := 42.5
	app.backupProgress["SECOND-9999"] = backupProgress{State: backupProgressRunning, Phase: "receiving", OverallPercent: &pct}

	creds, _, err := app.rotateHookToken(0)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.setupRoutes()
	controlID := hookDeviceID("CONTROL")
	secondID := hookDeviceID("SECOND-9999")

	// 1. 全量状态 + format=text 不得只输出 "OK"。
	rr := hookRequest(handler, http.MethodGet, "/hooks/status?token="+creds.Token+"&format=text")
	if rr.Code != http.StatusOK || !strings.HasPrefix(rr.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("全量状态 format=text 异常: %d %q", rr.Code, rr.Header().Get("Content-Type"))
	}
	if text := strings.TrimSpace(rr.Body.String()); text == "" || text == "OK" {
		t.Fatalf("全量状态 format=text 不应退回 OK，得到 %q", text)
	}

	// 2. 支持 4 位以上 SHA-1 设备 ID 前缀查询，且 format=text 包含进度百分比。
	rr = hookRequest(handler, http.MethodGet, "/hooks/status/"+secondID[:8]+"?token="+creds.Token+"&format=text")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "42.5%") {
		t.Fatalf("SHA-1 前缀查询 format=text 应含百分比，得到 %d: %q", rr.Code, rr.Body.String())
	}

	// 3. 单设备查询 CONTROL（使用 SHA-1）：不受 SECOND-9999 正在备份影响，不把非备份占用报成 backing_up=true，且不泄露原始 UDID 或宿主机路径。
	rr = hookRequest(handler, http.MethodGet, "/hooks/status/"+controlID+"?token="+creds.Token)
	if rr.Code != http.StatusOK {
		t.Fatalf("指定设备应 200，得到 %d: %s", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Fatalf("状态 JSON 响应应带 charset=utf-8，得到 %q", got)
	}
	payload := hookPayload(t, rr)
	if payload["backup_in_progress"] != float64(0) {
		t.Fatalf("空闲设备 CONTROL 的 backup_in_progress 应为 0，得到 %v", payload["backup_in_progress"])
	}
	dev := payload["device"].(map[string]any)
	if dev["device_id"] != controlID {
		t.Fatalf("device_id = %v，期望 %s", dev["device_id"], controlID)
	}
	if _, leaked := dev["udid"]; leaked {
		t.Fatalf("状态接口不应暴露原始 udid: %+v", dev)
	}
	if dev["backing_up"] != false {
		t.Fatalf("非备份占用不应报告 backing_up=true: %+v", dev)
	}
	if _, leaked := dev["last_backup_error"]; leaked {
		t.Fatalf("不应向令牌端暴露原始诊断 last_backup_error: %+v", dev)
	}
	if dev["last_backup_message_code"] != i18n.StorageUnavailable || dev["last_backup_message"] == "" {
		t.Fatalf("应返回结构化与本地化错误字段: %+v", dev)
	}

	// 4. 原始 UDID 不能匹配设备（除非恰好与名称一致），确保对外只暴露 SHA-1。
	rr = hookRequest(handler, http.MethodGet, "/hooks/status/CONTROL?token="+creds.Token)
	if rr.Code != http.StatusConflict || hookPayload(t, rr)["message_code"] != i18n.HookDeviceMissing {
		t.Fatalf("原始 UDID 不应作为快捷指令设备 ID 命中，得到 %d: %s", rr.Code, rr.Body.String())
	}

	if rr := hookRequest(handler, http.MethodPost, "/hooks/status?token="+creds.Token); rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("状态接口只接受 GET，得到 %d", rr.Code)
	}
}

func TestHookConfigLifecycleConcurrencyAndCorruptRecovery(t *testing.T) {
	app := newHookTestApp(t)
	handler := app.setupRoutes()

	if rr := hookRequest(handler, http.MethodGet, "/api/hook"); rr.Code != http.StatusUnauthorized {
		t.Fatalf("未登录应 401，得到 %d", rr.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/hook", strings.NewReader(`{"action":"enable"}`))
	req.SetBasicAuth("iosbackup", "hook-test")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("缺少 CSRF 应 403，得到 %d", rr.Code)
	}

	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/hook", strings.NewReader(body))
		req.SetBasicAuth("iosbackup", "hook-test")
		req.Header.Set(csrfHeader, app.csrfManager.Token())
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}

	// 并发 enable 必须严格幂等，全部调用方拿到完全一致的令牌。
	const workers = 6
	urls := make([]string, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			res := post(`{"action":"enable"}`)
			if res.Code == http.StatusOK {
				u, _ := hookPayload(t, res)["url"].(string)
				urls[idx] = u
			}
		}(i)
	}
	wg.Wait()
	if urls[0] == "" || !strings.Contains(urls[0], "/hooks/backup?token=") {
		t.Fatalf("首次并发 enable 失败: %v", urls)
	}
	for i := 1; i < workers; i++ {
		if urls[i] != urls[0] {
			t.Fatalf("并发 enable 返回了不同链接: %q vs %q", urls[0], urls[i])
		}
	}

	// 并发 rotate 必须保持计数单调递增，最终 rotated_count == 3。
	wg.Add(3)
	for i := 0; i < 3; i++ {
		go func() {
			defer wg.Done()
			res := post(`{"action":"rotate"}`)
			if res.Code != http.StatusOK {
				t.Errorf("并发 rotate 失败: %d %s", res.Code, res.Body.String())
			}
		}()
	}
	wg.Wait()
	creds, err := app.hookCredentials()
	if err != nil || creds == nil || creds.RotatedCount != 3 {
		t.Fatalf("并发 rotate 计数异常: creds=%+v err=%v", creds, err)
	}

	// 模拟凭据损坏：rotate 必须能覆盖自恢复而非死锁 500。
	if err := app.secretStore.SetSecret(hookSecretKey, "not-valid-json"); err != nil {
		t.Fatal(err)
	}
	recovered := post(`{"action":"rotate"}`)
	if recovered.Code != http.StatusOK || hookPayload(t, recovered)["enabled"] != true {
		t.Fatalf("凭据损坏时 rotate 应能覆盖恢复，得到 %d: %s", recovered.Code, recovered.Body.String())
	}

	disabled := post(`{"action":"disable"}`)
	if disabled.Code != http.StatusOK || hookPayload(t, disabled)["enabled"] != false {
		t.Fatalf("停用失败: %d %s", disabled.Code, disabled.Body.String())
	}
	if rr := hookRequest(handler, http.MethodPost, "/hooks/backup"); rr.Code != http.StatusNotFound {
		t.Fatalf("停用后触发入口应 404，得到 %d", rr.Code)
	}
}

func TestHookRejectsUnknownActionAndMethod(t *testing.T) {
	app := newHookTestApp(t)
	handler := app.setupRoutes()

	req := httptest.NewRequest(http.MethodPost, "/api/hook", strings.NewReader(`{"action":"launch"}`))
	req.SetBasicAuth("iosbackup", "hook-test")
	req.Header.Set(csrfHeader, app.csrfManager.Token())
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("未知动作应 400，得到 %d: %s", rr.Code, rr.Body.String())
	}

	if rr := hookRequest(handler, http.MethodPost, "/hooks/backup?token=whatever"); rr.Code != http.StatusNotFound {
		t.Fatalf("未配置令牌时先报未配置，得到 %d", rr.Code)
	}
}

func TestHookBackupAndStatusAcceptDeviceInPathAndSurviveEscaping(t *testing.T) {
	app := newHookTestApp(t)
	app.devices["CONTROL"].Name = "主用 iPhone/S"
	app.devices["SECOND"] = &device{UDID: "SECOND", Name: "Second phone", IsOnline: true, IsCharging: true, BatteryLevel: 88, Connection: connectionTypeDesc(connectTypeUSB)}
	app.configs["SECOND"] = &backupConfig{UDID: "SECOND", OnlyWhenCharging: false, MinBatteryLevel: 20}
	creds, _, err := app.rotateHookToken(0)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.setupRoutes()
	controlID := hookDeviceID("CONTROL")
	secondID := hookDeviceID("SECOND")

	// 路径写死 CONTROL 的 SHA-1，查询串又指向 SECOND：必须只认路径。
	rr := hookRequest(handler, http.MethodPost, "/hooks/backup/"+controlID+"?token="+creds.Token+"&device="+secondID)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("应 202，得到 %d: %s", rr.Code, rr.Body.String())
	}
	payload := hookPayload(t, rr)
	if device, _ := payload["device"].(map[string]any); device["device_id"] != controlID {
		t.Fatalf("应以路径为准，实际 = %+v", device)
	}
	statusURL, _ := payload["status_url"].(string)
	if !strings.Contains(statusURL, "/hooks/status/"+controlID+"?token=") {
		t.Fatalf("status_url 应已绑定 SHA-1 设备 ID: %q", statusURL)
	}
	waitForBackupIdle(t, app, "CONTROL")

	// 状态查询同样支持路径形式（含大写 SHA-1 大小写无关匹配）。
	rr = hookRequest(handler, http.MethodGet, "/hooks/status/"+strings.ToUpper(controlID)+"?token="+creds.Token)
	if rr.Code != http.StatusOK || hookPayload(t, rr)["device"].(map[string]any)["device_id"] != controlID {
		t.Fatalf("路径状态查询异常: %d %s", rr.Code, rr.Body.String())
	}

	// 设备名里的空格和斜杠要能原样还原。
	for _, tc := range []struct {
		target string
		udid   string
	}{
		{"/hooks/backup/" + url.PathEscape("主用 iPhone/S") + "?token=" + creds.Token, "CONTROL"},
		{"/hooks/backup/Second%20phone?token=" + creds.Token + "&format=text", "SECOND"},
	} {
		if rr := hookRequest(handler, http.MethodPost, tc.target); rr.Code != http.StatusAccepted {
			t.Fatalf("%s 应 202，得到 %d: %s", tc.target, rr.Code, rr.Body.String())
		}
		waitForBackupIdle(t, app, tc.udid)
	}
}

func TestHookPathDeviceStillRequiresTokenAndMustExist(t *testing.T) {
	app := newHookTestApp(t)
	creds, _, err := app.rotateHookToken(0)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.setupRoutes()
	controlID := hookDeviceID("CONTROL")

	if rr := hookRequest(handler, http.MethodPost, "/hooks/backup/"+controlID); rr.Code != http.StatusUnauthorized {
		t.Fatalf("缺少令牌应 401，得到 %d", rr.Code)
	}
	if rr := hookRequest(handler, http.MethodPost, "/hooks/backup/"+controlID+"?token=deadbeef"); rr.Code != http.StatusUnauthorized {
		t.Fatalf("错误令牌应 401，得到 %d", rr.Code)
	}

	rr := hookRequest(handler, http.MethodPost, "/hooks/backup/ghost?token="+creds.Token)
	if rr.Code != http.StatusConflict || hookPayload(t, rr)["message_code"] != i18n.HookDeviceMissing {
		t.Fatalf("未知设备应 409 hook_device_missing，得到 %d: %s", rr.Code, rr.Body.String())
	}
}

func TestHookConfigExposesPerDeviceLinks(t *testing.T) {
	app := newHookTestApp(t)
	if _, _, err := app.rotateHookToken(0); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/hook", nil)
	req.SetBasicAuth("iosbackup", "hook-test")
	rr := httptest.NewRecorder()
	app.setupRoutes().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("状态接口 = %d: %s", rr.Code, rr.Body.String())
	}
	controlID := hookDeviceID("CONTROL")
	payload := hookPayload(t, rr)
	links, ok := payload["links"].([]any)
	if !ok || len(links) != 1 {
		t.Fatalf("应为每台设备给出一条链接: %+v", payload["links"])
	}
	link, _ := links[0].(map[string]any)
	if link["device_id"] != controlID || !strings.Contains(link["url"].(string), "/hooks/backup/"+controlID+"?token=") {
		t.Fatalf("设备链接应使用 SHA-1 device_id: %+v", link)
	}
	if _, leaked := link["udid"]; leaked {
		t.Fatalf("设备链接不应泄露原始 udid: %+v", link)
	}
	if strings.Contains(rr.Body.String(), "CONTROL") {
		t.Fatalf("/api/hook 响应不应暴露原始 UDID: %s", rr.Body.String())
	}
}

func TestHookStatusFailedSummaryAndRemovedDeviceFiltered(t *testing.T) {
	app := newHookTestApp(t)
	now := time.Now()
	app.mu.Lock()
	app.devices["REMOVED-1"] = &device{UDID: "REMOVED-1", Name: "Old Phone", IsOnline: true, Connection: connectTypeNetwork}
	app.configs["REMOVED-1"] = &backupConfig{UDID: "REMOVED-1", Name: "Old Phone", RemovedAt: &now}
	app.deviceOperationStates["CONTROL"] = deviceOperationState{
		BackupState:           backupStateFailed,
		BackupErrorCode:       "storage_unavailable",
		LastBackupMessageCode: i18n.StorageUnavailable,
	}
	app.mu.Unlock()

	for _, ref := range app.hookDeviceRefs() {
		if ref.UDID == "REMOVED-1" {
			t.Fatalf("hookDeviceRefs 不应包含已移除设备: %+v", ref)
		}
	}

	creds, _, err := app.rotateHookToken(0)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.setupRoutes()
	controlID := hookDeviceID("CONTROL")

	// 备份失败后的状态摘要必须返回失败原因与 message_code，而非“在线，空闲”。
	rr := hookRequest(handler, http.MethodGet, "/hooks/status/"+controlID+"?token="+creds.Token)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
	}
	payload := hookPayload(t, rr)
	if payload["message_code"] != i18n.StorageUnavailable {
		t.Fatalf("message_code = %v, want %s (payload=%+v)", payload["message_code"], i18n.StorageUnavailable, payload)
	}

	// 浏览器打开 GET 确认页遇到门禁告警时，应输出可由客户端实时重译的 data-api-code 属性。
	app.mu.Lock()
	app.devices["CONTROL"].IsOnline = false
	app.mu.Unlock()
	req := httptest.NewRequest(http.MethodGet, "/hooks/backup/"+controlID+"?token="+creds.Token, nil)
	req.Header.Set("Accept", "text/html")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `data-api-code="api.offline"`) {
		t.Fatalf("确认页应输出 data-api-code 供前端切语言重译，code=%d body=%s", w.Code, w.Body.String())
	}
}
