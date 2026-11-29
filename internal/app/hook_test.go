package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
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

func TestHookBackupIsUnavailableUntilATokenExists(t *testing.T) {
	app := newHookTestApp(t)
	handler := app.setupRoutes()

	rr := hookRequest(handler, http.MethodGet, "/hooks/backup")
	if rr.Code != http.StatusNotFound {
		t.Fatalf("未配置令牌时应 404，得到 %d: %s", rr.Code, rr.Body.String())
	}
	if code := hookPayload(t, rr)["message_code"]; code != "api.hook_not_configured" {
		t.Fatalf("message_code = %v", code)
	}

	// 没有可用密钥库时同样保持关闭，且不能悄悄降级成明文保存。
	app.secretStore = nil
	if _, _, err := app.enableHookToken(); err == nil {
		t.Fatal("密钥库不可用时不应生成令牌")
	}
	if rr := hookRequest(handler, http.MethodGet, "/hooks/backup"); rr.Code != http.StatusNotFound {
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

	rr := hookRequest(handler, http.MethodGet, "/hooks/backup")
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("缺少令牌应 401，得到 %d", rr.Code)
	}
	if code := hookPayload(t, rr)["message_code"]; code != "api.hook_token_required" {
		t.Fatalf("缺少令牌的 message_code = %v", code)
	}

	rr = hookRequest(handler, http.MethodGet, "/hooks/backup?token="+strings.Repeat("a", len(creds.Token)))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("错误令牌应 401，得到 %d", rr.Code)
	}
	if code := hookPayload(t, rr)["message_code"]; code != "api.hook_token_invalid" {
		t.Fatalf("错误令牌的 message_code = %v", code)
	}

	// 登录会话本身不能替代令牌：快捷指令入口只认令牌。
	req := httptest.NewRequest(http.MethodGet, "/hooks/backup", nil)
	req.SetBasicAuth("iosbackup", "hook-test")
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("会话凭据不应授权触发接口，得到 %d", rr.Code)
	}
}

func TestHookBackupStartsAJobWithAnyTokenCarrier(t *testing.T) {
	for name, decorate := range map[string]func(*http.Request, string) *http.Request{
		"query": func(r *http.Request, token string) *http.Request {
			r.URL.RawQuery = "token=" + token
			return r
		},
		"bearer": func(r *http.Request, token string) *http.Request {
			r.Header.Set("Authorization", "Bearer "+token)
			return r
		},
		"hook-header": func(r *http.Request, token string) *http.Request {
			r.Header.Set(hookTokenHeader, token)
			return r
		},
	} {
		t.Run(name, func(t *testing.T) {
			app := newHookTestApp(t)
			creds, _, err := app.rotateHookToken(0)
			if err != nil {
				t.Fatal(err)
			}
			handler := app.setupRoutes()
			req := decorate(httptest.NewRequest(http.MethodGet, "/hooks/backup", nil), creds.Token)
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			if rr.Code != http.StatusAccepted {
				t.Fatalf("有效令牌应 202，得到 %d: %s", rr.Code, rr.Body.String())
			}
			payload := hookPayload(t, rr)
			if payload["state"] != "started" || payload["backup_job_id"] == "" {
				t.Fatalf("响应缺少任务标识: %+v", payload)
			}
			if device, ok := payload["device"].(map[string]any); !ok || device["udid"] != "CONTROL" {
				t.Fatalf("响应应指明目标设备: %+v", payload["device"])
			}
			// 等后台任务跑完，避免测试结束时留下仍在使用临时目录的 goroutine。
			waitForBackupIdle(t, app, "CONTROL")
		})
	}
}

// waitForBackupIdle 等待设备退出占用态，避免收尾写盘与 t.TempDir 清理竞争。
func waitForBackupIdle(t *testing.T, app *application, udid string) {
	t.Helper()
	for i := 0; i < 1000; i++ {
		app.mu.RLock()
		busy := app.backupInProgress[udid]
		app.mu.RUnlock()
		if !busy {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("设备 %s 的备份任务未在预期时间内结束", udid)
}

func TestHookBackupDeviceSelectionIsExplicit(t *testing.T) {
	app := newHookTestApp(t)
	app.devices["SECOND"] = &device{UDID: "SECOND", Name: "Second phone", IsOnline: true, IsCharging: true, BatteryLevel: 88}
	app.configs["SECOND"] = &backupConfig{UDID: "SECOND", OnlyWhenCharging: false, MinBatteryLevel: 20}
	creds, _, err := app.rotateHookToken(0)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.setupRoutes()

	// 两台在线：不带 device 必须拒绝，并给出候选，避免误备份另一台手机。
	rr := hookRequest(handler, http.MethodGet, "/hooks/backup?token="+creds.Token)
	if rr.Code != http.StatusConflict {
		t.Fatalf("多台在线时应 409，得到 %d: %s", rr.Code, rr.Body.String())
	}
	payload := hookPayload(t, rr)
	if payload["message_code"] != "api.hook_device_ambiguous" {
		t.Fatalf("message_code = %v", payload["message_code"])
	}
	devices, ok := payload["devices"].([]any)
	if !ok || len(devices) != 2 {
		t.Fatalf("应返回两台候选设备: %+v", payload["devices"])
	}

	// 用设备名精确指定可以正常触发。
	rr = hookRequest(handler, http.MethodGet, "/hooks/backup?token="+creds.Token+"&device=Second+phone")
	if rr.Code != http.StatusAccepted {
		t.Fatalf("按名称指定设备应 202，得到 %d: %s", rr.Code, rr.Body.String())
	}
	waitForBackupIdle(t, app, "SECOND")
	waitForBackupIdle(t, app, "CONTROL")

	// 不存在的设备名要明确报错，而不是随便挑一台。
	rr = hookRequest(handler, http.MethodGet, "/hooks/backup?token="+creds.Token+"&device=ghost")
	if rr.Code != http.StatusConflict {
		t.Fatalf("未知设备应 409，得到 %d", rr.Code)
	}
	if code := hookPayload(t, rr)["message_code"]; code != "api.hook_device_missing" {
		t.Fatalf("message_code = %v", code)
	}
}

func TestHookBackupGateBlocksOfflineDevice(t *testing.T) {
	app := newHookTestApp(t)
	app.devices["CONTROL"].IsOnline = false
	creds, _, err := app.rotateHookToken(0)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.setupRoutes()

	rr := hookRequest(handler, http.MethodGet, "/hooks/backup?token="+creds.Token)
	if rr.Code != http.StatusConflict {
		t.Fatalf("设备离线时应 409，得到 %d: %s", rr.Code, rr.Body.String())
	}
	// 没有在线设备时无法解析目标，先报“没有可备份的在线设备”。
	if code := hookPayload(t, rr)["message_code"]; code != "api.hook_device_offline" {
		t.Fatalf("message_code = %v", code)
	}

	rr = hookRequest(handler, http.MethodGet, "/hooks/backup?token="+creds.Token+"&device=CONTROL")
	if rr.Code != http.StatusConflict {
		t.Fatalf("显式指定离线设备应 409，得到 %d", rr.Code)
	}
	if code := hookPayload(t, rr)["error_code"]; code != "offline" {
		t.Fatalf("error_code = %v", code)
	}
}

func TestHookBackupSupportsPlainTextResponses(t *testing.T) {
	app := newHookTestApp(t)
	creds, _, err := app.rotateHookToken(0)
	if err != nil {
		t.Fatal(err)
	}
	rr := hookRequest(app.setupRoutes(), http.MethodGet, "/hooks/backup?token="+creds.Token+"&format=text")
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

func TestHookStatusReportsDevices(t *testing.T) {
	app := newHookTestApp(t)
	creds, _, err := app.rotateHookToken(0)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.setupRoutes()

	rr := hookRequest(handler, http.MethodGet, "/hooks/status?token="+creds.Token)
	if rr.Code != http.StatusOK {
		t.Fatalf("状态接口应 200，得到 %d: %s", rr.Code, rr.Body.String())
	}
	payload := hookPayload(t, rr)
	devices, ok := payload["devices"].([]any)
	if !ok || len(devices) != 1 {
		t.Fatalf("应返回一台设备: %+v", payload["devices"])
	}

	rr = hookRequest(handler, http.MethodGet, "/hooks/status?token="+creds.Token+"&device=CONTROL")
	if rr.Code != http.StatusOK {
		t.Fatalf("指定设备应 200，得到 %d", rr.Code)
	}
	device, ok := hookPayload(t, rr)["device"].(map[string]any)
	if !ok || device["udid"] != "CONTROL" {
		t.Fatalf("device = %+v", device)
	}

	if rr := hookRequest(handler, http.MethodPost, "/hooks/status?token="+creds.Token); rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("状态接口只接受 GET，得到 %d", rr.Code)
	}
}

func TestHookConfigLifecycleBehindSessionAndCSRF(t *testing.T) {
	app := newHookTestApp(t)
	handler := app.setupRoutes()

	// 管理接口必须和其余 /api 一致：先登录，再带 CSRF 头。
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

	rr = post(`{"action":"enable"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("生成令牌应 200，得到 %d: %s", rr.Code, rr.Body.String())
	}
	enabled := hookPayload(t, rr)
	url, _ := enabled["url"].(string)
	if !strings.Contains(url, "/hooks/backup?token=") {
		t.Fatalf("应返回可复制的绝对链接: %q", url)
	}
	if enabled["enabled"] != true {
		t.Fatalf("enabled = %v", enabled["enabled"])
	}

	// 再次 enable 不应换令牌，否则重装页面就会让用户已配置的快捷指令失效。
	again := hookPayload(t, post(`{"action":"enable"}`))
	if again["url"] != url {
		t.Fatalf("enable 不应更换令牌: %v → %v", url, again["url"])
	}

	rotated := hookPayload(t, post(`{"action":"rotate"}`))
	if rotated["url"] == url {
		t.Fatalf("rotate 后链接应变化: %v", rotated["url"])
	}

	disabled := post(`{"action":"disable"}`)
	if disabled.Code != http.StatusOK || hookPayload(t, disabled)["enabled"] != false {
		t.Fatalf("停用失败: %d %s", disabled.Code, disabled.Body.String())
	}
	if rr := hookRequest(handler, http.MethodGet, "/hooks/backup"); rr.Code != http.StatusNotFound {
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

	if rr := hookRequest(handler, http.MethodGet, "/hooks/backup?token=whatever"); rr.Code != http.StatusNotFound {
		t.Fatalf("未配置令牌时先报未配置，得到 %d", rr.Code)
	}
}

func TestHookBackupAcceptsDeviceInPath(t *testing.T) {
	app := newHookTestApp(t)
	creds, _, err := app.rotateHookToken(0)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.setupRoutes()

	rr := hookRequest(handler, http.MethodGet, "/hooks/backup/CONTROL?token="+creds.Token)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("路径形式应 202，得到 %d: %s", rr.Code, rr.Body.String())
	}
	payload := hookPayload(t, rr)
	device, ok := payload["device"].(map[string]any)
	if !ok || device["udid"] != "CONTROL" {
		t.Fatalf("应备份路径里指定的设备: %+v", payload["device"])
	}
	// 返回的状态链接也应当是同一台设备，快捷指令可以直接复用。
	statusURL, _ := payload["status_url"].(string)
	if !strings.Contains(statusURL, "/hooks/status/CONTROL?token=") {
		t.Fatalf("status_url 应已绑定设备: %q", statusURL)
	}
	waitForBackupIdle(t, app, "CONTROL")
}

func TestHookStatusAcceptsDeviceInPath(t *testing.T) {
	app := newHookTestApp(t)
	creds, _, err := app.rotateHookToken(0)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.setupRoutes()

	rr := hookRequest(handler, http.MethodGet, "/hooks/status/CONTROL?token="+creds.Token)
	if rr.Code != http.StatusOK {
		t.Fatalf("路径形式的状态查询应 200，得到 %d: %s", rr.Code, rr.Body.String())
	}
	device, ok := hookPayload(t, rr)["device"].(map[string]any)
	if !ok || device["udid"] != "CONTROL" {
		t.Fatalf("device = %+v", device)
	}
}

func TestHookPathDeviceWinsOverQueryAndSurvivesEscaping(t *testing.T) {
	app := newHookTestApp(t)
	app.devices["CONTROL"].Name = "主用 iPhone/S"
	app.devices["SECOND"] = &device{UDID: "SECOND", Name: "Second phone", IsOnline: true, IsCharging: true, BatteryLevel: 88}
	app.configs["SECOND"] = &backupConfig{UDID: "SECOND", OnlyWhenCharging: false, MinBatteryLevel: 20}
	creds, _, err := app.rotateHookToken(0)
	if err != nil {
		t.Fatal(err)
	}
	handler := app.setupRoutes()

	// 路径写死 CONTROL，查询串又指向 SECOND：必须只认路径，否则一次误触会备份另一台手机。
	rr := hookRequest(handler, http.MethodGet, "/hooks/backup/CONTROL?token="+creds.Token+"&device=SECOND")
	if rr.Code != http.StatusAccepted {
		t.Fatalf("应 202，得到 %d: %s", rr.Code, rr.Body.String())
	}
	if device, _ := hookPayload(t, rr)["device"].(map[string]any); device["udid"] != "CONTROL" {
		t.Fatalf("应以路径为准，实际 = %+v", device)
	}
	waitForBackupIdle(t, app, "CONTROL")

	// 设备名里的空格和斜杠要能原样还原（斜杠会编码成 %2F）。
	for _, tc := range []struct {
		target string
		udid   string
	}{
		{"/hooks/backup/" + url.PathEscape("主用 iPhone/S") + "?token=" + creds.Token, "CONTROL"},
		{"/hooks/backup/Second%20phone?token=" + creds.Token + "&format=text", "SECOND"},
	} {
		if rr := hookRequest(handler, http.MethodGet, tc.target); rr.Code != http.StatusAccepted {
			t.Fatalf("%s 应 202，得到 %d: %s", tc.target, rr.Code, rr.Body.String())
		}
		// 同一时刻只允许一个重活任务，逐个收尾再发下一个。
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

	// 设备写进路径不等于免鉴权。
	if rr := hookRequest(handler, http.MethodGet, "/hooks/backup/CONTROL"); rr.Code != http.StatusUnauthorized {
		t.Fatalf("缺少令牌应 401，得到 %d", rr.Code)
	}
	if rr := hookRequest(handler, http.MethodGet, "/hooks/backup/CONTROL?token=deadbeef"); rr.Code != http.StatusUnauthorized {
		t.Fatalf("错误令牌应 401，得到 %d", rr.Code)
	}

	rr := hookRequest(handler, http.MethodGet, "/hooks/backup/ghost?token="+creds.Token)
	if rr.Code != http.StatusConflict {
		t.Fatalf("未知设备应 409，得到 %d: %s", rr.Code, rr.Body.String())
	}
	if code := hookPayload(t, rr)["message_code"]; code != "api.hook_device_missing" {
		t.Fatalf("message_code = %v", code)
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
	links, ok := hookPayload(t, rr)["links"].([]any)
	if !ok || len(links) != 1 {
		t.Fatalf("应为每台设备给出一条链接: %+v", hookPayload(t, rr)["links"])
	}
	link, _ := links[0].(map[string]any)
	if link["udid"] != "CONTROL" || !strings.Contains(link["url"].(string), "/hooks/backup/CONTROL?token=") {
		t.Fatalf("设备链接不正确: %+v", link)
	}
}
