package app

import (
	"errors"
	"time"
)

// ---- 远程 USB 配对助手（remote-mux-bridge）----
//
// 助手（Windows/macOS/Linux 桌面机）把本机 muxer 通过 wss 反向隧道暴露给 NAS；
// NAS 容器内的 remote-mux-bridge（内置模块，见 remote_mux_bridge.go）在本地伪
// usbmuxd unix socket 上转发 usbmux 协议，Go 侧经 USBMUXD_SOCKET_ADDRESS 指向
// 该伪 socket，以 backend=2 枚举/操作远端 USB 设备。
// 配对在 NAS 视角执行（idevicepair 跑在容器内，走隧道到手机），配对记录落
// 本容器 /var/lib/lockdown，复用既有配对流程，不触碰 SystemConfiguration.plist。

const (
	// connectionRemote 第三连接后端：经隧道的远端 USB 设备。
	connectionRemote = 2

	// remoteBridgeSocket remote-mux-bridge 监听的伪 usbmuxd unix socket。
	remoteBridgeSocket = "/var/run/usbmuxd-remote"

	// assistantSessionTTL 会话有效期：与配对码一致，未使用的会话随码一起过期，
	// 避免反复打开对话框把会话槽占满。
	assistantSessionTTL = 10 * time.Minute

	// assistantShortCodeTTL 配对码有效期（页面上展示给用户输入安装命令）。
	assistantShortCodeTTL = 10 * time.Minute

	// assistantCodeLength 一次性短码长度。熵决定安全性（exchange 端点不限速）：
	// 8 位、32 字符集（去掉 0/O/1/l/I）≈ 40 bit，10 分钟窗口内在线猜测不可行。
	assistantCodeLength = 8

	// assistantCodeAlphabet 短码字符集：大写字母 + 数字，剔除易混字符，便于手输。
	assistantCodeAlphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"

	// assistantMaxActiveSessions 同时允许的助手会话上限；超限拒绝新建。
	assistantMaxActiveSessions = 8

	// assistantFrameMagic 帧协议魔数 [magic 0xA7][type:1B][len:4B BE][payload]。
	assistantFrameMagic = 0xA7

	// assistantFrameMax 帧载荷上限（usbmux 字节流分片与配对记录都远小于此值）。
	assistantFrameMax = 4 << 20
)

// 帧类型：type 0x01-0x06（工单既定协议）。承载在 WebSocket 二进制帧内：
// payload 前缀 [streamID:4B BE]，streamID 0 表示控制流。
const (
	assistantFrameClaim    = 0x01 // 助手 → NAS：建立隧道并认领会话
	assistantFrameMuxData  = 0x02 // 双向：usbmux 协议字节流（隧道透传）
	assistantFrameMuxOpen  = 0x03 // NAS → 助手：远端 muxer 连接建立
	assistantFrameMuxClose = 0x04 // 双向：关闭一条流
	assistantFramePing     = 0x05
	assistantFramePong     = 0x06
)

// assistant 会话状态。
const (
	assistantStateWaiting   = "waiting"   // 已创建，等待助手凭短码兑换
	assistantStateConnected = "connected" // 助手已连接，隧道就绪
	assistantStatePaired    = "paired"    // 配对完成
	assistantStateFailed    = "failed"
)

var (
	errAssistantSessionNotFound = errors.New("assistant session not found")
	errAssistantSessionExpired  = errors.New("assistant session expired")
	errAssistantSessionConsumed = errors.New("assistant session code already consumed")
	errAssistantDisabled        = errors.New("assistant remote pairing is disabled")
	errAssistantTunnelBusy      = errors.New("another assistant tunnel is already connected")
)

// remoteBridgeEnabled 是否启用远程助手链路。
// 显式 IOSBK_ASSISTANT_ENABLED=true 才启用 bridge 与枚举，默认关闭避免破坏现有行为。
func (app *application) remoteBridgeEnabled() bool {
	return app.runtimeConfig.AssistantEnabled
}

// assistantSession 会话生命周期状态（app.mu 保护）。
type assistantSession struct {
	ID        string
	CodeHash  [32]byte // 短码 SHA-256；短码明文只在创建响应中出现一次
	CreatedAt time.Time
	ExpiresAt time.Time
	CodeUsed  bool
	TokenHash [32]byte // 兑换后的 token 哈希；零值表示尚未兑换
	State     string
	UDID      string // 配对完成后回填
	Error     string
}

// assistantManager 管理会话、token 校验与 bridge 隧道生命周期。
type assistantManager struct {
	sessions  map[string]*assistantSession // sessionID → session
	bridge    *remoteMuxBridge             // 隧道就绪后非 nil；WS handler 生命周期管理
	bridgeSID string                       // 当前占用隧道的会话 ID
	tunnel    *wsConn                      // 当前隧道连接（控制通道下发用）
}

// assistantManagerUnsafe 返回（或惰性创建）会话管理器；调用者持有 app.mu。
func (app *application) assistantManagerUnsafe() *assistantManager {
	if app.assistant == nil {
		app.assistant = &assistantManager{sessions: make(map[string]*assistantSession)}
	}
	return app.assistant
}

// remoteDeviceConnected 当前会话是否已建立隧道（伪 socket 可用）。
// 调用者持有 app.mu；remote 后端只有 bridge 就绪时才可枚举。
func (app *application) remoteDeviceConnected() bool {
	return app.assistant != nil && app.assistant.bridge != nil
}

// pruneExpiredUnsafe 清理过期会话；调用者持有 app.mu。
func (m *assistantManager) pruneExpiredUnsafe(now time.Time) {
	for id, session := range m.sessions {
		if now.After(session.ExpiresAt) {
			delete(m.sessions, id)
		}
	}
}

// remoteIdeviceEnvVars 远端 USB 设备命令需注入的环境：
// 伪 socket 由 bridge 监听，idevice* 一律经它收发 usbmux 协议。
// 注意 libusbmuxd 只识别大写 "UNIX:" 前缀（小写会被静默忽略并回落到默认
// /var/run/usbmuxd），见 libusbmuxd.c socket_connect_unix 分支。
func (app *application) remoteIdeviceEnvVars() []string {
	return []string{
		"USBMUXD_SOCKET_ADDRESS=UNIX:" + remoteBridgeSocket,
		"OPENSSL_CONF=" + opensslConfPath,
	}
}
