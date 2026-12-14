package connector

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	SessionTTL                  = 10 * time.Minute
	CodeLength                  = 8
	CodeAlphabet                = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"
	MaxActiveSessions           = 8
	maxRetainedTerminalSessions = 16
	TokenByteLength             = 32
)

type SessionState string

const (
	StateWaiting   SessionState = "waiting"
	StateConnected SessionState = "connected"
	StatePaired    SessionState = "paired"
	StateFailed    SessionState = "failed"
)

func (s SessionState) Terminal() bool {
	return s == StatePaired || s == StateFailed
}

type PairRecordStatus uint8

const (
	PairRecordIdle PairRecordStatus = iota
	PairRecordPending
	PairRecordInstalled
	PairRecordUnrecoverable
)

var (
	ErrDisabled        = errors.New("connector remote pairing is disabled")
	ErrTooManySessions = errors.New("too many active connector sessions")
	ErrSessionNotFound = errors.New("connector session not found")
	ErrSessionExpired  = errors.New("connector session expired")
	ErrSessionConsumed = errors.New("connector pairing code already used")
	ErrTokenInvalid    = errors.New("connector session token invalid or inactive")
	ErrTunnelBusy      = errors.New("another connector tunnel is already connected")
)

type SessionView struct {
	SessionID     string       `json:"session_id"`
	State         SessionState `json:"state"`
	CodeUsed      bool         `json:"code_used,omitempty"`
	UDID          string       `json:"udid"`
	ExpiresAt     string       `json:"expires_at,omitempty"`
	ErrorCode     string       `json:"error_code,omitempty"`
	ErrorDetail   string       `json:"error_detail,omitempty"`
	WarningCode   string       `json:"warning_code,omitempty"`
	WarningDetail string       `json:"warning_detail,omitempty"`
}

// TunnelInfo 记录当前已连接隧道的客户端标识信息，供控制台展示与手动断开。
type TunnelInfo struct {
	SessionID   string `json:"session_id"`
	Hostname    string `json:"hostname,omitempty"`
	OS          string `json:"os,omitempty"`
	Arch        string `json:"arch,omitempty"`
	Version     string `json:"version,omitempty"`
	RemoteAddr  string `json:"remote_addr,omitempty"`
	ConnectedAt string `json:"connected_at,omitempty"`
}

type sessionRecord struct {
	id            string
	codeHash      [32]byte
	createdAt     time.Time
	expiresAt     time.Time
	codeUsed      bool
	tokenHash     [32]byte
	tokenActive   bool
	state         SessionState
	udid          string
	errorCode     string
	errorDetail   string
	warningCode   string
	warningDetail string
}

func (s *sessionRecord) view() SessionView {
	var expiresAt string
	if !s.expiresAt.IsZero() {
		expiresAt = s.expiresAt.UTC().Format(time.RFC3339)
	}
	return SessionView{
		SessionID:     s.id,
		State:         s.state,
		CodeUsed:      s.codeUsed,
		UDID:          s.udid,
		ExpiresAt:     expiresAt,
		ErrorCode:     s.errorCode,
		ErrorDetail:   s.errorDetail,
		WarningCode:   s.warningCode,
		WarningDetail: s.warningDetail,
	}
}

type pairRecordKey string

func normalizePairRecordKey(udid string) pairRecordKey {
	return pairRecordKey(strings.ToUpper(udid))
}

type pairRecordEntry struct {
	canonicalUDID string
	status        PairRecordStatus
}

type Manager struct {
	mu             sync.Mutex
	sessions       map[string]*sessionRecord
	tunnelReserved bool
	tunnelClosing  bool
	tunnelSID      string
	tunnelInfo     *TunnelInfo
	bridge         *Bridge
	tunnel         *WSConn
	pairRecords    map[pairRecordKey]pairRecordEntry
}

func NewManager() *Manager {
	return &Manager{
		sessions:    make(map[string]*sessionRecord),
		pairRecords: make(map[pairRecordKey]pairRecordEntry),
	}
}

func GeneratePairingCode() (string, error) {
	alphabetLen := len(CodeAlphabet)
	limit := 256 - 256%alphabetLen
	code := make([]byte, 0, CodeLength)
	buf := make([]byte, CodeLength*2)
	for len(code) < CodeLength {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		for _, b := range buf {
			if int(b) >= limit {
				continue
			}
			code = append(code, CodeAlphabet[int(b)%alphabetLen])
			if len(code) == CodeLength {
				break
			}
		}
	}
	return string(code), nil
}

// GenerateSessionToken 生成 256-bit 密码学随机不透明令牌（单次有效，服务端仅存哈希）。
func GenerateSessionToken() (string, error) {
	raw := make([]byte, TokenByteLength)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func (m *Manager) pruneExpiredLocked(now time.Time) {
	for id, session := range m.sessions {
		if id == m.tunnelSID {
			continue
		}
		if now.After(session.expiresAt) {
			delete(m.sessions, id)
		}
	}
}

func (m *Manager) pruneTerminalLocked() {
	for {
		terminalCount := 0
		var oldestID string
		var oldestTime time.Time
		for id, session := range m.sessions {
			if id == m.tunnelSID || !session.state.Terminal() {
				continue
			}
			terminalCount++
			if oldestID == "" || session.createdAt.Before(oldestTime) {
				oldestID = id
				oldestTime = session.createdAt
			}
		}
		if terminalCount <= maxRetainedTerminalSessions || oldestID == "" {
			return
		}
		delete(m.sessions, oldestID)
	}
}

func (m *Manager) CreateSession(now time.Time) (string, string, time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneExpiredLocked(now)
	m.pruneTerminalLocked()
	activePending := 0
	for _, session := range m.sessions {
		if !session.state.Terminal() {
			activePending++
		}
	}
	if activePending >= MaxActiveSessions {
		return "", "", time.Time{}, ErrTooManySessions
	}
	idRaw := make([]byte, 16)
	if _, err := rand.Read(idRaw); err != nil {
		return "", "", time.Time{}, err
	}
	code, err := GeneratePairingCode()
	if err != nil {
		return "", "", time.Time{}, err
	}
	expiresAt := now.Add(SessionTTL)
	session := &sessionRecord{
		id:        hex.EncodeToString(idRaw),
		codeHash:  sha256.Sum256([]byte(code)),
		createdAt: now,
		expiresAt: expiresAt,
		state:     StateWaiting,
	}
	m.sessions[session.id] = session
	return session.id, code, expiresAt, nil
}

// ExchangeCode 校验一次性配对码并签发 256-bit 随机单次令牌。
// 先判断 codeUsed 再判过期，避免活跃长隧道在超过 10 分钟后被误删。
func (m *Manager) ExchangeCode(code string, now time.Time) (string, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	codeHash := sha256.Sum256([]byte(code))
	var matchedID string
	var matched *sessionRecord
	for id, session := range m.sessions {
		if subtle.ConstantTimeCompare(session.codeHash[:], codeHash[:]) == 1 {
			matchedID = id
			matched = session
			break
		}
	}
	if matched == nil {
		m.pruneExpiredLocked(now)
		return "", "", ErrSessionNotFound
	}
	if matched.codeUsed {
		return "", "", ErrSessionConsumed
	}
	if now.After(matched.expiresAt) {
		if matchedID != m.tunnelSID {
			delete(m.sessions, matchedID)
		}
		m.pruneExpiredLocked(now)
		return "", "", ErrSessionExpired
	}
	token, err := GenerateSessionToken()
	if err != nil {
		return "", "", err
	}
	matched.codeUsed = true
	matched.tokenHash = sha256.Sum256([]byte(token))
	matched.tokenActive = true
	m.pruneExpiredLocked(now)
	return matchedID, token, nil
}

// ReserveTunnel 按恒定时间哈希校验单次令牌并占用唯一隧道槽位，不持锁执行 WS 升级 I/O。
func (m *Manager) ReserveTunnel(token string, now time.Time) (string, error) {
	if token == "" {
		return "", ErrTokenInvalid
	}
	tokenHash := sha256.Sum256([]byte(token))
	m.mu.Lock()
	defer m.mu.Unlock()
	var matched *sessionRecord
	for _, session := range m.sessions {
		if !session.codeUsed || !session.tokenActive {
			continue
		}
		if subtle.ConstantTimeCompare(session.tokenHash[:], tokenHash[:]) == 1 {
			matched = session
			break
		}
	}
	if matched == nil || now.After(matched.expiresAt) || matched.state.Terminal() {
		return "", ErrTokenInvalid
	}
	if m.tunnelReserved || m.tunnelClosing || m.bridge != nil {
		return "", ErrTunnelBusy
	}
	matched.tokenActive = false
	m.tunnelReserved = true
	m.tunnelSID = matched.id
	return matched.id, nil
}

func (m *Manager) AbortReservation(sessionID, errCode, errDetail string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tunnelSID == sessionID {
		m.tunnelReserved = false
		m.tunnelClosing = false
		m.tunnelSID = ""
		m.tunnelInfo = nil
	}
	if session := m.sessions[sessionID]; session != nil && !session.state.Terminal() {
		session.state = StateFailed
		session.errorCode = errCode
		session.errorDetail = errDetail
	}
}

func (m *Manager) AttachTunnel(sessionID string, conn *WSConn, bridge *Bridge) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.tunnelReserved || m.tunnelClosing || m.tunnelSID != sessionID {
		return fmt.Errorf("tunnel slot not reserved for session %s", sessionID)
	}
	session := m.sessions[sessionID]
	if session == nil || session.state.Terminal() {
		return ErrTokenInvalid
	}
	m.bridge = bridge
	m.tunnel = conn
	session.state = StateConnected
	m.pairRecords = make(map[pairRecordKey]pairRecordEntry)
	return nil
}

func (m *Manager) SetSessionFailed(sessionID, errCode, errDetail string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if session := m.sessions[sessionID]; session != nil && !session.state.Terminal() {
		session.state = StateFailed
		session.errorCode = errCode
		session.errorDetail = errDetail
	}
}

// FailActiveTunnel 在隧道尚未配对成功但设备配对失败/信任超时时，将当前会话标记为失败并返回
// 需主动关闭的隧道连接，使连接器客户端立即退出并释放唯一槽位，用户点击“重试”生成新配对码时不会遇 409。
func (m *Manager) FailActiveTunnel(errCode, errDetail string) (*WSConn, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tunnelSID == "" || m.bridge == nil {
		return nil, false
	}
	session := m.sessions[m.tunnelSID]
	if session == nil || session.state.Terminal() {
		return nil, false
	}
	session.state = StateFailed
	session.errorCode = errCode
	session.errorDetail = errDetail
	return m.tunnel, true
}

// BeginDetachTunnel 第一阶段断连：立即下线 bridge/tunnel 与会话终态，但保留槽位占用直到旧资源完全清理完毕。
func (m *Manager) BeginDetachTunnel(sessionID, fallbackErrCode, fallbackErrDetail string) *Bridge {
	m.mu.Lock()
	defer m.mu.Unlock()
	var bridge *Bridge
	if m.tunnelSID == sessionID {
		bridge = m.bridge
		m.bridge = nil
		m.tunnel = nil
		m.tunnelInfo = nil
		m.tunnelClosing = true
		m.pairRecords = make(map[pairRecordKey]pairRecordEntry)
	}
	if session := m.sessions[sessionID]; session != nil && !session.state.Terminal() {
		session.state = StateFailed
		session.errorCode = fallbackErrCode
		session.errorDetail = fallbackErrDetail
	}
	return bridge
}

func sanitizeMetaField(s string, maxLen int) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
		if b.Len() >= maxLen {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

// SetTunnelInfo 记录握手成功后的连接器客户端信息（主机名/平台/版本/来源 IP）。
func (m *Manager) SetTunnelInfo(sessionID string, info TunnelInfo) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tunnelSID != sessionID || m.bridge == nil {
		return
	}
	clean := TunnelInfo{
		SessionID:   sessionID,
		Hostname:    sanitizeMetaField(info.Hostname, 64),
		OS:          sanitizeMetaField(info.OS, 24),
		Arch:        sanitizeMetaField(info.Arch, 24),
		Version:     sanitizeMetaField(info.Version, 32),
		RemoteAddr:  sanitizeMetaField(info.RemoteAddr, 64),
		ConnectedAt: sanitizeMetaField(info.ConnectedAt, 40),
	}
	m.tunnelInfo = &clean
}

// ActiveTunnel 返回当前在线隧道的客户端元信息副本；无活跃隧道时返回 nil。
func (m *Manager) ActiveTunnel() *TunnelInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bridge == nil || m.tunnelSID == "" {
		return nil
	}
	if m.tunnelInfo != nil {
		cp := *m.tunnelInfo
		return &cp
	}
	return &TunnelInfo{SessionID: m.tunnelSID}
}

// DisconnectActiveTunnel 返回当前在线隧道连接供调用方主动关闭，不覆盖已配对会话的 paired 终态。
// 若提供非空 expectedSessionID，则仅在当前活跃隧道匹配该会话时返回连接，避免过期页面误断新隧道。
func (m *Manager) DisconnectActiveTunnel(expectedSessionID ...string) (*WSConn, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bridge == nil || m.tunnel == nil {
		return nil, false
	}
	if len(expectedSessionID) > 0 && expectedSessionID[0] != "" && m.tunnelSID != expectedSessionID[0] {
		return nil, false
	}
	return m.tunnel, true
}

// FinishDetachTunnel 第二阶段断连：在旧 Bridge 关闭（删除伪 socket）与应用侧状态清理完毕后释放隧道槽位。
func (m *Manager) FinishDetachTunnel(sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tunnelSID == sessionID {
		m.tunnelReserved = false
		m.tunnelClosing = false
		m.tunnelSID = ""
	}
}

// DetachTunnel 一次性断开并释放槽位（无外部资源收尾时使用）。
func (m *Manager) DetachTunnel(sessionID, fallbackErrCode, fallbackErrDetail string) *Bridge {
	bridge := m.BeginDetachTunnel(sessionID, fallbackErrCode, fallbackErrDetail)
	m.FinishDetachTunnel(sessionID)
	return bridge
}

func (m *Manager) MarkPaired(udid string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	var target *sessionRecord
	if m.tunnelSID != "" {
		if s := m.sessions[m.tunnelSID]; s != nil && s.state == StateConnected {
			target = s
		}
	}
	if target == nil {
		for _, s := range m.sessions {
			if s.codeUsed && s.state == StateConnected {
				if target == nil || s.createdAt.After(target.createdAt) {
					target = s
				}
			}
		}
	}
	if target == nil {
		return false
	}
	target.state = StatePaired
	target.udid = udid
	target.errorCode = ""
	target.errorDetail = ""
	return true
}

func (m *Manager) SetSessionWarning(code, detail string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	var target *sessionRecord
	if m.tunnelSID != "" {
		target = m.sessions[m.tunnelSID]
	}
	if target == nil {
		for _, s := range m.sessions {
			if target == nil || s.createdAt.After(target.createdAt) {
				target = s
			}
		}
	}
	if target == nil {
		return false
	}
	target.warningCode = code
	target.warningDetail = detail
	return true
}

func (m *Manager) ClearSessionWarning(code string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	var target *sessionRecord
	if m.tunnelSID != "" {
		target = m.sessions[m.tunnelSID]
	}
	if target == nil || target.warningCode == "" {
		return false
	}
	if code != "" && target.warningCode != code {
		return false
	}
	target.warningCode = ""
	target.warningDetail = ""
	return true
}

func (m *Manager) GetSession(sessionID string, now time.Time) (SessionView, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	session, ok := m.sessions[sessionID]
	if !ok {
		return SessionView{}, false
	}
	if sessionID != m.tunnelSID && now.After(session.expiresAt) {
		return SessionView{}, false
	}
	return session.view(), true
}

func (m *Manager) Snapshot(now time.Time) *SessionView {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tunnelSID != "" {
		if active := m.sessions[m.tunnelSID]; active != nil {
			view := active.view()
			return &view
		}
	}
	var active *sessionRecord
	for id, session := range m.sessions {
		if id != m.tunnelSID && now.After(session.expiresAt) {
			continue
		}
		if active == nil || session.createdAt.After(active.createdAt) {
			active = session
		}
	}
	if active == nil {
		return nil
	}
	view := active.view()
	return &view
}

func (m *Manager) HasBridge() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bridge != nil
}

func (m *Manager) BeginPairRecordRequest(missingUDIDs []string) ([]string, *WSConn) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tunnel == nil || len(missingUDIDs) == 0 {
		return nil, nil
	}
	var toRequest []string
	for _, udid := range missingUDIDs {
		key := normalizePairRecordKey(udid)
		entry := m.pairRecords[key]
		if entry.status != PairRecordIdle {
			continue
		}
		m.pairRecords[key] = pairRecordEntry{
			canonicalUDID: udid,
			status:        PairRecordPending,
		}
		toRequest = append(toRequest, udid)
	}
	if len(toRequest) == 0 {
		return nil, nil
	}
	return toRequest, m.tunnel
}

func (m *Manager) MatchRequestedPairRecord(udid string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.pairRecords[normalizePairRecordKey(udid)]
	if !ok || entry.status != PairRecordPending {
		return "", false
	}
	return entry.canonicalUDID, true
}

func (m *Manager) MarkPairRecordInstalled(udid string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := normalizePairRecordKey(udid)
	entry := m.pairRecords[key]
	if entry.canonicalUDID == "" {
		entry.canonicalUDID = udid
	}
	entry.status = PairRecordInstalled
	m.pairRecords[key] = entry
}

func (m *Manager) MarkPairRecordRetryable(udids []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, udid := range udids {
		key := normalizePairRecordKey(udid)
		if entry, ok := m.pairRecords[key]; ok && entry.status == PairRecordPending {
			delete(m.pairRecords, key)
		}
	}
}

func (m *Manager) MarkPairRecordUnrecoverable(udids []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(udids) == 0 {
		for key, entry := range m.pairRecords {
			if entry.status == PairRecordPending {
				entry.status = PairRecordUnrecoverable
				m.pairRecords[key] = entry
			}
		}
		return
	}
	for _, udid := range udids {
		key := normalizePairRecordKey(udid)
		entry := m.pairRecords[key]
		if entry.canonicalUDID == "" {
			entry.canonicalUDID = udid
		}
		entry.status = PairRecordUnrecoverable
		m.pairRecords[key] = entry
	}
}
