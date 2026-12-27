package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"iosbackup/internal/autoauth"
	"iosbackup/internal/i18n"
	"iosbackup/internal/netguard"
	"iosbackup/internal/persistence"
	"iosbackup/internal/webhooksig"
)

const (
	autoAuthConfigSchemaVersion = 1
	autoAuthDefaultDelaySec     = 5
	autoAuthMaxDelaySec         = 30
	autoAuthFailureCooldown     = 6 * time.Hour
	autoAuthUnlockTimeout       = 15 * time.Second
	autoAuthMaxTransferConfirms = 3
)

type autoAuthConfigFile struct {
	SchemaVersion int                             `json:"schema_version"`
	Devices       map[string]autoAuthDeviceConfig `json:"devices"`
}

type autoAuthDeviceConfig struct {
	Enabled            bool       `json:"enabled"`
	BindingID          string     `json:"binding_id,omitempty"`
	Receiver           string     `json:"receiver,omitempty"`
	Endpoint           string     `json:"endpoint"`
	TLSMode            string     `json:"tls_mode"`
	SPKISHA256         string     `json:"spki_sha256,omitempty"`
	ReplayMode         string     `json:"replay_mode"`
	DeviceIDHash       string     `json:"device_id_hash"`
	KeyID              string     `json:"key_id"`
	PasscodeMode       string     `json:"passcode_mode,omitempty"`
	AllowInsecureHTTP  bool       `json:"allow_insecure_http,omitempty"`
	AllowedSources     []string   `json:"allowed_sources"`
	PreUnlockDelaySec  int        `json:"pre_unlock_delay_sec"`
	RiskAcknowledgedAt time.Time  `json:"risk_acknowledged_at"`
	HasSecondaryHMAC   bool       `json:"has_secondary_hmac,omitempty"`
	CooldownUntil      *time.Time `json:"cooldown_until,omitempty"`
	FuseLocked         bool       `json:"fuse_locked,omitempty"`
	FuseCount          int        `json:"fuse_count,omitempty"`
	UpdatedAt          time.Time  `json:"updated_at"`
}

type autoAuthProbeTelemetry struct {
	Reachable        bool   `json:"reachable"`
	RTTMs            int64  `json:"rtt_ms"`
	Receiver         string `json:"receiver,omitempty"`
	FirmwareVersion  string `json:"firmware_version,omitempty"`
	BLEBonded        bool   `json:"ble_bonded"`
	BLEConnected     bool   `json:"ble_connected"`
	BLEEncrypted     bool   `json:"ble_encrypted"`
	NVSHMACEncrypted bool   `json:"nvs_hmac_encrypted"`
	ProbedAt         string `json:"probed_at,omitempty"`
}

type autoAuthRuntimeState struct {
	CooldownUntil time.Time
	FuseLocked    bool
	FuseCount     int
	FuseMax       int
	LastProbe     *autoAuthProbeTelemetry
	LastErrorCode string
}

type autoAuthImportRequest struct {
	Bundle            autoauth.PairingBundle `json:"bundle"`
	RiskAcknowledged  bool                   `json:"risk_acknowledged"`
	Enabled           *bool                  `json:"enabled,omitempty"`
	AllowedSources    []string               `json:"allowed_sources,omitempty"`
	PreUnlockDelaySec *int                   `json:"pre_unlock_delay_sec,omitempty"`
	AllowInsecureHTTP bool                   `json:"allow_insecure_http,omitempty"`
}

type autoAuthPatchRequest struct {
	Enabled           *bool    `json:"enabled,omitempty"`
	AllowedSources    []string `json:"allowed_sources,omitempty"`
	PreUnlockDelaySec *int     `json:"pre_unlock_delay_sec,omitempty"`
	AllowInsecureHTTP *bool    `json:"allow_insecure_http,omitempty"`
}

type autoAuthManager struct {
	mu             sync.RWMutex
	path           string
	secrets        secretStore
	allowCIDRs     []netip.Prefix
	now            func() time.Time
	clientFactory  func(autoauth.ClientConfig) (*autoauth.Client, error)
	confirmRetry   time.Duration
	loadErr        error
	configs        map[string]autoAuthDeviceConfig
	runtime        map[string]autoAuthRuntimeState
	bindingCancels map[string]context.CancelFunc
	bindingDone    map[string]chan struct{}
}

func newAutoAuthManager(path string, secrets secretStore, allowCIDRs []netip.Prefix, now func() time.Time) *autoAuthManager {
	if now == nil {
		now = time.Now
	}
	return &autoAuthManager{
		path:           path,
		secrets:        secrets,
		allowCIDRs:     netguard.ClonePrefixes(allowCIDRs),
		now:            now,
		confirmRetry:   time.Second,
		configs:        make(map[string]autoAuthDeviceConfig),
		runtime:        make(map[string]autoAuthRuntimeState),
		bindingCancels: make(map[string]context.CancelFunc),
		bindingDone:    make(map[string]chan struct{}),
	}
}

func (m *autoAuthManager) secretStoreAvailable() bool {
	return m != nil && m.secrets != nil && m.secrets.Available()
}

func (m *autoAuthManager) hasLoadError() bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.loadErr != nil
}

// autoAuthSecretKeys namespaces secrets by bindingID so replacing a binding stages
// fresh keys without touching the live binding until auto_auth_configs.json swaps atomically.
func autoAuthSecretKeys(udid, bindingID string) (shareKey, hmacPrimaryKey, hmacSecondaryKey string) {
	enc := base64.RawURLEncoding.EncodeToString([]byte(udid))
	prefix := "autoauth/" + enc
	if bindingID != "" {
		prefix += "/" + bindingID
	}
	return prefix + "/share_b", prefix + "/hmac_primary", prefix + "/hmac_secondary"
}

func (m *autoAuthManager) cancelInFlightLocked(udid string) {
	if cancel := m.bindingCancels[udid]; cancel != nil {
		cancel()
		delete(m.bindingCancels, udid)
	}
}

func (m *autoAuthManager) closeBindingLifecycleLocked(udid string) {
	m.cancelInFlightLocked(udid)
	if ch := m.bindingDone[udid]; ch != nil {
		close(ch)
		delete(m.bindingDone, udid)
	}
}

func (m *autoAuthManager) bindingDoneLocked(udid string) <-chan struct{} {
	if m.bindingDone == nil {
		m.bindingDone = make(map[string]chan struct{})
	}
	ch := m.bindingDone[udid]
	if ch == nil {
		ch = make(chan struct{})
		m.bindingDone[udid] = ch
	}
	return ch
}

// diskReferencesBinding checks whether auto_auth_configs.json on disk already
// points to bindingID (e.g. after WriteFileAtomic renamed the file but dir sync failed).
func (m *autoAuthManager) diskReferencesBinding(udid, bindingID string) bool {
	if m.path == "" || bindingID == "" {
		return false
	}
	raw, err := os.ReadFile(m.path)
	if err != nil {
		return false
	}
	var file autoAuthConfigFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return false
	}
	cur, ok := file.Devices[udid]
	return ok && cur.BindingID == bindingID
}

func (m *autoAuthManager) deleteSecretsLocked(udid, bindingID string) error {
	if m.secrets == nil || !m.secrets.Available() {
		return nil
	}
	shareKey, hmacKey, hmacSecKey := autoAuthSecretKeys(udid, bindingID)
	for _, k := range []string{shareKey, hmacKey, hmacSecKey} {
		if err := m.secrets.DeleteSecret(k); err != nil && !errors.Is(err, persistence.ErrSecretNotFound) {
			return err
		}
	}
	return nil
}

func (m *autoAuthManager) load() error {
	if m == nil || m.path == "" {
		return nil
	}
	data, err := os.ReadFile(m.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		m.mu.Lock()
		m.loadErr = err
		m.mu.Unlock()
		return err
	}
	var file autoAuthConfigFile
	if err := decodeStrictJSON(data, &file); err != nil {
		err = fmt.Errorf("decode %s: %w", m.path, err)
		m.mu.Lock()
		m.loadErr = err
		m.mu.Unlock()
		return err
	}
	if file.SchemaVersion != autoAuthConfigSchemaVersion {
		err = fmt.Errorf("unsupported auto_auth schema_version %d", file.SchemaVersion)
		m.mu.Lock()
		m.loadErr = err
		m.mu.Unlock()
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loadErr = nil
	m.configs = make(map[string]autoAuthDeviceConfig, len(file.Devices))
	m.runtime = make(map[string]autoAuthRuntimeState, len(file.Devices))
	now := m.now()
	for udid, cfg := range file.Devices {
		m.configs[udid] = cfg
		rt := autoAuthRuntimeState{
			FuseLocked: cfg.FuseLocked,
			FuseCount:  cfg.FuseCount,
			FuseMax:    2,
		}
		if cfg.CooldownUntil != nil && now.Before(*cfg.CooldownUntil) {
			rt.CooldownUntil = *cfg.CooldownUntil
		}
		m.runtime[udid] = rt
	}
	return nil
}

func (m *autoAuthManager) saveLocked() error {
	if m.loadErr != nil {
		return m.loadErr
	}
	if m.path == "" {
		return nil
	}
	file := autoAuthConfigFile{
		SchemaVersion: autoAuthConfigSchemaVersion,
		Devices:       m.configs,
	}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeFileAtomic(m.path, data, 0o600)
}

func (m *autoAuthManager) newClient(cfg autoAuthDeviceConfig, hmacPrimary, hmacSecondary []byte) (*autoauth.Client, error) {
	cc := autoauth.ClientConfig{
		Endpoint:          cfg.Endpoint,
		TLSMode:           cfg.TLSMode,
		SPKISHA256:        cfg.SPKISHA256,
		AllowInsecureHTTP: cfg.AllowInsecureHTTP,
		ReplayMode:        cfg.ReplayMode,
		AllowPrivate:      m.allowCIDRs,
		HMACPrimary:       hmacPrimary,
		HMACSecondary:     hmacSecondary,
		Now:               m.now,
	}
	if m.clientFactory != nil {
		return m.clientFactory(cc)
	}
	return autoauth.NewClient(cc)
}

func normalizeAllowedSources(sources []string) ([]string, error) {
	if len(sources) == 0 {
		return []string{autoauth.SourceAutomatic}, nil
	}
	out := make([]string, 0, len(sources))
	for _, s := range sources {
		switch s {
		case autoauth.SourceAutomatic, autoauth.SourceManual, autoauth.SourceShortcut:
			if !slices.Contains(out, s) {
				out = append(out, s)
			}
		default:
			return nil, i18n.NewError(i18n.AutoAuthInvalidBundle, nil)
		}
	}
	return out, nil
}

func (m *autoAuthManager) importBundle(udid string, req autoAuthImportRequest) (autoAuthDeviceConfig, error) {
	if !m.secretStoreAvailable() || m.hasLoadError() {
		return autoAuthDeviceConfig{}, i18n.NewError(i18n.AutoAuthUnavailable, nil)
	}
	if !req.RiskAcknowledged {
		return autoAuthDeviceConfig{}, i18n.NewError(i18n.AutoAuthRiskAckRequired, nil)
	}
	b := req.Bundle
	if b.SchemaVersion != 1 {
		return autoAuthDeviceConfig{}, i18n.NewError(i18n.AutoAuthInvalidBundle, nil)
	}
	wantHash := autoauth.DeviceIDHash(udid)
	if strings.TrimSpace(b.DeviceIDHash) != wantHash {
		return autoAuthDeviceConfig{}, i18n.NewError(i18n.AutoAuthDeviceMismatch, nil)
	}
	if err := autoauth.ValidateKeyID(b.KeyID); err != nil {
		return autoAuthDeviceConfig{}, i18n.NewError(i18n.AutoAuthInvalidBundle, nil)
	}
	if b.PasscodeMode != "" {
		if err := autoauth.ValidatePasscodeMode(b.PasscodeMode); err != nil {
			return autoAuthDeviceConfig{}, i18n.NewError(i18n.AutoAuthInvalidBundle, nil)
		}
	}
	shareRaw, err := autoauth.ParseShareB(b.ShareB)
	if err != nil {
		return autoAuthDeviceConfig{}, i18n.NewError(i18n.AutoAuthInvalidBundle, nil)
	}
	hmacPrimary, err := webhooksig.ParseSecret(b.HMACSecret)
	if err != nil {
		return autoAuthDeviceConfig{}, i18n.NewError(i18n.AutoAuthInvalidBundle, nil)
	}
	var hmacSecondary []byte
	if strings.TrimSpace(b.HMACSecretSecondary) != "" {
		hmacSecondary, err = webhooksig.ParseSecret(b.HMACSecretSecondary)
		if err != nil {
			return autoAuthDeviceConfig{}, i18n.NewError(i18n.AutoAuthInvalidBundle, nil)
		}
	}

	endpoint := strings.TrimRight(strings.TrimSpace(b.Endpoint), "/")
	tlsMode := strings.TrimSpace(b.TLSMode)
	if tlsMode == "" {
		if strings.HasPrefix(strings.ToLower(endpoint), "http://") {
			tlsMode = autoauth.TLSModeNone
		} else {
			tlsMode = autoauth.TLSModePinnedSPKI
		}
	}
	canonicalSPKI := ""
	if strings.TrimSpace(b.SPKISHA256) != "" {
		pin, err := netguard.ParseSPKIPin(b.SPKISHA256)
		if err != nil {
			return autoAuthDeviceConfig{}, i18n.NewError(i18n.AutoAuthSpkiInvalid, nil)
		}
		canonicalSPKI = netguard.FormatSPKIPin(pin)
	}
	replayMode := strings.TrimSpace(b.ReplayMode)
	if replayMode == "" {
		replayMode = autoauth.ReplayModeChallenge
	}
	sources, err := normalizeAllowedSources(req.AllowedSources)
	if err != nil {
		return autoAuthDeviceConfig{}, err
	}
	delay := autoAuthDefaultDelaySec
	if req.PreUnlockDelaySec != nil {
		if *req.PreUnlockDelaySec < 0 || *req.PreUnlockDelaySec > autoAuthMaxDelaySec {
			return autoAuthDeviceConfig{}, i18n.NewError(i18n.AutoAuthInvalidBundle, nil)
		}
		delay = *req.PreUnlockDelaySec
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	now := m.now()
	bindingID, err := webhooksig.NewMessageID()
	if err != nil {
		bindingID = "bnd_" + strconv.FormatInt(now.UnixNano(), 16)
	}
	cfg := autoAuthDeviceConfig{
		Enabled:            enabled,
		BindingID:          bindingID,
		Receiver:           strings.TrimSpace(b.Receiver),
		Endpoint:           endpoint,
		TLSMode:            tlsMode,
		SPKISHA256:         canonicalSPKI,
		ReplayMode:         replayMode,
		DeviceIDHash:       wantHash,
		KeyID:              b.KeyID,
		PasscodeMode:       b.PasscodeMode,
		AllowInsecureHTTP:  req.AllowInsecureHTTP,
		AllowedSources:     sources,
		PreUnlockDelaySec:  delay,
		RiskAcknowledgedAt: now,
		HasSecondaryHMAC:   len(hmacSecondary) > 0,
		UpdatedAt:          now,
	}

	// Validate client construction (URL, CIDR allowlist, TLS/SPKI, replay mode) before persisting.
	if _, err := m.newClient(cfg, hmacPrimary, hmacSecondary); err != nil {
		if errors.Is(err, netguard.ErrSPKIInvalid) {
			return autoAuthDeviceConfig{}, i18n.NewError(i18n.AutoAuthSpkiInvalid, nil)
		}
		return autoAuthDeviceConfig{}, i18n.NewError(i18n.AutoAuthEndpointDisallowed, nil)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.loadErr != nil {
		return autoAuthDeviceConfig{}, i18n.NewError(i18n.AutoAuthUnavailable, nil)
	}

	// Stage secrets under the new bindingID so the existing binding remains intact until saveLocked succeeds.
	shareKey, hmacKey, hmacSecKey := autoAuthSecretKeys(udid, cfg.BindingID)
	if err := m.secrets.SetSecret(shareKey, base64.StdEncoding.EncodeToString(shareRaw)); err != nil {
		_ = m.deleteSecretsLocked(udid, cfg.BindingID)
		return autoAuthDeviceConfig{}, i18n.NewError(i18n.AutoAuthSaveFailed, nil)
	}
	if err := m.secrets.SetSecret(hmacKey, strings.TrimSpace(b.HMACSecret)); err != nil {
		_ = m.deleteSecretsLocked(udid, cfg.BindingID)
		return autoAuthDeviceConfig{}, i18n.NewError(i18n.AutoAuthSaveFailed, nil)
	}
	if cfg.HasSecondaryHMAC {
		if err := m.secrets.SetSecret(hmacSecKey, strings.TrimSpace(b.HMACSecretSecondary)); err != nil {
			_ = m.deleteSecretsLocked(udid, cfg.BindingID)
			return autoAuthDeviceConfig{}, i18n.NewError(i18n.AutoAuthSaveFailed, nil)
		}
	}

	prev, hadPrev := m.configs[udid]
	if hadPrev {
		// Preserve existing enablement, schedule policy, and active cooldown on config replacement
		// unless the caller explicitly provided overrides.
		if req.Enabled == nil {
			cfg.Enabled = prev.Enabled
		}
		if len(req.AllowedSources) == 0 && len(prev.AllowedSources) > 0 {
			cfg.AllowedSources = append([]string(nil), prev.AllowedSources...)
		}
		if req.PreUnlockDelaySec == nil {
			cfg.PreUnlockDelaySec = prev.PreUnlockDelaySec
		}
		if prev.CooldownUntil != nil && now.Before(*prev.CooldownUntil) {
			t := *prev.CooldownUntil
			cfg.CooldownUntil = &t
		}
	}
	m.configs[udid] = cfg
	if err := m.saveLocked(); err != nil {
		if !m.diskReferencesBinding(udid, cfg.BindingID) {
			if hadPrev {
				m.configs[udid] = prev
			} else {
				delete(m.configs, udid)
			}
			_ = m.deleteSecretsLocked(udid, cfg.BindingID)
		}
		return autoAuthDeviceConfig{}, i18n.NewError(i18n.AutoAuthSaveFailed, nil)
	}
	m.closeBindingLifecycleLocked(udid)
	rt := autoAuthRuntimeState{FuseMax: 2}
	if cfg.CooldownUntil != nil && now.Before(*cfg.CooldownUntil) {
		rt.CooldownUntil = *cfg.CooldownUntil
	}
	m.runtime[udid] = rt
	if hadPrev {
		if err := m.deleteSecretsLocked(udid, prev.BindingID); err != nil {
			log.Printf("event=autoauth.old_secret_cleanup_failed udid=%s binding=%s error=%v", udid, prev.BindingID, err)
		}
	}
	return cfg, nil
}

func (m *autoAuthManager) patchDevice(udid string, req autoAuthPatchRequest) (autoAuthDeviceConfig, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.loadErr != nil {
		return autoAuthDeviceConfig{}, i18n.NewError(i18n.AutoAuthUnavailable, nil)
	}
	cfg, ok := m.configs[udid]
	if !ok {
		return autoAuthDeviceConfig{}, i18n.NewError(i18n.AutoAuthNotConfigured, nil)
	}
	if req.Enabled != nil {
		cfg.Enabled = *req.Enabled
	}
	if req.AllowedSources != nil {
		sources, err := normalizeAllowedSources(req.AllowedSources)
		if err != nil {
			return autoAuthDeviceConfig{}, err
		}
		cfg.AllowedSources = sources
	}
	if req.PreUnlockDelaySec != nil {
		if *req.PreUnlockDelaySec < 0 || *req.PreUnlockDelaySec > autoAuthMaxDelaySec {
			return autoAuthDeviceConfig{}, i18n.NewError(i18n.AutoAuthInvalidBundle, nil)
		}
		cfg.PreUnlockDelaySec = *req.PreUnlockDelaySec
	}
	if req.AllowInsecureHTTP != nil {
		cfg.AllowInsecureHTTP = *req.AllowInsecureHTTP
		policy := netguard.Policy{AllowPrivate: m.allowCIDRs, AllowInsecureHTTP: cfg.AllowInsecureHTTP}
		if _, err := netguard.ValidateURL(cfg.Endpoint, policy); err != nil {
			return autoAuthDeviceConfig{}, i18n.NewError(i18n.AutoAuthEndpointDisallowed, nil)
		}
	}
	cfg.UpdatedAt = m.now()
	prev := m.configs[udid]
	m.configs[udid] = cfg
	if err := m.saveLocked(); err != nil {
		m.configs[udid] = prev
		return autoAuthDeviceConfig{}, i18n.NewError(i18n.AutoAuthSaveFailed, nil)
	}
	if !cfg.Enabled || req.AllowedSources != nil {
		m.cancelInFlightLocked(udid)
	}
	return cfg, nil
}

func (m *autoAuthManager) setCooldownForBinding(udid, bindingID string, until time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg, ok := m.configs[udid]
	if !ok || (bindingID != "" && cfg.BindingID != bindingID) {
		return
	}
	rt := m.runtime[udid]
	rt.CooldownUntil = until
	m.runtime[udid] = rt
	if until.IsZero() {
		cfg.CooldownUntil = nil
	} else {
		t := until.UTC()
		cfg.CooldownUntil = &t
	}
	m.configs[udid] = cfg
	if err := m.saveLocked(); err != nil {
		log.Printf("event=autoauth.cooldown_save_failed udid=%s error=%v", udid, err)
	}
}

func (m *autoAuthManager) clearCooldown(udid string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.loadErr != nil {
		return i18n.NewError(i18n.AutoAuthUnavailable, nil)
	}
	cfg, ok := m.configs[udid]
	if !ok {
		return i18n.NewError(i18n.AutoAuthNotConfigured, nil)
	}
	prev := cfg
	cfg.CooldownUntil = nil
	m.configs[udid] = cfg
	if err := m.saveLocked(); err != nil {
		m.configs[udid] = prev
		return i18n.NewError(i18n.AutoAuthSaveFailed, nil)
	}
	rt := m.runtime[udid]
	rt.CooldownUntil = time.Time{}
	m.runtime[udid] = rt
	return nil
}

func (m *autoAuthManager) revokeDevice(udid string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.loadErr != nil {
		return i18n.NewError(i18n.AutoAuthUnavailable, nil)
	}
	prev, ok := m.configs[udid]
	if !ok {
		return i18n.NewError(i18n.AutoAuthNotConfigured, nil)
	}
	m.closeBindingLifecycleLocked(udid)
	// Delete secrets FIRST (RT-06) so Share_B is never silently left behind.
	if err := m.deleteSecretsLocked(udid, prev.BindingID); err != nil {
		return i18n.NewError(i18n.AutoAuthSaveFailed, nil)
	}
	delete(m.configs, udid)
	if err := m.saveLocked(); err != nil {
		// Keep a disabled entry in memory so DELETE remains retryable until disk removal succeeds.
		prev.Enabled = false
		m.configs[udid] = prev
		return i18n.NewError(i18n.AutoAuthSaveFailed, nil)
	}
	delete(m.runtime, udid)
	return nil
}

func (m *autoAuthManager) loadHMACSecretsLocked(udid, bindingID string, hasSecondary bool) ([]byte, []byte, error) {
	if !m.secretStoreAvailable() {
		return nil, nil, i18n.NewError(i18n.AutoAuthUnavailable, nil)
	}
	_, hmacKey, hmacSecKey := autoAuthSecretKeys(udid, bindingID)
	rawPrimary, err := m.secrets.GetSecret(hmacKey)
	if err != nil {
		return nil, nil, err
	}
	primary, err := webhooksig.ParseSecret(rawPrimary)
	if err != nil {
		return nil, nil, err
	}
	var secondary []byte
	if hasSecondary {
		if rawSec, err := m.secrets.GetSecret(hmacSecKey); err == nil {
			secondary, _ = webhooksig.ParseSecret(rawSec)
		}
	}
	return primary, secondary, nil
}

func (m *autoAuthManager) loadShareBLocked(udid, bindingID string) ([]byte, error) {
	if !m.secretStoreAvailable() {
		return nil, i18n.NewError(i18n.AutoAuthUnavailable, nil)
	}
	shareKey, _, _ := autoAuthSecretKeys(udid, bindingID)
	raw, err := m.secrets.GetSecret(shareKey)
	if err != nil {
		return nil, err
	}
	return autoauth.ParseShareB(raw)
}

// probeDevice calls read-only GET /v1/status (never loads Share_B, never triggers keystrokes).
// It requires matching protocol_version, device_id_hash, and key_id before reporting success.
func (m *autoAuthManager) probeDevice(ctx context.Context, udid string) (*autoAuthProbeTelemetry, error) {
	m.mu.RLock()
	cfg, ok := m.configs[udid]
	if !ok {
		m.mu.RUnlock()
		return nil, i18n.NewError(i18n.AutoAuthNotConfigured, nil)
	}
	primary, secondary, err := m.loadHMACSecretsLocked(udid, cfg.BindingID, cfg.HasSecondaryHMAC)
	m.mu.RUnlock()
	if err != nil {
		return nil, i18n.NewError(i18n.AutoAuthProbeFailed, nil)
	}
	client, err := m.newClient(cfg, primary, secondary)
	if err != nil {
		return nil, i18n.NewError(i18n.AutoAuthProbeFailed, nil)
	}
	start := time.Now()
	st, err := client.Status(ctx)
	rtt := time.Since(start).Milliseconds()
	if err != nil || st == nil || st.ProtocolVersion != autoauth.ProtocolVersion {
		return nil, i18n.NewError(i18n.AutoAuthProbeFailed, nil)
	}

	var matched *autoauth.StatusDevice
	for i := range st.Devices {
		if st.Devices[i].DeviceIDHash == cfg.DeviceIDHash && st.Devices[i].KeyID == cfg.KeyID {
			matched = &st.Devices[i]
			break
		}
	}
	if matched == nil {
		return nil, i18n.NewError(i18n.AutoAuthProbeFailed, nil)
	}

	tele := &autoAuthProbeTelemetry{
		Reachable:        true,
		RTTMs:            rtt,
		Receiver:         st.Receiver,
		FirmwareVersion:  st.FirmwareVersion,
		BLEBonded:        st.BLEBonded,
		BLEConnected:     st.BLEConnected,
		BLEEncrypted:     st.BLEEncrypted,
		NVSHMACEncrypted: st.NVSHMACEncrypted,
		ProbedAt:         m.now().Format(time.RFC3339),
	}
	m.mu.Lock()
	if cur, exists := m.configs[udid]; exists && cur.BindingID == cfg.BindingID {
		rt := m.runtime[udid]
		rt.LastProbe = tele
		rt.LastErrorCode = ""
		rt.FuseCount = matched.FuseCount
		rt.FuseMax = max(matched.FuseMax, 2)
		rt.FuseLocked = matched.FuseLocked
		m.runtime[udid] = rt
		if cur.FuseLocked != matched.FuseLocked || cur.FuseCount != matched.FuseCount {
			cur.FuseLocked = matched.FuseLocked
			cur.FuseCount = matched.FuseCount
			m.configs[udid] = cur
			_ = m.saveLocked()
		}
	}
	m.mu.Unlock()
	return tele, nil
}

// --- Watchdog per-backup-job closure session (RT-01 & RT-02) ---

type autoAuthSession struct {
	app         *application
	udid        string
	deviceName  string
	sessionID   string
	source      string
	authTimeout time.Duration

	mu                   sync.Mutex
	timerActive          bool
	timerGen             uint64
	dispatchStarted      bool
	dispatched           bool
	dispatchedCfg        autoAuthDeviceConfig
	skippedDueToCooldown bool
	terminal             bool
	transferObserved     bool
	confirmInFlight      bool
	confirmSucceeded     bool
	confirmFuseLocked    bool
	confirmAttempts      int
	authCancel           context.CancelFunc
	wg                   sync.WaitGroup
}

func (app *application) newAutoAuthSession(dev *device, sessionID string) *autoAuthSession {
	if app == nil || app.autoAuth == nil || dev == nil {
		return nil
	}
	name := dev.Name
	source := autoauth.SourceManual
	app.mu.RLock()
	if cur := app.devices[dev.UDID]; cur != nil && cur.Name != "" {
		name = cur.Name
	}
	if job := app.backupJobs[dev.UDID]; job != nil && (sessionID == "" || job.id == sessionID) {
		source = job.triggerSource()
	}
	timeout := app.runtimeConfig.BackupAuthorizationTimeout
	app.mu.RUnlock()
	if name == "" {
		name = dev.UDID
	}
	return &autoAuthSession{
		app:         app,
		udid:        dev.UDID,
		deviceName:  name,
		sessionID:   sessionID,
		source:      source,
		authTimeout: timeout,
	}
}

func (s *autoAuthSession) onWaitingAuthorization(parentCtx context.Context) {
	if s == nil {
		return
	}
	m := s.app.autoAuth
	m.mu.RLock()
	loadErr := m.loadErr
	cfg, ok := m.configs[s.udid]
	rt := m.runtime[s.udid]
	m.mu.RUnlock()
	if loadErr != nil || !ok || !cfg.Enabled || !slices.Contains(cfg.AllowedSources, s.source) {
		return
	}
	now := m.now()
	if rt.FuseLocked {
		return
	}
	if !rt.CooldownUntil.IsZero() && now.Before(rt.CooldownUntil) {
		s.mu.Lock()
		s.skippedDueToCooldown = true
		s.mu.Unlock()
		return
	}

	s.mu.Lock()
	if s.terminal || s.timerActive || s.dispatchStarted || s.transferObserved {
		s.mu.Unlock()
		return
	}
	s.timerActive = true
	s.timerGen++
	myGen := s.timerGen
	authCtx, cancelAuth := context.WithCancel(parentCtx)
	s.authCancel = cancelAuth
	s.mu.Unlock()

	expectedBindingID := cfg.BindingID
	delay := time.Duration(cfg.PreUnlockDelaySec) * time.Second
	if s.authTimeout > 0 && delay > s.authTimeout/2 {
		delay = s.authTimeout / 2
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancelAuth()
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-authCtx.Done():
				timer.Stop()
				s.mu.Lock()
				if s.timerGen == myGen {
					s.timerActive = false
				}
				s.mu.Unlock()
				return
			}
		}
		s.mu.Lock()
		if s.timerGen == myGen {
			s.timerActive = false
		}
		if authCtx.Err() != nil || s.terminal || s.transferObserved || s.dispatchStarted {
			s.mu.Unlock()
			return
		}
		s.dispatchStarted = true
		s.mu.Unlock()
		s.dispatchUnlock(authCtx, expectedBindingID)
	}()
}

func (s *autoAuthSession) dispatchUnlock(authCtx context.Context, expectedBindingID string) {
	if authCtx.Err() != nil {
		return
	}
	m := s.app.autoAuth
	// Re-validate current binding, persist pre-emptive cooldown (crash-safe), register cancellation, and load secrets atomically.
	m.mu.Lock()
	loadErr := m.loadErr
	cfg, ok := m.configs[s.udid]
	rt := m.runtime[s.udid]
	now := m.now()
	if loadErr != nil || !ok || cfg.BindingID != expectedBindingID || !cfg.Enabled || !slices.Contains(cfg.AllowedSources, s.source) || rt.FuseLocked {
		m.mu.Unlock()
		return
	}
	if !rt.CooldownUntil.IsZero() && now.Before(rt.CooldownUntil) {
		m.mu.Unlock()
		s.mu.Lock()
		s.skippedDueToCooldown = true
		s.mu.Unlock()
		return
	}
	primary, secondary, err := m.loadHMACSecretsLocked(s.udid, cfg.BindingID, cfg.HasSecondaryHMAC)
	if err != nil {
		m.mu.Unlock()
		log.Printf("event=autoauth.secret_load_failed udid=%s", s.udid)
		return
	}
	shareB, err := m.loadShareBLocked(s.udid, cfg.BindingID)
	if err != nil {
		m.mu.Unlock()
		log.Printf("event=autoauth.share_load_failed udid=%s", s.udid)
		return
	}
	// Persist 6h cooldown BEFORE the unlock call; abort dispatch if disk persistence fails.
	prevCfg := cfg
	prevRT := rt
	preCooldown := now.Add(autoAuthFailureCooldown).UTC()
	rt.CooldownUntil = preCooldown
	cfg.CooldownUntil = &preCooldown
	m.configs[s.udid] = cfg
	if err := m.saveLocked(); err != nil {
		m.configs[s.udid] = prevCfg
		m.runtime[s.udid] = prevRT
		m.mu.Unlock()
		clear(shareB)
		log.Printf("event=autoauth.pre_cooldown_save_failed udid=%s error=%v", s.udid, err)
		return
	}
	m.runtime[s.udid] = rt
	unlockCtx, cancelUnlock := context.WithTimeout(authCtx, autoAuthUnlockTimeout)
	m.cancelInFlightLocked(s.udid)
	m.bindingCancels[s.udid] = cancelUnlock
	m.mu.Unlock()

	defer clear(shareB)
	defer func() {
		cancelUnlock()
		m.mu.Lock()
		delete(m.bindingCancels, s.udid)
		m.mu.Unlock()
	}()

	client, err := m.newClient(cfg, primary, secondary)
	if err != nil {
		m.setCooldownForBinding(s.udid, cfg.BindingID, time.Time{})
		log.Printf("event=autoauth.client_init_failed udid=%s error=%v", s.udid, err)
		return
	}

	resp, err := client.Unlock(unlockCtx, autoauth.UnlockRequest{
		JobID:                   s.sessionID,
		DeviceIDHash:            cfg.DeviceIDHash,
		KeyID:                   cfg.KeyID,
		TriggerMode:             s.source,
		AuthorizationTimeoutSec: int(s.authTimeout.Seconds()),
	}, shareB)

	if err != nil {
		var rErr *autoauth.ReceiverError
		if errors.As(err, &rErr) && !errors.Is(err, autoauth.ErrUnlockUncertain) {
			switch rErr.StatusCode {
			case 423:
				m.mu.Lock()
				if cur, exists := m.configs[s.udid]; exists && cur.BindingID == cfg.BindingID {
					rt := m.runtime[s.udid]
					rt.LastErrorCode = rErr.ErrorCode
					rt.FuseLocked = true
					rt.FuseCount = max(rErr.FuseCount, 2)
					rt.FuseMax = max(rErr.FuseMax, 2)
					rt.CooldownUntil = time.Time{}
					m.runtime[s.udid] = rt
					cur.FuseLocked = true
					cur.FuseCount = rt.FuseCount
					cur.CooldownUntil = nil
					m.configs[s.udid] = cur
					_ = m.saveLocked()
				}
				m.mu.Unlock()
				s.app.notifySystemEvent("auto_auth_fuse_locked", map[string]string{"device_name": s.deviceName, "device_udid": s.udid})
				return
			case 429:
				if rErr.RetryAfter > 0 {
					m.setCooldownForBinding(s.udid, cfg.BindingID, m.now().Add(rErr.RetryAfter))
				} else {
					m.setCooldownForBinding(s.udid, cfg.BindingID, time.Time{})
				}
			default:
				// Definite non-execution rejection (4xx or explicit 502 ble_not_ready): restore cooldown without misreporting unlock sent.
				m.setCooldownForBinding(s.udid, cfg.BindingID, time.Time{})
			}
			log.Printf("event=autoauth.unlock_rejected udid=%s status=%d code=%s", s.udid, rErr.StatusCode, rErr.ErrorCode)
			return
		}
		if !errors.Is(err, autoauth.ErrUnlockUncertain) {
			// Failed or cancelled before writing unlock request: restore cooldown.
			m.setCooldownForBinding(s.udid, cfg.BindingID, time.Time{})
			log.Printf("event=autoauth.unlock_failed udid=%s error=%v", s.udid, err)
			return
		}
	} else if resp != nil {
		fuseMax := max(resp.FuseMax, 2)
		lockedNow := resp.FuseCount >= fuseMax
		m.mu.Lock()
		if cur, exists := m.configs[s.udid]; exists && cur.BindingID == cfg.BindingID {
			rt := m.runtime[s.udid]
			rt.FuseCount = resp.FuseCount
			rt.FuseMax = fuseMax
			rt.LastErrorCode = ""
			if lockedNow {
				rt.FuseLocked = true
			}
			m.runtime[s.udid] = rt
			if cur.FuseCount != rt.FuseCount || cur.FuseLocked != rt.FuseLocked {
				cur.FuseCount = rt.FuseCount
				cur.FuseLocked = rt.FuseLocked
				m.configs[s.udid] = cur
				_ = m.saveLocked()
			}
		}
		m.mu.Unlock()
	}

	s.mu.Lock()
	s.dispatched = true
	s.dispatchedCfg = cfg
	shouldConfirm := s.transferObserved && !s.confirmInFlight && !s.confirmSucceeded && !s.confirmFuseLocked && s.confirmAttempts < autoAuthMaxTransferConfirms
	if shouldConfirm {
		s.confirmInFlight = true
	}
	s.mu.Unlock()
	if shouldConfirm {
		s.sendConfirmed(cfg, autoauth.TriggerTransferStarted, autoAuthMaxTransferConfirms)
	}
}

// onTerminalObserved permanently blocks further unlock dispatch for this backup session
// once terminal completion or failure output has been observed.
func (s *autoAuthSession) onTerminalObserved() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.terminal = true
	cancel := s.authCancel
	if !s.dispatchStarted {
		s.timerActive = false
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// onPhaseLeaveWaitingAuth cancels a pending grace delay or in-flight pre-write unlock request.
func (s *autoAuthSession) onPhaseLeaveWaitingAuth() {
	if s == nil {
		return
	}
	s.mu.Lock()
	cancel := s.authCancel
	if !s.dispatchStarted {
		s.timerActive = false
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// onTransferObserved emits auth.confirmed when verified backup transfer begins.
func (s *autoAuthSession) onTransferObserved() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.transferObserved = true
	cancel := s.authCancel
	shouldConfirm := s.dispatched && !s.confirmInFlight && !s.confirmSucceeded && !s.confirmFuseLocked && s.confirmAttempts < autoAuthMaxTransferConfirms
	cfg := s.dispatchedCfg
	if shouldConfirm {
		s.confirmInFlight = true
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if !shouldConfirm {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.sendConfirmed(cfg, autoauth.TriggerTransferStarted, autoAuthMaxTransferConfirms)
	}()
}

// onBackupCompleted handles zero-delta completion and ensures unconfirmed retries apply protection.
func (s *autoAuthSession) onBackupCompleted() {
	if s == nil {
		return
	}
	s.onPhaseLeaveWaitingAuth()
	s.wg.Wait()
	s.mu.Lock()
	dispatched := s.dispatched
	succeeded := s.confirmSucceeded
	fuseLocked := s.confirmFuseLocked
	cfg := s.dispatchedCfg
	attempts := s.confirmAttempts
	if dispatched && !succeeded && !fuseLocked {
		s.confirmInFlight = true
	}
	s.mu.Unlock()
	if !dispatched || succeeded || fuseLocked {
		return
	}
	maxTries := 3
	if attempts >= autoAuthMaxTransferConfirms {
		maxTries = 1 // one final confirmation attempt at completion after transfer-phase retries failed
	}
	if !s.sendConfirmed(cfg, autoauth.TriggerBackupCompleted, maxTries) {
		s.mu.Lock()
		lockedNow := s.confirmFuseLocked
		s.mu.Unlock()
		if !lockedNow {
			// Backup succeeded, but confirmation did not reach the companion; keep 6h cooldown and send distinct alert.
			s.app.autoAuth.setCooldownForBinding(s.udid, cfg.BindingID, s.app.autoAuth.now().Add(autoAuthFailureCooldown))
			s.app.notifySystemEvent("auto_auth_confirm_failed", map[string]string{"device_name": s.deviceName, "device_udid": s.udid})
		}
	}
}

// onBackupFailed applies the 6h cooldown and notifies the receiver & user on unconfirmed unlock.
func (s *autoAuthSession) onBackupFailed(reason string, deviceLocked bool) {
	if s == nil {
		return
	}
	s.onPhaseLeaveWaitingAuth()
	s.wg.Wait()

	s.mu.Lock()
	unconfirmed := s.dispatched && !s.confirmSucceeded
	cfg := s.dispatchedCfg
	skippedCooldown := s.skippedDueToCooldown
	s.mu.Unlock()

	m := s.app.autoAuth
	if !unconfirmed {
		if !deviceLocked || skippedCooldown {
			return
		}
		m.mu.RLock()
		cur, ok := m.configs[s.udid]
		rt := m.runtime[s.udid]
		now := m.now()
		m.mu.RUnlock()
		if !ok || !cur.Enabled || !slices.Contains(cur.AllowedSources, s.source) {
			return
		}
		if !rt.CooldownUntil.IsZero() && now.Before(rt.CooldownUntil) {
			return
		}
		m.setCooldownForBinding(s.udid, cur.BindingID, now.Add(autoAuthFailureCooldown))
		return
	}

	m.mu.RLock()
	cur, ok := m.configs[s.udid]
	if !ok || cur.BindingID != cfg.BindingID {
		m.mu.RUnlock()
		return
	}
	primary, secondary, err := m.loadHMACSecretsLocked(s.udid, cur.BindingID, cur.HasSecondaryHMAC)
	m.mu.RUnlock()

	m.setCooldownForBinding(s.udid, cfg.BindingID, m.now().Add(autoAuthFailureCooldown))
	s.app.notifySystemEvent("auto_auth_unconfirmed", map[string]string{"device_name": s.deviceName, "device_udid": s.udid})
	if err != nil {
		return
	}
	client, err := m.newClient(cfg, primary, secondary)
	if err != nil {
		return
	}
	parentCtx := s.callbackBaseCtx()
	ctx, cancel := context.WithTimeout(parentCtx, 5*time.Second)
	defer cancel()
	if resp, err := client.Aborted(ctx, autoauth.AbortedRequest{
		JobID:        s.sessionID,
		DeviceIDHash: cfg.DeviceIDHash,
		Reason:       reason,
	}); err == nil && resp != nil {
		m.mu.Lock()
		if latest, exists := m.configs[s.udid]; exists && latest.BindingID == cfg.BindingID {
			rt := m.runtime[s.udid]
			rt.FuseCount = resp.FuseCount
			rt.FuseLocked = resp.FuseLocked
			m.runtime[s.udid] = rt
			if latest.FuseLocked != resp.FuseLocked || latest.FuseCount != resp.FuseCount {
				latest.FuseLocked = resp.FuseLocked
				latest.FuseCount = resp.FuseCount
				m.configs[s.udid] = latest
				_ = m.saveLocked()
			}
		}
		m.mu.Unlock()
		if resp.FuseLocked {
			s.app.notifySystemEvent("auto_auth_fuse_locked", map[string]string{"device_name": s.deviceName, "device_udid": s.udid})
		}
	}
}

func (s *autoAuthSession) callbackBaseCtx() context.Context {
	if s != nil && s.app != nil && s.app.rootCtx != nil {
		return s.app.rootCtx
	}
	return context.Background()
}

func (s *autoAuthSession) sendConfirmed(cfg autoAuthDeviceConfig, trigger string, maxTries int) bool {
	defer func() {
		s.mu.Lock()
		s.confirmInFlight = false
		s.mu.Unlock()
	}()
	m := s.app.autoAuth
	m.mu.Lock()
	cur, ok := m.configs[s.udid]
	if !ok || cur.BindingID != cfg.BindingID {
		m.mu.Unlock()
		return false
	}
	primary, secondary, err := m.loadHMACSecretsLocked(s.udid, cur.BindingID, cur.HasSecondaryHMAC)
	doneCh := m.bindingDoneLocked(s.udid)
	m.mu.Unlock()
	if err != nil {
		return false
	}
	client, err := m.newClient(cfg, primary, secondary)
	if err != nil {
		return false
	}
	baseCtx, cancelBinding := context.WithCancel(s.callbackBaseCtx())
	defer cancelBinding()
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		select {
		case <-doneCh:
			cancelBinding()
		case <-baseCtx.Done():
		case <-stopWatch:
		}
	}()
	for attempt := 0; attempt < maxTries; attempt++ {
		if baseCtx.Err() != nil {
			return false
		}
		m.mu.RLock()
		latestCheck, stillBound := m.configs[s.udid]
		m.mu.RUnlock()
		if !stillBound || latestCheck.BindingID != cfg.BindingID {
			return false
		}
		s.mu.Lock()
		s.confirmAttempts++
		s.mu.Unlock()
		ctx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
		resp, err := client.Confirmed(ctx, autoauth.ConfirmedRequest{
			JobID:        s.sessionID,
			DeviceIDHash: cfg.DeviceIDHash,
			Trigger:      trigger,
		})
		cancel()
		if err == nil {
			if resp != nil && resp.FuseLocked {
				s.mu.Lock()
				s.confirmFuseLocked = true
				s.mu.Unlock()
				m.mu.Lock()
				if latest, exists := m.configs[s.udid]; exists && latest.BindingID == cfg.BindingID {
					rt := m.runtime[s.udid]
					rt.FuseCount = max(resp.FuseCount, 2)
					rt.FuseLocked = true
					m.runtime[s.udid] = rt
					latest.FuseLocked = true
					latest.FuseCount = rt.FuseCount
					m.configs[s.udid] = latest
					_ = m.saveLocked()
				}
				m.mu.Unlock()
				s.app.notifySystemEvent("auto_auth_fuse_locked", map[string]string{"device_name": s.deviceName, "device_udid": s.udid})
				return false
			}
			if resp != nil && resp.FuseCount > 0 {
				// Protocol requires fuse_count == 0 on confirmed reset; keep cooldown protection otherwise.
				m.mu.Lock()
				if latest, exists := m.configs[s.udid]; exists && latest.BindingID == cfg.BindingID {
					rt := m.runtime[s.udid]
					rt.FuseCount = resp.FuseCount
					m.runtime[s.udid] = rt
					latest.FuseCount = resp.FuseCount
					m.configs[s.udid] = latest
					_ = m.saveLocked()
				}
				m.mu.Unlock()
				return false
			}
			s.mu.Lock()
			s.confirmSucceeded = true
			s.mu.Unlock()
			m.mu.Lock()
			if latest, exists := m.configs[s.udid]; exists && latest.BindingID == cfg.BindingID {
				rt := m.runtime[s.udid]
				rt.FuseCount = 0
				rt.FuseLocked = false
				rt.CooldownUntil = time.Time{}
				rt.LastErrorCode = ""
				m.runtime[s.udid] = rt
				if latest.CooldownUntil != nil || latest.FuseLocked || latest.FuseCount != 0 {
					latest.CooldownUntil = nil
					latest.FuseLocked = false
					latest.FuseCount = 0
					m.configs[s.udid] = latest
					_ = m.saveLocked()
				}
			}
			m.mu.Unlock()
			return true
		}
		if attempt+1 < maxTries && m.confirmRetry > 0 {
			timer := time.NewTimer(time.Duration(attempt+1) * m.confirmRetry)
			select {
			case <-timer.C:
			case <-doneCh:
				timer.Stop()
				return false
			case <-baseCtx.Done():
				timer.Stop()
				return false
			}
		}
	}
	return false
}
