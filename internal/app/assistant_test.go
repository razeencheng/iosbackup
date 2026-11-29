package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---- 一次性短码会话 ----

func TestAssistantSessionCreateAndExchange(t *testing.T) {
	app := newAssistantTestApplication(t)
	now := time.Now()

	id, code, err := app.createAssistantSession(now)
	if err != nil {
		t.Fatalf("createAssistantSession: %v", err)
	}
	if len(code) != assistantCodeLength || strings.Trim(code, assistantCodeAlphabet) != "" {
		t.Fatalf("短码必须是 %d 位且仅含字符集 %s: %q", assistantCodeLength, assistantCodeAlphabet, code)
	}

	// 错误短码必须拒绝。
	if _, _, err := app.exchangeAssistantCode("000000", now); err == nil {
		t.Fatal("错误短码不应兑换成功")
	}

	sid, token, err := app.exchangeAssistantCode(code, now)
	if err != nil {
		t.Fatalf("exchangeAssistantCode: %v", err)
	}
	if sid != id {
		t.Fatalf("会话 ID 不匹配: %s != %s", sid, id)
	}

	// 单次消费：同一短码第二次必须失败。
	if _, _, err := app.exchangeAssistantCode(code, now); err != errAssistantSessionConsumed {
		t.Fatalf("重复兑换应返回 errAssistantSessionConsumed, got %v", err)
	}

	// token 校验通过且绑定会话。
	gotID, ok := app.verifyAssistantToken(token, now)
	if !ok || gotID != id {
		t.Fatalf("token 校验失败: id=%s ok=%v", gotID, ok)
	}
	// 过期 token 拒绝。
	if _, ok := app.verifyAssistantToken(token, now.Add(assistantSessionTTL+time.Minute)); ok {
		t.Fatal("过期 token 不应通过校验")
	}
	// 篡改 token 拒绝。
	if _, ok := app.verifyAssistantToken(token+"x", now); ok {
		t.Fatal("篡改 token 不应通过校验")
	}
}

func TestAssistantCodeEntropy(t *testing.T) {
	app := newAssistantTestApplication(t)
	// 会话上限内分批创建并清理，累计足够样本验证唯一性与字符集。
	seen := make(map[string]bool)
	now := time.Now()
	const batches = 50
	for batch := 0; batch < batches; batch++ {
		for i := 0; i < assistantMaxActiveSessions; i++ {
			_, code, err := app.createAssistantSession(now)
			if err != nil {
				t.Fatalf("createAssistantSession: %v", err)
			}
			if len(code) != assistantCodeLength || strings.Trim(code, assistantCodeAlphabet) != "" {
				t.Fatalf("短码格式非法: %q", code)
			}
			if seen[code] {
				t.Fatalf("短码重复: %q（样本 %d）", code, len(seen))
			}
			seen[code] = true
		}
		app.mu.Lock()
		app.assistantManagerUnsafe().sessions = make(map[string]*assistantSession)
		app.mu.Unlock()
	}
	if want := batches * assistantMaxActiveSessions; len(seen) != want {
		t.Fatalf("样本数错误: %d, want %d", len(seen), want)
	}
}

func TestAssistantSessionExpiryPruned(t *testing.T) {
	app := newAssistantTestApplication(t)
	now := time.Now()
	_, code, err := app.createAssistantSession(now.Add(-assistantSessionTTL - time.Minute))
	if err != nil {
		t.Fatalf("createAssistantSession: %v", err)
	}
	// 已过期会话兑换必须拒绝（并在 prune 中清理）；NotFound/Expired 均属拒绝。
	if _, _, err := app.exchangeAssistantCode(code, now); err != errAssistantSessionNotFound && err != errAssistantSessionExpired {
		t.Fatalf("过期短码必须被拒绝, got %v", err)
	}
	app.mu.RLock()
	count := len(app.assistantManagerUnsafe().sessions)
	app.mu.RUnlock()
	if count != 0 {
		t.Fatalf("过期会话应被清理, 剩余 %d", count)
	}
}

func TestAssistantSessionCap(t *testing.T) {
	app := newAssistantTestApplication(t)
	now := time.Now()
	for i := 0; i < assistantMaxActiveSessions; i++ {
		if _, _, err := app.createAssistantSession(now); err != nil {
			t.Fatalf("第 %d 个会话创建失败: %v", i+1, err)
		}
	}
	if _, _, err := app.createAssistantSession(now); err == nil {
		t.Fatal("超过会话上限应拒绝")
	}
}

func TestAssistantDefaultOnAndDisable(t *testing.T) {
	// 默认开启：新部署无需配置即可使用远程配对。
	app := newApplication()
	if !app.remoteBridgeEnabled() {
		t.Fatal("默认配置下 remoteBridgeEnabled 必须为 true")
	}
	if _, _, err := app.createAssistantSession(time.Now()); err != nil {
		t.Fatalf("默认开启时建会话应成功, got %v", err)
	}

	// 显式关闭：会话与兑换都必须拒绝。
	cfg := defaultRuntimeConfig()
	cfg.AssistantEnabled = false
	off := newApplicationWithRuntime(t.Context(), cfg)
	if off.remoteBridgeEnabled() {
		t.Fatal("IOSBK_ASSISTANT_ENABLED=false 时必须关闭")
	}
	if _, _, err := off.createAssistantSession(time.Now()); err != errAssistantDisabled {
		t.Fatalf("禁用时应返回 errAssistantDisabled, got %v", err)
	}
}

// ---- remote 后端接入 ----

func TestRemoteBackendScanRequiresTunnel(t *testing.T) {
	app := newAssistantTestApplication(t)
	app.cmdRunner = func(context.Context, string, []string, []string) ([]byte, error) {
		return []byte("deadbeefdeaddeaddeaddeaddeaddeaddeaddeaddead (usb)\n"), nil
	}
	// 隧道未建立：scanConnection 快速失败，不运行 idevice_id。
	result := app.scanConnection(t.Context(), connectionRemote, false)
	if result.err == nil {
		t.Fatal("隧道未建立时 scanConnection 应失败")
	}
	if len(result.devices) != 0 {
		t.Fatalf("隧道未建立时不应返回设备: %v", result.devices)
	}
}

func TestRemoteBackendScanViaBridge(t *testing.T) {
	app := newAssistantTestApplication(t)
	called := 0
	app.cmdRunner = func(_ context.Context, _ string, args []string, env []string) ([]byte, error) {
		called++
		joined := strings.Join(env, "\n")
		if !strings.Contains(joined, "USBMUXD_SOCKET_ADDRESS=UNIX:"+remoteBridgeSocket) {
			t.Fatalf("remote 枚举必须注入 bridge socket, env=%s", joined)
		}
		if strings.Contains(joined, "-n") && len(args) > 0 && args[len(args)-1] == "-n" {
			t.Fatalf("remote 枚举不应带 -n: %v", args)
		}
		return []byte("remote1deadbeefdeaddeaddeaddeaddeaddeaddeaddead (usb)\n"), nil
	}
	// 隧道就绪以 bridge 占位表达（枚举只检查 bridge != nil，不依赖 socket 真实监听）。
	app.mu.Lock()
	app.assistantManagerUnsafe().bridge = newRemoteMuxBridge(remoteBridgeSocket)
	app.mu.Unlock()
	app.remoteBridgeConnected()
	// remoteBridgeConnected 异步扫描；同步再扫一次拿结果。
	result := app.scanConnection(t.Context(), connectionRemote, false)
	if result.err != nil {
		t.Fatalf("隧道就绪后扫描失败: %v", result.err)
	}
	d := result.devices["remote1deadbeefdeaddeaddeaddeaddeaddeaddeaddead"]
	if d == nil {
		t.Fatalf("远端设备缺失: %v", result.devices)
	}
	if !d.RemoteConnection {
		t.Fatal("远端设备必须带 RemoteConnection 标记")
	}
	if d.Connection != connectTypeUSB {
		t.Fatalf("远端 USB 设备连接类型应为 usb, got %q", d.Connection)
	}
	if called == 0 {
		t.Fatal("runner 未被调用")
	}
}

func TestRemoteDevicesMergeIntoUSBList(t *testing.T) {
	app := newAssistantTestApplication(t)
	// publishConnectionScan 内部加锁；测试在锁外发布，再持读锁核对合并视图。
	app.publishConnectionScan(connectionUSB, connectionScan{
		devices: map[string]*device{
			"local1deadbeefdeaddeaddeaddeaddeaddeaddeaddead": {UDID: "local1deadbeefdeaddeaddeaddeaddeaddeaddeaddead", Connection: connectTypeUSB, IsOnline: true},
		},
		err:        nil,
		sequence:   1,
		generation: 0,
	})
	app.publishConnectionScan(connectionRemote, connectionScan{
		devices: map[string]*device{
			"remote1deadbeefdeaddeaddeaddeaddeaddeaddeadde": {UDID: "remote1deadbeefdeaddeaddeaddeaddeaddeaddeadde", Connection: connectTypeUSB, IsOnline: true, RemoteConnection: true},
		},
		err:        nil,
		sequence:   1,
		generation: 0,
	})
	app.mu.RLock()
	usb, _, _ := app.connectionListsUnsafe()
	app.mu.RUnlock()
	if _, ok := usb["remote1deadbeefdeaddeaddeaddeaddeaddeaddeadde"]; !ok {
		t.Fatalf("远端设备应合并进 USB 视图: %v", usb)
	}
	if _, ok := usb["local1deadbeefdeaddeaddeaddeaddeaddeaddeaddead"]; !ok {
		t.Fatalf("本地设备丢失: %v", usb)
	}

	// 回归：presence 发布必须保留 RemoteConnection 标记。曾在此丢失，导致设备命令
	// 走本地 usbmuxd（"No device found with udid"）。
	app.applyPresenceSnapshotValid(usb, nil, time.Now(), [2]bool{true, true}, 0)
	app.mu.RLock()
	published := app.devices["remote1deadbeefdeaddeaddeaddeaddeaddeaddeadde"]
	var gotRemote bool
	if published != nil {
		gotRemote = published.RemoteConnection
	}
	app.mu.RUnlock()
	if published == nil || !gotRemote {
		t.Fatalf("presence 发布后 RemoteConnection 标记丢失: %+v", published)
	}
}

// ---- WS 帧编解码 ----

func TestAssistantFrameRoundTrip(t *testing.T) {
	payload := []byte("usbmux-bytes")
	frame := assistantAppFrame(assistantFrameMuxData, payload)
	if frame[0] != assistantFrameMagic {
		t.Fatalf("帧魔数错误: %#x", frame[0])
	}
	if frame[1] != assistantFrameMuxData {
		t.Fatalf("帧类型错误: %#x", frame[1])
	}
	t2, body, err := assistantParseAppFrame(frame)
	if err != nil {
		t.Fatalf("assistantParseAppFrame: %v", err)
	}
	if t2 != assistantFrameMuxData || string(body) != string(payload) {
		t.Fatalf("帧往返不一致: type=%#x body=%q", t2, body)
	}
	if _, _, err := assistantParseAppFrame([]byte{0x00, 0x01, 0, 0, 0, 0}); err == nil {
		t.Fatal("错误魔数应解析失败")
	}
}

func TestAssistantStreamBody(t *testing.T) {
	body := bridgeStreamBody(7)
	id, rest, ok := bridgeSplitStream(body)
	if !ok || id != 7 || len(rest) != 0 {
		t.Fatalf("streamID 编解码不一致: id=%d rest=%v ok=%v", id, rest, ok)
	}
	if _, _, ok := bridgeSplitStream([]byte{1, 2}); ok {
		t.Fatal("短帧应解析失败")
	}
}

// ---- token 密钥派生 ----

func TestAssistantTokenKeyDerived(t *testing.T) {
	app := newApplication()
	app.csrfManager = newEphemeralCSRFManager()
	key1 := app.assistantTokenKey()
	key2 := app.assistantTokenKey()
	if string(key1) != string(key2) {
		t.Fatal("同 CSRF secret 派生的 token 密钥必须稳定")
	}
	other := newApplication()
	other.csrfManager = newEphemeralCSRFManager()
	if string(key1) == string(other.assistantTokenKey()) {
		t.Fatal("不同实例的派生密钥必须不同")
	}
}

// newAssistantTestApplication 构造启用助手链路的测试实例。
func newAssistantTestApplication(t *testing.T) *application {
	t.Helper()
	cfg := defaultRuntimeConfig()
	cfg.AssistantEnabled = true
	app := newApplicationWithRuntime(t.Context(), cfg)
	return app
}

// TestBackupCommandEnvSelectsSocket 备份命令必须按设备来源选 socket：
// 远端隧道设备曾因只判断 network 而连本地 usbmuxd（备份 exit 255）。
func TestBackupCommandEnvSelectsSocket(t *testing.T) {
	app := newAssistantTestApplication(t)

	remoteEnv := strings.Join(app.backupCommandEnv(&device{UDID: "u", Connection: connectTypeUSB, RemoteConnection: true}), "\n")
	if !strings.Contains(remoteEnv, "USBMUXD_SOCKET_ADDRESS=UNIX:"+remoteBridgeSocket) {
		t.Fatalf("远端设备应注入 bridge socket: %s", remoteEnv)
	}

	localEnv := strings.Join(app.backupCommandEnv(&device{UDID: "u", Connection: connectTypeUSB}), "\n")
	if strings.Contains(localEnv, remoteBridgeSocket) || strings.Contains(localEnv, netmuxdAddr) {
		t.Fatalf("本地 USB 设备不应覆盖 socket: %s", localEnv)
	}

	wifiEnv := strings.Join(app.backupCommandEnv(&device{UDID: "u", Connection: connectTypeNetwork}), "\n")
	if !strings.Contains(wifiEnv, "USBMUXD_SOCKET_ADDRESS="+netmuxdAddr) {
		t.Fatalf("Wi-Fi 设备应注入 netmuxd: %s", wifiEnv)
	}

	// 远端标记优先于网络判断（同一设备不可能同时是两者，但顺序要确定）。
	bothEnv := strings.Join(app.backupCommandEnv(&device{UDID: "u", Connection: connectTypeNetwork, RemoteConnection: true}), "\n")
	if !strings.Contains(bothEnv, "UNIX:"+remoteBridgeSocket) {
		t.Fatalf("远端标记应优先: %s", bothEnv)
	}
}

// TestWriteLockdownRecord 记录以 0600 原子写入，内容与输入一致。
func TestWriteLockdownRecord(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "AAAA1111BBBB2222CCCC3333.plist")
	payload := []byte("<plist>record</plist>")
	if err := writeLockdownRecord(path, payload); err != nil {
		t.Fatalf("writeLockdownRecord: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != string(payload) {
		t.Fatalf("内容不一致: %v %q", err, got)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("权限应为 0600, got %o", info.Mode().Perm())
	}
	if _, err := os.Stat(path + ".tmp"); err == nil {
		t.Fatal("临时文件未清理")
	}
}

// TestHandleAssistantControlMessageInstallsRecord 控制通道回传的记录被写入 lockdown。
func TestHandleAssistantControlMessageInstallsRecord(t *testing.T) {
	app := newAssistantTestApplication(t)
	dir := t.TempDir()
	app.lockdownDir = dir

	payload := base64.StdEncoding.EncodeToString([]byte("<plist>ok</plist>"))
	msg, _ := json.Marshal(map[string]string{
		"op": "pair-record", "udid": "AAAA1111BBBB2222CCCC3333", "plist": payload,
	})
	app.handleAssistantControlMessage(msg)

	got, err := os.ReadFile(filepath.Join(dir, "AAAA1111BBBB2222CCCC3333.plist"))
	if err != nil || string(got) != "<plist>ok</plist>" {
		t.Fatalf("记录未写入: %v %q", err, got)
	}

	// 非法 UDID 必须拒绝（防路径穿越）。
	bad, _ := json.Marshal(map[string]string{"op": "pair-record", "udid": "../../etc/passwd", "plist": payload})
	app.handleAssistantControlMessage(bad)
	if _, err := os.Stat(filepath.Join(dir, "..", "..", "etc", "passwd")); err == nil {
		t.Fatal("非法 UDID 不应写文件")
	}
}

// TestScheduleRemotePairingRetriesUnknownState presence 扫描成功后应补配对校验：
// 隧道刚连上时首次扫描常失败，单次触发会让设备永久停在 unknown。
func TestScheduleRemotePairingRetriesUnknownState(t *testing.T) {
	app := newAssistantTestApplication(t)
	app.mu.Lock()
	app.devices["AAAA1111BBBB2222CCCC3333"] = &device{
		UDID: "AAAA1111BBBB2222CCCC3333", Connection: connectTypeUSB,
		IsOnline: true, RemoteConnection: true,
	}
	app.deviceOperationStates["AAAA1111BBBB2222CCCC3333"] = deviceOperationState{PairingState: pairingStateUnknown}
	app.mu.Unlock()

	done := make(chan struct{}, 1)
	go func() {
		app.scheduleRemotePairing()
		// 等待去重锁释放（后台补校验结束）后确认状态已离开 unknown。
		app.remotePairingMu.Lock()
		app.remotePairingMu.Unlock()
		done <- struct{}{}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("补配对校验未完成")
	}
	app.mu.RLock()
	state := app.deviceOperationStates["AAAA1111BBBB2222CCCC3333"].PairingState
	app.mu.RUnlock()
	if state == pairingStateUnknown || state == "" {
		t.Fatalf("配对状态仍为 unknown: %q", state)
	}
}
