package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestConnectionStatusAPIsExposeUnknownPresence(t *testing.T) {
	app := newApplication()
	app.devices["PHONE"] = &device{UDID: "PHONE", Name: "Phone", IsOnline: true, Connection: connectionTypeDesc(connectTypeUSB)}
	app.cmdRunner = func(context.Context, string, []string, []string) ([]byte, error) {
		return nil, errors.New("service broken")
	}
	app.refreshPresence()
	raw, _ := json.Marshal(app.buildStatusSnapshot())
	var snapshot map[string]json.RawMessage
	_ = json.Unmarshal(raw, &snapshot)
	if len(snapshot["connection_services"]) == 0 {
		t.Fatal("SSE 缺少连接服务状态")
	}
	var devices []map[string]interface{}
	_ = json.Unmarshal(snapshot["devices"], &devices)
	if len(devices) != 1 || devices[0]["presence_known"] != false || devices[0]["operations_available"] != false || devices[0]["conn"] != "unknown" {
		t.Fatalf("未知状态不应误报已确认在线: %s", raw)
	}
	w := httptest.NewRecorder()
	app.handleStatus(w, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	var status map[string]json.RawMessage
	_ = json.Unmarshal(w.Body.Bytes(), &status)
	if string(status["connection_services"]) != string(snapshot["connection_services"]) {
		t.Fatalf("HTTP 与 SSE 服务状态不同: %s / %s", status["connection_services"], snapshot["connection_services"])
	}
	var services []connectionServiceDTO
	if err := json.Unmarshal(status["connection_services"], &services); err != nil {
		t.Fatalf("decode connection_services: %v", err)
	}
	if len(services) != 2 || services[0].Connection != "usb" || services[0].Backend != "usbmuxd" ||
		services[1].Connection != "wifi" || services[1].Backend != "netmuxd" {
		t.Fatalf("unexpected connection_services backends: %+v", services)
	}
}

func TestConnectionPairRequestRejectedBeforeChangingState(t *testing.T) {
	app := newApplication()
	app.devices["PHONE"] = &device{UDID: "PHONE", IsOnline: true, PresenceUnknown: true, Connection: connectionTypeDesc(connectTypeUSB)}
	app.deviceOperationStates["PHONE"] = deviceOperationState{PairingState: pairingStateFailed, PairingErrorCode: "old_error"}
	w := httptest.NewRecorder()
	app.handlePairDevice(w, httptest.NewRequest(http.MethodPost, "/api/pair/PHONE", nil))
	if w.Code != http.StatusConflict {
		t.Fatalf("服务状态未知应同步拒绝配对，实际 %d", w.Code)
	}
	if app.deviceOperationStates["PHONE"].PairingErrorCode != "old_error" {
		t.Fatal("未执行验证不能清除旧配对错误")
	}
}

func TestConnectionObservationTimesDoNotForceSSE(t *testing.T) {
	app := newApplication()
	app.hub = newEventHub()
	ch := app.hub.Subscribe()
	defer app.hub.Unsubscribe(ch)
	now := nowBeijing()
	app.publishConnectionScan(0, connectionScan{sequence: 1, completed: now, devices: map[string]*device{}})
	<-ch
	app.publishConnectionScan(0, connectionScan{sequence: 2, completed: now.Add(4 * time.Second), devices: map[string]*device{}})
	select {
	case <-ch:
		t.Fatal("只更新时间不能强制每轮 SSE 推送")
	default:
	}
}

func TestConnectionPageMessagesAndJavaScript(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js 不可用")
	}
	html := renderIndex(t, homePayload{InitialStatus: statusSnapshot{ConnectionServices: []connectionServiceDTO{{Connection: "usb", Health: "unhealthy", Recovery: "waiting_busy"}}}})
	start := strings.LastIndex(html, "<script>")
	end := strings.Index(html[start:], "</script>") + start
	script := html[start+len("<script>") : end]
	syntax := exec.Command(node, "--check")
	syntax.Stdin = strings.NewReader(script)
	if output, err := syntax.CombinedOutput(); err != nil {
		t.Fatalf("页面脚本语法错误: %v %s", err, output)
	}
	start = strings.Index(script, "function connectionServiceMessage(")
	end = strings.Index(script[start:], "\nfunction renderConnectionHealth") + start
	program := frontendI18nProgram(t) + script[start:end] + `
const assert=require('node:assert/strict');
for(const [phase,fragment] of [['waiting_busy','等待当前设备任务'],['restarting','正在恢复'],['backoff','稍后自动重试'],['manual_required','自动恢复失败']]) {
 const result=connectionServiceMessage({connection:'usb',health:'unhealthy',recovery:phase});
 assert.ok(result.includes(fragment),result);
 assert.ok(!result.includes('信任')&&!result.includes('解锁'),result);
}
assert.equal(connectionServiceMessage({connection:'usb',health:'healthy',recovery:'idle'}),'');
assert.equal(connectionServiceMessage({connection:'usb',health:'disabled',recovery:'idle'}),'');
const occupiedZh=connectionServiceMessage({connection:'usb',health:'unhealthy',recovery:'manual_required',error_code:'socket_occupied'});
assert.ok(occupiedZh.includes('/var/run/usbmuxd')&&occupiedZh.includes('已停用'),occupiedZh);
assert.ok(!occupiedZh.includes('信任')&&!occupiedZh.includes('解锁'),occupiedZh);
const externalZh=connectionServiceMessage({connection:'usb',backend:'external',health:'unhealthy',recovery:'idle'});
assert.ok(externalZh.includes('宿主机 usbmuxd')&&!externalZh.includes('正在准备恢复'),externalZh);
IOSBKI18n.setLocale('en');assert.ok(connectionServiceMessage({connection:'wifi',health:'unhealthy',recovery:'waiting_busy'}).includes('current device tasks'));
const occupiedEn=connectionServiceMessage({connection:'usb',health:'unhealthy',recovery:'manual_required',error_code:'socket_occupied'});
assert.ok(occupiedEn.includes('/var/run/usbmuxd')&&occupiedEn.includes('disabled'),occupiedEn);
const externalEn=connectionServiceMessage({connection:'usb',backend:'external',health:'unhealthy',recovery:'idle'});
assert.ok(externalEn.includes('host usbmuxd')&&!externalEn.includes('Preparing recovery'),externalEn);
`
	cmd := exec.Command(node)
	cmd.Stdin = strings.NewReader(program)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("服务状态提示错误: %v %s", err, output)
	}
}

func TestConnectionOnboardingPrioritizesServiceFailure(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js 不可用")
	}
	source, err := templateFS.ReadFile("static/onboarding.js")
	if err != nil {
		t.Fatal(err)
	}
	script := string(source)
	start := strings.Index(script, "function connectionProblem()")
	if start < 0 {
		t.Fatal("向导缺少服务异常优先提示")
	}
	end := strings.Index(script[start:], "\n  function selectedDevice") + start
	program := frontendI18nProgram(t) + `let snapshot={connection_services:[{connection:'usb',health:'unhealthy',recovery:'waiting_busy'}]};` + script[start:end] + `
const assert=require('node:assert/strict');assert.ok(connectionProblem().includes('等待当前设备任务'));
snapshot.connection_services[0].recovery='restarting';assert.ok(connectionProblem().includes('正在恢复'));
snapshot.connection_services[0]={connection:'usb',health:'unhealthy',recovery:'manual_required',error_code:'socket_occupied'};assert.ok(connectionProblem().includes('/var/run/usbmuxd'));
IOSBKI18n.setLocale('en');assert.ok(connectionProblem().includes('/var/run/usbmuxd'));
IOSBKI18n.setLocale('zh-CN');
snapshot.connection_services[0]={connection:'usb',health:'healthy',recovery:'idle'};assert.equal(connectionProblem(),'');
assert.equal(isLocalUSBDisabled(),false);
snapshot.connection_services[0]={connection:'usb',backend:'disabled',health:'disabled',recovery:'idle'};assert.equal(connectionProblem(),'');
assert.equal(isLocalUSBDisabled(),true);
snapshot.connection_services[0]={connection:'usb',backend:'external',health:'unhealthy',recovery:'idle'};assert.ok(connectionProblem().includes('宿主机 usbmuxd'));
IOSBKI18n.setLocale('en');assert.ok(connectionProblem().includes('host usbmuxd'));
`
	cmd := exec.Command(node)
	cmd.Stdin = strings.NewReader(program)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("向导健康提示错误: %v %s", err, output)
	}
}

func TestOnboardingDisabledUSBGuidesRemoteConnector(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js 不可用")
	}
	source, err := templateFS.ReadFile("static/onboarding.js")
	if err != nil {
		t.Fatal(err)
	}
	script := string(source)
	program := `
const assert = require('node:assert/strict');
` + frontendI18nProgram(t) + `
const nodes = new Map();
function makeNode(id) {
  if (!nodes.has(id)) {
    nodes.set(id, {
      id,
      textContent: '',
      innerHTML: '',
      hidden: false,
      disabled: false,
      dataset: {},
      style: {},
      classList: { toggle() {}, add() {}, remove() {}, contains() { return false; } },
      listeners: {},
      setAttribute(k, v) { this[k] = v; },
      removeAttribute(k) { delete this[k]; },
      addEventListener(type, fn) { this.listeners[type] = fn; },
      replaceChildren() { this.children = []; },
      appendChild(child) { (this.children || (this.children = [])).push(child); },
      querySelector() { return makeNode(id + '__child'); },
      scrollIntoView() {},
    });
  }
  return nodes.get(id);
}
window.clearTimeout = function () {};
window.setTimeout = function () { return 1; };
window.matchMedia = function () { return { matches: false }; };
let latestES = null;
global.EventSource = function (url) {
  latestES = { url, close() {} };
  return latestES;
};
Object.assign(window.document, {
  body: { dataset: { csrf: 'tok', version: 'v1.7.0' } },
  getElementById(id) { return makeNode(id); },
  createElement(tag) { return makeNode('el_' + tag + '_' + Math.random()); },
  querySelector(sel) { return makeNode('sel_' + sel); },
  querySelectorAll() { return []; },
  addEventListener() {},
});
const document = window.document;
IOSBKI18n.setLocale('en');
` + script + `
assert.ok(latestES && typeof latestES.onmessage === 'function', 'EventSource must subscribe to /api/events');

// 1. disabled 模式且无远程设备：不弹本地 USB 故障，明确引导远程 iosbk-connector（英文）
latestES.onmessage({ data: JSON.stringify({
  timezone: 'UTC',
  connection_services: [
    { connection: 'usb', backend: 'disabled', health: 'disabled', recovery: 'idle' },
    { connection: 'wifi', backend: 'netmuxd', health: 'healthy', recovery: 'idle' }
  ],
  devices: []
}) });
assert.equal(makeNode('usbTitle').textContent, IOSBKI18n.t('guide.usbDisabledTitle'));
assert.ok(makeNode('usbDetail').textContent.includes('iosbk-connector'), makeNode('usbDetail').textContent);
assert.ok(makeNode('s2Lead').textContent.includes('iosbk-connector'), makeNode('s2Lead').textContent);
assert.equal(makeNode('usbState').textContent, IOSBKI18n.t('guide.disabled'));

// 切换中文后文案同步更新且仍不报本地 USB 故障
IOSBKI18n.setLocale('zh-CN');
latestES.onmessage({ data: JSON.stringify({
  timezone: 'Asia/Shanghai',
  connection_services: [
    { connection: 'usb', backend: 'disabled', health: 'disabled', recovery: 'idle' },
    { connection: 'wifi', backend: 'netmuxd', health: 'healthy', recovery: 'idle' }
  ],
  devices: []
}) });
assert.equal(makeNode('usbTitle').textContent, IOSBKI18n.t('guide.usbDisabledTitle'));
assert.ok(makeNode('usbDetail').textContent.includes('iosbk-connector'), makeNode('usbDetail').textContent);
assert.equal(makeNode('usbState').textContent, IOSBKI18n.t('guide.disabled'));

// 2. disabled 模式下接入远程 iosbk-connector 设备（conn='usb'）：正常识别设备且允许点击配对校验
latestES.onmessage({ data: JSON.stringify({
  timezone: 'Asia/Shanghai',
  connection_services: [
    { connection: 'usb', backend: 'disabled', health: 'disabled', recovery: 'idle' },
    { connection: 'wifi', backend: 'netmuxd', health: 'healthy', recovery: 'idle' }
  ],
  devices: [
    { udid: 'REMOTE-1', name: 'Remote iPhone', conn: 'usb', online: true, presence_known: true, operations_available: true, pairing_state: 'unknown', backup_state: 'idle' }
  ]
}) });
assert.equal(makeNode('usbTitle').textContent, IOSBKI18n.tree('guide').usbFound);
assert.equal(makeNode('checkPair').disabled, false, 'remote connector device must remain pairable when local USB is disabled');

// 2b. external 模式宿主机 USB socket 故障，但远程连接器设备健康可操作（operations_available=true）：不得禁用配对按钮或隐藏配对指引
latestES.onmessage({ data: JSON.stringify({
  timezone: 'Asia/Shanghai',
  connection_services: [
    { connection: 'usb', backend: 'external', health: 'unhealthy', recovery: 'idle' },
    { connection: 'wifi', backend: 'netmuxd', health: 'healthy', recovery: 'idle' }
  ],
  devices: [
    { udid: 'REMOTE-1', name: 'Remote iPhone', conn: 'usb', online: true, presence_known: true, operations_available: true, pairing_state: 'unknown', backup_state: 'idle' }
  ]
}) });
assert.equal(makeNode('usbTitle').textContent, IOSBKI18n.tree('guide').usbFound, 'operable remote device must keep usbFound even when external USB service is unhealthy');
assert.equal(makeNode('checkPair').disabled, false, 'operable remote connector device must remain pairable when external USB service is unhealthy');
assert.equal(makeNode('sel_.password-grid').hidden, false, 'pairing grid must remain visible for operable remote connector device');
`
	cmd := exec.Command(node)
	cmd.Stdin = strings.NewReader(program)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("onboarding disabled USB test failed: %v %s", err, output)
	}

	// 3. 验证 handleOnboarding 传递 data-connector-enabled="false"，且两种 USB 通道均停用时不再提示打开远程连接器。
	disabledCfg := defaultRuntimeConfig()
	disabledCfg.ConnectorEnabled = false
	disabledApp := newApplicationWithRuntime(context.Background(), disabledCfg)
	handler := disabledApp.setupRoutes()
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/onboarding", nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `data-connector-enabled="false"`) {
		t.Fatalf("handleOnboarding missing data-connector-enabled=false: code=%d", rr.Code)
	}

	bothDisabledProgram := strings.Replace(program,
		`body: { dataset: { csrf: 'tok', version: 'v1.7.0' } },`,
		`body: { dataset: { csrf: 'tok', version: 'v1.7.0', connectorEnabled: 'false' } },`,
		1,
	)
	bothDisabledProgram = bothDisabledProgram[:strings.Index(bothDisabledProgram, "// 1. disabled")] + `
latestES.onmessage({ data: JSON.stringify({
  timezone: 'UTC',
  connection_services: [
    { connection: 'usb', backend: 'disabled', health: 'disabled', recovery: 'idle' },
    { connection: 'wifi', backend: 'netmuxd', health: 'healthy', recovery: 'idle' }
  ],
  devices: []
}) });
assert.equal(makeNode('usbTitle').textContent, IOSBKI18n.t('guide.usbDisabledTitle'));
assert.equal(makeNode('usbDetail').textContent, IOSBKI18n.t('guide.usbAndConnectorDisabledDetail'));
assert.equal(makeNode('s2Lead').textContent, IOSBKI18n.t('guide.usbAndConnectorDisabledLead'));
assert.ok(!makeNode('usbDetail').textContent.includes('iosbk-connector'), makeNode('usbDetail').textContent);

IOSBKI18n.setLocale('zh-CN');
latestES.onmessage({ data: JSON.stringify({
  timezone: 'Asia/Shanghai',
  connection_services: [
    { connection: 'usb', backend: 'disabled', health: 'disabled', recovery: 'idle' },
    { connection: 'wifi', backend: 'netmuxd', health: 'healthy', recovery: 'idle' }
  ],
  devices: []
}) });
assert.equal(makeNode('usbDetail').textContent, IOSBKI18n.t('guide.usbAndConnectorDisabledDetail'));
assert.equal(makeNode('s2Lead').textContent, IOSBKI18n.t('guide.usbAndConnectorDisabledLead'));
`
	cmd2 := exec.Command(node)
	cmd2.Stdin = strings.NewReader(bothDisabledProgram)
	if output, err := cmd2.CombinedOutput(); err != nil {
		t.Fatalf("onboarding both USB & connector disabled test failed: %v %s", err, output)
	}
}
