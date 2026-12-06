package connector

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	SessionTTL        = 10 * time.Minute
	CodeLength        = 8
	CodeAlphabet      = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"
	MaxActiveSessions = 8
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
	UDID          string       `json:"udid"`
	ErrorCode     string       `json:"error_code,omitempty"`
	ErrorDetail   string       `json:"error_detail,omitempty"`
	WarningCode   string       `json:"warning_code,omitempty"`
	WarningDetail string       `json:"warning_detail,omitempty"`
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
	return SessionView{
		SessionID:     s.id,
		State:         s.state,
		UDID:          s.udid,
		ErrorCode:     s.errorCode,
		ErrorDetail:   s.errorDetail,
		WarningCode:   s.warningCode,
		WarningDetail: s.warningDetail,
	}
}

type pairRecordEntry struct {
	canonicalUDID string
	status        PairRecordStatus
}

// Manager owns connector session state, tunnel admission, and pair-record sync
// status under its own mutex so callers never mutate under app.mu.RLock().
type Manager struct {
	mu             sync.Mutex
	sessions       map[string]*sessionRecord
	tunnelReserved bool
	tunnelSID      string
	bridge         *Bridge
	tunnel         *WSConn
	pairRecords    map[string]pairRecordEntry // keyed by upper-case UDID
}

func NewManager() *Manager {
	return &Manager{
		sessions:    make(map[string]*sessionRecord),
		pairRecords: make(map[string]pairRecordEntry),
	}
}

// GeneratePairingCode draws CodeLength symbols from the 31-character alphabet
// using rejection sampling (threshold 248 = 256 - 256%31) to avoid modulo bias.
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

func (m *Manager) CreateSession(now time.Time) (string, string, time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneExpiredLocked(now)
	if len(m.sessions) >= MaxActiveSessions {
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

func (m *Manager) ExchangeCode(code string, now time.Time, signToken func(sessionID string, now time.Time) (string, error)) (string, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneExpiredLocked(now)
	codeHash := sha256.Sum256([]byte(code))
	for id, session := range m.sessions {
		if subtle.ConstantTimeCompare(session.codeHash[:], codeHash[:]) != 1 {
			continue
		}
		if now.After(session.expiresAt) {
			delete(m.sessions, id)
			return "", "", ErrSessionExpired
		}
		if session.codeUsed {
			return "", "", ErrSessionConsumed
		}
		token, err := signToken(id, now)
		if err != nil {
			return "", "", err
		}
		session.codeUsed = true
		session.tokenHash = sha256.Sum256([]byte(token))
		session.tokenActive = true
		return id, token, nil
	}
	return "", "", ErrSessionNotFound
}

// ReserveTunnel validates the one-time token and claims the single tunnel slot
// without holding any lock across the blocking WebSocket upgrade I/O.
func (m *Manager) ReserveTunnel(sessionID, token string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	session := m.sessions[sessionID]
	if session == nil || !session.codeUsed || !session.tokenActive || now.After(session.expiresAt) || session.state.Terminal() {
		return ErrTokenInvalid
	}
	tokenHash := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(session.tokenHash[:], tokenHash[:]) != 1 {
		return ErrTokenInvalid
	}
	if m.tunnelReserved || m.bridge != nil {
		return ErrTunnelBusy
	}
	session.tokenActive = false
	m.tunnelReserved = true
	m.tunnelSID = sessionID
	return nil
}

func (m *Manager) AbortReservation(sessionID, errCode, errDetail string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tunnelSID == sessionID {
		m.tunnelReserved = false
		m.tunnelSID = ""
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
	if !m.tunnelReserved || m.tunnelSID != sessionID {
		return fmt.Errorf("tunnel slot not reserved for session %s", sessionID)
	}
	session := m.sessions[sessionID]
	if session == nil || session.state.Terminal() {
		return ErrTokenInvalid
	}
	m.bridge = bridge
	m.tunnel = conn
	session.state = StateConnected
	m.pairRecords = make(map[string]pairRecordEntry)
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

func (m *Manager) DetachTunnel(sessionID, fallbackErrCode, fallbackErrDetail string) *Bridge {
	m.mu.Lock()
	defer m.mu.Unlock()
	var bridge *Bridge
	if m.tunnelSID == sessionID {
		bridge = m.bridge
		m.bridge = nil
		m.tunnel = nil
		m.tunnelReserved = false
		m.tunnelSID = ""
		m.pairRecords = make(map[string]pairRecordEntry)
	}
	if session := m.sessions[sessionID]; session != nil && !session.state.Terminal() {
		session.state = StateFailed
		session.errorCode = fallbackErrCode
		session.errorDetail = fallbackErrDetail
	}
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

// SetBridgeForTest attaches a bridge directly for offline unit tests that exercise
// remote device scanning without running a WebSocket handshake.
func (m *Manager) SetBridgeForTest(bridge *Bridge) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bridge = bridge
}

func (m *Manager) BeginPairRecordRequest(missingUDIDs []string) ([]string, *WSConn) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tunnel == nil || len(missingUDIDs) == 0 {
		return nil, nil
	}
	var toRequest []string
	for _, udid := range missingUDIDs {
		key := strings.ToUpper(udid)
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
	entry, ok := m.pairRecords[strings.ToUpper(udid)]
	if !ok || entry.status != PairRecordPending {
		return "", false
	}
	return entry.canonicalUDID, true
}

func (m *Manager) MarkPairRecordInstalled(udid string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := strings.ToUpper(udid)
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
		key := strings.ToUpper(udid)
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
		key := strings.ToUpper(udid)
		entry := m.pairRecords[key]
		if entry.canonicalUDID == "" {
			entry.canonicalUDID = udid
		}
		entry.status = PairRecordUnrecoverable
		m.pairRecords[key] = entry
	}
}

func (m *Manager) MarkPendingPairRecordForTest(udid string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pairRecords[strings.ToUpper(udid)] = pairRecordEntry{
		canonicalUDID: udid,
		status:        PairRecordPending,
	}
}
