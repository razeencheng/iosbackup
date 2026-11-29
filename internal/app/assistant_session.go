package app

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // RFC 6455 Sec-WebSocket-Accept 固定要求 SHA-1
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"iosbackup/internal/i18n"
)

// ---- 一次性凭证与隧道：POST /api/assistant/session → 8 位配对码 → 助手 exchange
// 换 token → /assistant/ws 建 wss 隧道 ----
//
// 短码 TTL 10 分钟、单次消费；token 为 HMAC-SHA256，TTL 随会话，仅可用于隧道建立。
// 短码只存哈希，明文仅在创建响应中出现一次。

// createAssistantSession 新建会话，返回 (sessionID, 明文短码)。
func (app *application) createAssistantSession(now time.Time) (string, string, error) {
	if !app.remoteBridgeEnabled() {
		return "", "", errAssistantDisabled
	}
	app.mu.Lock()
	defer app.mu.Unlock()
	m := app.assistantManagerUnsafe()
	m.pruneExpiredUnsafe(now)
	if len(m.sessions) >= assistantMaxActiveSessions {
		return "", "", fmt.Errorf("too many active assistant sessions; retry later")
	}
	idRaw := make([]byte, 16)
	if _, err := rand.Read(idRaw); err != nil {
		return "", "", err
	}
	// 短码：密码学随机源从 32 字符集取样。256 % 32 == 0，取模无偏差。
	codeRaw := make([]byte, assistantCodeLength)
	if _, err := rand.Read(codeRaw); err != nil {
		return "", "", err
	}
	code := make([]byte, assistantCodeLength)
	for i, b := range codeRaw {
		code[i] = assistantCodeAlphabet[int(b)%len(assistantCodeAlphabet)]
	}
	session := &assistantSession{
		ID:        hex.EncodeToString(idRaw),
		CodeHash:  sha256.Sum256(code),
		CreatedAt: now,
		ExpiresAt: now.Add(assistantSessionTTL),
		State:     assistantStateWaiting,
	}
	m.sessions[session.ID] = session
	return session.ID, string(code), nil
}

// exchangeAssistantCode 短码兑换：校验 → 标记已用 → 签发会话 token。
func (app *application) exchangeAssistantCode(code string, now time.Time) (string, string, error) {
	if !app.remoteBridgeEnabled() {
		return "", "", errAssistantDisabled
	}
	app.mu.Lock()
	defer app.mu.Unlock()
	m := app.assistantManagerUnsafe()
	m.pruneExpiredUnsafe(now)
	codeHash := sha256.Sum256([]byte(code))
	for id, session := range m.sessions {
		if subtle.ConstantTimeCompare(session.CodeHash[:], codeHash[:]) != 1 {
			continue
		}
		if now.After(session.ExpiresAt) {
			delete(m.sessions, id)
			return "", "", errAssistantSessionExpired
		}
		if session.CodeUsed {
			return "", "", errAssistantSessionConsumed
		}
		session.CodeUsed = true
		session.State = assistantStateConnected
		token, err := app.signAssistantToken(id, now)
		if err != nil {
			return "", "", err
		}
		session.TokenHash = sha256.Sum256([]byte(token))
		return id, token, nil
	}
	return "", "", errAssistantSessionNotFound
}

// assistantTokenPayload token 结构：base64url(payload).base64url(mac)，无 header 段
// （自研紧凑格式，非标准 JWT；工单表述“换 JWT”指同类一次性令牌，实现取最小依赖）。
func (app *application) signAssistantToken(sessionID string, now time.Time) (string, error) {
	claims := map[string]any{"sid": sessionID, "exp": now.Add(assistantSessionTTL).Unix()}
	raw, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, app.assistantTokenKey())
	mac.Write([]byte(payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

// verifyAssistantToken 校验 token 并返回会话 ID；签名/结构/过期任一失败即拒绝。
func (app *application) verifyAssistantToken(token string, now time.Time) (string, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return "", false
	}
	mac := hmac.New(sha256.New, app.assistantTokenKey())
	mac.Write([]byte(parts[0]))
	expected := mac.Sum(nil)
	given, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || subtle.ConstantTimeCompare(expected, given) != 1 {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", false
	}
	var claims struct {
		SID string `json:"sid"`
		Exp int64  `json:"exp"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil || claims.SID == "" || claims.Exp <= now.Unix() {
		return "", false
	}
	return claims.SID, true
}

// assistantTokenKey token 签名密钥：从 CSRF 持久化秘密派生子密钥，不新增磁盘文件。
// 注意：不得在持有 app.mu 写锁的路径上调用本函数后再加读锁——先取 csrf 再派生。
func (app *application) assistantTokenKey() []byte {
	// csrfManager 在 initializeSecurity 后固定不变，读指针无需 app.mu（避免写锁内 RLock 死锁）。
	csrf := app.csrfManager
	if csrf == nil {
		return make([]byte, 32)
	}
	mac := hmac.New(sha256.New, []byte(csrf.token))
	mac.Write([]byte("iosbackup-assistant-ws-v1"))
	return mac.Sum(nil)
}

// ---- HTTP handlers ----

type assistantSessionResponse struct {
	SessionID string `json:"session_id"`
	Code      string `json:"code"`
	ExpiresAt string `json:"expires_at"`
}

// handleAssistantSessionCreate POST /api/assistant/session
// 登录态 + CSRF（中间件已保证）；返回展示在页面上的短码。
func (app *application) handleAssistantSessionCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, i18n.CSRFRequired)
		return
	}
	if !app.remoteBridgeEnabled() {
		writeError(w, http.StatusForbidden, i18n.AssistantDisabled)
		return
	}
	now := app.nowTime()
	id, code, err := app.createAssistantSession(now)
	if err != nil {
		writeOperationError(w, http.StatusConflict, err, i18n.OperationFailed)
		return
	}
	app.addInfoLog("SYSTEM", "event=assistant.session_created")
	writeJSON(w, http.StatusCreated, assistantSessionResponse{
		SessionID: id,
		Code:      code,
		ExpiresAt: app.inDeploymentTime(now.Add(assistantShortCodeTTL)).Format(time.RFC3339),
	})
}

// handleAssistantSessionStatus GET /api/assistant/session/{id}：点查兜底。
func (app *application) handleAssistantSessionStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	id := extractUDIDFromPath(r.URL.Path, "/api/assistant/session/")
	app.mu.RLock()
	defer app.mu.RUnlock()
	m := app.assistantManagerUnsafe()
	session, ok := m.sessions[id]
	if !ok || app.nowTime().After(session.ExpiresAt) {
		writeError(w, http.StatusNotFound, i18n.NotFound)
		return
	}
	writeJSON(w, http.StatusOK, assistantSessionView(session))
}

// handleAssistantExchange POST /api/assistant/exchange（助手调用，无需登录态；
// 该路由挂在登录中间件之外，见 setupRoutes）。请求体 {"code": "..."}，
// 响应 {"token": "...", "session_id": "..."}。
func (app *application) handleAssistantExchange(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := decodeRequestJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, i18n.InvalidJSON)
		return
	}
	now := app.nowTime()
	sid, token, err := app.exchangeAssistantCode(strings.TrimSpace(body.Code), now)
	if err != nil {
		switch {
		case errors.Is(err, errAssistantDisabled):
			writeError(w, http.StatusForbidden, i18n.AssistantDisabled)
		case errors.Is(err, errAssistantSessionConsumed):
			writeError(w, http.StatusConflict, i18n.AssistantCodeConsumed)
		case errors.Is(err, errAssistantSessionExpired):
			writeError(w, http.StatusGone, i18n.AssistantCodeExpired)
		default:
			writeError(w, http.StatusNotFound, i18n.AssistantCodeInvalid)
		}
		return
	}
	app.addInfoLog("SYSTEM", "event=assistant.code_exchanged")
	writeJSON(w, http.StatusOK, map[string]string{"session_id": sid, "token": token})
}

// assistantSessionView 会话状态视图（不含短码与令牌）。
func assistantSessionView(session *assistantSession) map[string]any {
	return map[string]any{
		"session_id": session.ID,
		"state":      session.State,
		"udid":       session.UDID,
		"error":      session.Error,
	}
}

// assistantStatusSnapshot SSE 快照中的 assistant_session 字段：仅活跃会话可见
// （state/code/udid/error，与前端 IOSBKAssistant.onStatus 契约一致）。
func (app *application) assistantStatusSnapshotUnsafe() map[string]any {
	if !app.remoteBridgeEnabled() {
		return nil
	}
	m := app.assistantManagerUnsafe()
	m.pruneExpiredUnsafe(app.nowTime())
	var active *assistantSession
	for _, session := range m.sessions {
		if active == nil || session.CreatedAt.After(active.CreatedAt) {
			active = session
		}
	}
	if active == nil {
		return nil
	}
	return assistantSessionView(active)
}

// ---- 助手二进制分发：/assistant/download?os=&arch= ----
//
// 镜像内嵌五平台静态二进制（/app/assistant/iosbk-assistant-<os>-<arch>[.exe]），
// 由 NAS 直接分发，不依赖 GitHub Release。登录中间件之外（下载本身不含秘密，
// 配对码才是凭证），但仅在助手启用时可用。

// assistantDownloadDir 助手二进制目录；Dockerfile COPY --from=go-builder /app/assistant/。
const assistantDownloadDir = "/app/assistant"

// assistantDownloadPlatforms 允许的 os/arch 组合（与 Dockerfile 编译矩阵一致）。
var assistantDownloadPlatforms = map[string]bool{
	"windows/amd64": true, "darwin/amd64": true, "darwin/arm64": true,
	"linux/amd64": true, "linux/arm64": true,
}

// handleAssistantDownload GET /assistant/download?os=windows&arch=amd64
// 未指定时按 User-Agent 猜测（Windows → windows/amd64；Mac → darwin/arm64；
// 其余 → linux 按当前 CPU 架构无法得知，默认 amd64）。
func (app *application) handleAssistantDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	if !app.remoteBridgeEnabled() {
		http.NotFound(w, r)
		return
	}
	osName, arch := strings.ToLower(r.URL.Query().Get("os")), strings.ToLower(r.URL.Query().Get("arch"))
	if osName == "" || arch == "" {
		osName, arch = guessAssistantPlatform(r.UserAgent())
	}
	if !assistantDownloadPlatforms[osName+"/"+arch] {
		http.Error(w, "unsupported platform; use ?os=<windows|darwin|linux>&arch=<amd64|arm64>", http.StatusBadRequest)
		return
	}
	name := "iosbk-assistant-" + osName + "-" + arch
	if osName == "windows" {
		name += ".exe"
	}
	path := filepath.Join(assistantDownloadDir, name)
	if _, err := os.Stat(path); err != nil {
		app.addWarnLog("SYSTEM", fmt.Sprintf("event=assistant.download_missing platform=%s/%s", osName, arch))
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// 下载可缓存：二进制随镜像版本变化，但版本由 URL 之外的头/页面感知；
	// 助手每次 install 都重新下载，1 小时缓存足够，避免同版本重复拉取。
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeFile(w, r, path)
}

// guessAssistantPlatform 按 User-Agent 猜测平台；返回值需再经白名单校验。
func guessAssistantPlatform(ua string) (string, string) {
	ua = strings.ToLower(ua)
	switch {
	case strings.Contains(ua, "windows"):
		return "windows", "amd64"
	case strings.Contains(ua, "mac os"), strings.Contains(ua, "macintosh"):
		// 现代Mac均为Apple Silicon；Intel Mac用户请显式 ?arch=amd64。
		return "darwin", "arm64"
	case strings.Contains(ua, "aarch64"), strings.Contains(ua, "arm64"):
		return "linux", "arm64"
	default:
		return "linux", "amd64"
	}
}

// ---- WebSocket 隧道：/assistant/ws（助手经 ?token= 接入；登录中间件之外）----
//
// 使用标准库实现最小 RFC 6455 服务端（项目 CI 强制标准库 only，不引依赖）。
// 帧协议 [magic 0xA7][type:1B][len:4B BE][payload] 承载在 WS 二进制消息内；
// payload 前缀 [streamID:4B BE]，0 为控制流。CLAIM/PING/PONG 走控制流。

type wsConn struct {
	rw  net.Conn
	br  *frameReader // 带缓冲的定长读取器
	wmu sync.Mutex
}

func wsComputeAccept(key string) string {
	// RFC 6455 固定 GUID + SHA-1（协议要求，与安全强度无关）。
	h := sha1.New()
	h.Write([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// wsUpgrade 完成 101 握手；失败时已写 HTTP 错误响应。
func wsUpgrade(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	if strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key")) == "" {
		http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, fmt.Errorf("missing websocket key")
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "websocket upgrade unsupported", http.StatusInternalServerError)
		return nil, fmt.Errorf("hijack unsupported")
	}
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		return nil, err
	}
	// 助手经 wss（反代 TLS 终止后为 ws）；握手响应按 RFC 6455 最小集返回。
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + wsComputeAccept(r.Header.Get("Sec-WebSocket-Key")) + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, err := rw.WriteString(resp); err != nil {
		conn.Close()
		return nil, err
	}
	if err := rw.Flush(); err != nil {
		conn.Close()
		return nil, err
	}
	return &wsConn{rw: conn, br: newFrameReader(rw.Reader)}, nil
}

func (c *wsConn) Close() error { return c.rw.Close() }

// SetReadDeadline 控制读取超时（CLAIM 等待窗口）。
func (c *wsConn) SetReadDeadline(t time.Time) error { return c.rw.SetReadDeadline(t) }

// readMessage 读一条完整消息（首版不支持分片聚合，控制/数据消息均为单帧）。
func (c *wsConn) readMessage() (opcode byte, payload []byte, err error) {
	for {
		var head [2]byte
		if _, err := c.readFull(head[:]); err != nil {
			return 0, nil, err
		}
		opcode = head[0] & 0x0F
		masked := head[1]&0x80 != 0
		length := int64(head[1] & 0x7F)
		switch length {
		case 126:
			var ext [2]byte
			if _, err := c.readFull(ext[:]); err != nil {
				return 0, nil, err
			}
			length = int64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := c.readFull(ext[:]); err != nil {
				return 0, nil, err
			}
			length = int64(binary.BigEndian.Uint64(ext[:]))
		}
		if length > assistantFrameMax {
			return 0, nil, fmt.Errorf("websocket message too large")
		}
		var mask [4]byte
		if masked {
			if _, err := c.readFull(mask[:]); err != nil {
				return 0, nil, err
			}
		}
		payload = make([]byte, length)
		if _, err := c.readFull(payload); err != nil {
			return 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
		switch opcode {
		case 0x8: // close
			return 0x8, payload, nil
		case 0x9: // ping → 自动 pong 后继续读
			if err := c.writeMessage(0xA, payload); err != nil {
				return 0, nil, err
			}
			continue
		case 0x1, 0x2:
			return opcode, payload, nil
		default: // 0xA pong 等忽略
			continue
		}
	}
}

func (c *wsConn) readFull(buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := c.br.Read(buf[total:])
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func (c *wsConn) writeMessage(opcode byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	head := []byte{0x80 | opcode}
	n := len(payload)
	switch {
	case n < 126:
		head = append(head, byte(n))
	case n < 65536:
		head = append(head, 126, byte(n>>8), byte(n))
	default:
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		head = append(head, 127)
		head = append(head, ext[:]...)
	}
	if _, err := c.rw.Write(head); err != nil {
		return err
	}
	_, err := c.rw.Write(payload)
	return err
}

// frameReader 阻塞读包装（保持与 bufio.Reader 解耦，便于测试注入）。
type frameReader struct {
	src interface{ Read([]byte) (int, error) }
}

func newFrameReader(src interface{ Read([]byte) (int, error) }) *frameReader {
	return &frameReader{src: src}
}

func (f *frameReader) Read(buf []byte) (int, error) { return f.src.Read(buf) }

// assistantAppFrame 应用层帧：[magic][type][len:4B BE][payload]。
func assistantAppFrame(t byte, payload []byte) []byte {
	out := make([]byte, 6+len(payload))
	out[0] = assistantFrameMagic
	out[1] = t
	binary.BigEndian.PutUint32(out[2:6], uint32(len(payload)))
	copy(out[6:], payload)
	return out
}

func assistantParseAppFrame(payload []byte) (byte, []byte, error) {
	if len(payload) < 6 || payload[0] != assistantFrameMagic {
		return 0, nil, fmt.Errorf("invalid assistant frame header")
	}
	length := binary.BigEndian.Uint32(payload[2:6])
	if length > assistantFrameMax || int(length) != len(payload)-6 {
		return 0, nil, fmt.Errorf("invalid assistant frame length")
	}
	return payload[1], payload[6:], nil
}

// wsReadAppFrame 读一条 WS 消息并解析应用帧；ping/pong 控制消息自动应答。
func (c *wsConn) wsReadAppFrame() (byte, []byte, error) {
	for {
		opcode, payload, err := c.readMessage()
		if err != nil {
			return 0, nil, err
		}
		if opcode == 0x8 {
			return 0, nil, errAssistantTunnelClosed
		}
		t, body, err := assistantParseAppFrame(payload)
		if err != nil {
			return 0, nil, err
		}
		if t == assistantFramePing {
			_ = c.wsWriteAppFrame(assistantFramePong, body)
			continue
		}
		return t, body, nil
	}
}

func (c *wsConn) wsWriteAppFrame(t byte, body []byte) error {
	return c.writeMessage(0x2, assistantAppFrame(t, body))
}

var errAssistantTunnelClosed = errors.New("assistant tunnel closed by peer")

// handleAssistantWS GET /assistant/ws?token=...
func (app *application) handleAssistantWS(w http.ResponseWriter, r *http.Request) {
	if !app.remoteBridgeEnabled() {
		writeError(w, http.StatusForbidden, i18n.AssistantDisabled)
		return
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		writeError(w, http.StatusBadRequest, i18n.InvalidRequest)
		return
	}
	now := app.nowTime()
	sid, ok := app.verifyAssistantToken(r.URL.Query().Get("token"), now)
	if !ok {
		writeError(w, http.StatusUnauthorized, i18n.Unauthenticated)
		return
	}
	app.mu.Lock()
	m := app.assistantManagerUnsafe()
	session := m.sessions[sid]
	if session == nil || !session.CodeUsed || now.After(session.ExpiresAt) {
		app.mu.Unlock()
		writeError(w, http.StatusUnauthorized, i18n.Unauthenticated)
		return
	}
	if m.bridge != nil {
		// 单隧道：已有一个助手接入时拒绝第二连接。
		app.mu.Unlock()
		writeError(w, http.StatusConflict, i18n.Busy)
		return
	}
	conn, err := wsUpgrade(w, r)
	if err != nil {
		m := app.assistantManagerUnsafe()
		_ = m
		app.mu.Unlock()
		return
	}
	bridge := newRemoteMuxBridge(remoteBridgeSocket)
	m.bridge = bridge
	m.bridgeSID = sid
	m.tunnel = conn
	session.State = assistantStateConnected
	app.mu.Unlock()
	app.addInfoLog("SYSTEM", "event=assistant.tunnel_connected")
	defer func() {
		conn.Close()
		app.mu.Lock()
		m := app.assistantManagerUnsafe()
		bridge := m.bridge
		m.bridge = nil
		m.bridgeSID = ""
		m.tunnel = nil
		if session.State == assistantStateConnected {
			session.State = assistantStateFailed
			session.Error = "assistant disconnected before pairing completed"
		}
		app.mu.Unlock()
		if bridge != nil {
			bridge.Close()
		}
		// 隧道结束：允许下次连接重新尝试开启 Wi-Fi 同步、重新请求配对记录。
		app.resetAssistantWiFiSyncAttempts()
		app.mu.Lock()
		app.pairRecordRequested = make(map[string]bool)
		app.mu.Unlock()
		app.broadcastStatus()
	}()

	// CLAIM：助手连接后第一帧必须认领本会话，防令牌/会话错配。
	conn.SetReadDeadline(now.Add(15 * time.Second))
	t, body, err := conn.wsReadAppFrame()
	if err != nil || t != assistantFrameClaim {
		app.addWarnLog("SYSTEM", fmt.Sprintf("event=assistant.claim_failed error=%v", err))
		return
	}
	var claim struct {
		SessionID string `json:"session_id"`
	}
	if json.Unmarshal(body, &claim) != nil || claim.SessionID != sid {
		app.addWarnLog("SYSTEM", "event=assistant.claim_rejected reason=session_mismatch")
		return
	}
	if err := conn.wsWriteAppFrame(assistantFramePong, []byte(`{"ok":true}`)); err != nil {
		return
	}
	app.mu.Lock()
	session.State = assistantStateConnected
	app.mu.Unlock()
	conn.SetReadDeadline(time.Time{})
	app.broadcastStatus()
	// 隧道就绪：起 bridge 伪 socket 并触发一次 remote 枚举。
	if err := bridge.Start(); err != nil {
		app.addErrorLog("SYSTEM", fmt.Sprintf("event=assistant.bridge_start_failed error=%v", err))
		return
	}
	app.remoteBridgeConnected()
	app.runAssistantTunnel(conn, bridge)
}

// remoteBridgeConnected 隧道就绪后登记 remote 后端代次并立即枚举一次。
func (app *application) remoteBridgeConnected() {
	app.mu.Lock()
	s := &app.connectionServices[connectionRemote]
	s.generation++
	s.graceUntil = app.nowTime().Add(connectionStartupGrace)
	s.health = "unknown"
	s.failures = 0
	app.connectionRevision++
	app.requestConnectionRefreshUnsafe()
	app.mu.Unlock()
	go func() {
		app.scanConnection(app.rootCtx, connectionRemote, false)
		app.broadcastStatus()
		// 隧道刚连上：对远端设备跑一次配对校验（否则 PairingState 停在 unknown），
		// 校验通过后由 retryAssistantWiFiSync 补开 Wi-Fi 同步。
		app.requestAssistantPairRecords()
		app.pairRemoteDevices()
		app.retryAssistantWiFiSync()
	}()
}

// runAssistantTunnel WS ↔ bridge 帧转发，直到任一侧关闭。
// 帧流向：NAS→助手 MUX_OPEN/MUX_DATA/MUX_CLOSE；助手→NAS MUX_DATA/MUX_CLOSE。
func (app *application) runAssistantTunnel(conn *wsConn, bridge *remoteMuxBridge) {
	done := make(chan struct{})
	var once sync.Once
	stop := func() { once.Do(func() { close(done) }) }

	// bridge socket 连接事件 → 通知助手建立对应流。
	go func() {
		defer stop()
		for {
			select {
			case <-done:
				return
			case ev := <-bridge.Events():
				var body []byte
				switch ev.Type {
				case bridgeEventOpen:
					body = bridgeStreamBody(ev.StreamID)
					if err := conn.wsWriteAppFrame(assistantFrameMuxOpen, body); err != nil {
						return
					}
				case bridgeEventClose:
					if err := conn.wsWriteAppFrame(assistantFrameMuxClose, bridgeStreamBody(ev.StreamID)); err != nil {
						return
					}
				}
			}
		}
	}()
	// WS → bridge。
	go func() {
		defer stop()
		for {
			t, body, err := conn.wsReadAppFrame()
			if err != nil {
				return
			}
			switch t {
			case assistantFrameMuxData:
				streamID, data, ok := bridgeSplitStream(body)
				if !ok {
					return
				}
				// streamID 0：控制通道（助手回传配对记录等 JSON 指令）。
				if streamID == assistantControlStreamID {
					app.handleAssistantControlMessage(data)
					continue
				}
				if !bridge.WriteData(streamID, data) {
					return
				}
			case assistantFrameMuxClose:
				streamID, _, ok := bridgeSplitStream(body)
				if !ok || !bridge.CloseStream(streamID) {
					return
				}
			default:
				// 未知类型忽略，保持前向兼容。
			}
		}
	}()
	// bridge → WS。
	go func() {
		defer stop()
		for {
			select {
			case <-done:
				return
			case chunk := <-bridge.DataOut():
				body := make([]byte, 4+len(chunk.Data))
				binary.BigEndian.PutUint32(body, chunk.StreamID)
				copy(body[4:], chunk.Data)
				if err := conn.wsWriteAppFrame(assistantFrameMuxData, body); err != nil {
					return
				}
			}
		}
	}()
	<-done
	app.addInfoLog("SYSTEM", "event=assistant.tunnel_closed")
}

func bridgeStreamBody(streamID uint32) []byte {
	body := make([]byte, 4)
	binary.BigEndian.PutUint32(body, streamID)
	return body
}

func bridgeSplitStream(body []byte) (uint32, []byte, bool) {
	if len(body) < 4 {
		return 0, nil, false
	}
	return binary.BigEndian.Uint32(body[:4]), body[4:], true
}

// parseAssistantTokenQuery 供日志与测试解析 token 查询参数（URL 转义安全读取）。
func parseAssistantTokenQuery(rawQuery string) string {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return ""
	}
	return values.Get("token")
}

// ---- 配对记录同步（控制通道 streamID 0）----
//
// 经隧道配对时设备把信任记在物理连接方（助手电脑），NAS 不会自动生成记录，
// 拔线后无法用 Wi-Fi 独立握手。隧道连上后，NAS 请求助手回传本机已有的
// <UDID>.plist，写入自己的 lockdown 目录；证书只认证书本身，不认机器。

const assistantControlStreamID uint32 = 0

// requestAssistantPairRecords 对「远端可见但本机无记录」的设备请求配对记录。
func (app *application) requestAssistantPairRecords() {
	app.mu.Lock()
	if app.pairRecordRequested == nil {
		app.pairRecordRequested = make(map[string]bool)
	}
	app.mu.Unlock()
	app.mu.RLock()
	var missing []string
	for udid, d := range app.devices {
		if d == nil || !d.RemoteConnection || !d.IsOnline {
			continue
		}
		if app.pairRecordRequested[udid] {
			continue
		}
		if _, err := os.Stat(filepath.Join(app.lockdownPath(), udid+".plist")); err != nil {
			app.pairRecordRequested[udid] = true
			missing = append(missing, udid)
		}
	}
	var tunnel *wsConn
	if app.assistant != nil {
		tunnel = app.assistant.tunnel
	}
	app.mu.RUnlock()
	if tunnel == nil || len(missing) == 0 {
		return
	}
	raw, err := json.Marshal(map[string]any{"op": "need-pair-records", "udids": missing})
	if err != nil {
		return
	}
	body := make([]byte, 4+len(raw))
	binary.BigEndian.PutUint32(body, assistantControlStreamID)
	copy(body[4:], raw)
	if err := tunnel.wsWriteAppFrame(assistantFrameMuxData, body); err != nil {
		app.addWarnLog("SYSTEM", fmt.Sprintf("event=assistant.pair_record_request_failed error=%v", err))
		return
	}
	app.addInfoLog("SYSTEM", fmt.Sprintf("event=assistant.pair_record_requested count=%d", len(missing)))
}

// handleAssistantControlMessage 处理助手经控制通道回传的 JSON。
func (app *application) handleAssistantControlMessage(data []byte) {
	var msg struct {
		Op    string `json:"op"`
		UDID  string `json:"udid"`
		Plist string `json:"plist"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		return
	}
	switch msg.Op {
	case "pair-record":
		raw, err := base64.StdEncoding.DecodeString(msg.Plist)
		if err != nil || len(raw) == 0 || !udidPattern.MatchString(msg.UDID) {
			app.addWarnLog("SYSTEM", "event=assistant.pair_record_invalid")
			return
		}
		path := filepath.Join(app.lockdownPath(), msg.UDID+".plist")
		if err := writeLockdownRecord(path, raw); err != nil {
			app.addWarnLog("SYSTEM", fmt.Sprintf("event=assistant.pair_record_write_failed error=%v", err))
			return
		}
		app.addInfoLog(msg.UDID, fmt.Sprintf("event=assistant.pair_record_installed bytes=%d", len(raw)))
		// 记录就位后触发一次枚举/刷新，让 netmuxd 尽快发现该设备。
		app.requestConnectionRefresh()
	case "pair-record-error":
		app.addWarnLog("SYSTEM", fmt.Sprintf("event=assistant.pair_record_unavailable detail=%s", msg.Error))
	}
}

// writeLockdownRecord 原子写入配对记录（0600，与 usbmuxd 期望一致）。
func writeLockdownRecord(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// lockdownPath 返回配对记录目录（测试可注入）。
func (app *application) lockdownPath() string {
	if app.lockdownDir != "" {
		return app.lockdownDir
	}
	return dirLockdown
}
