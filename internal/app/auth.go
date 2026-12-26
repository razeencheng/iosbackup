package app

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"iosbackup/internal/persistence"
)

const (
	authCredentialsSchemaVersion = 1
	authSessionCookieName        = "iosbk_session"
	authSessionLifetime          = 12 * time.Hour
	maxAuthSessions              = 128
	basicAuthUsername            = "iosbackup"
)

type authManager struct {
	enabled      bool
	usernameHash [32]byte
	passwordHash [32]byte
	sessionMu    sync.Mutex
	sessions     map[[32]byte]time.Time

	deviceFlushMu         sync.Mutex
	deviceMu              sync.Mutex
	deviceEnabled         bool
	deviceDays            int
	devicePath            string
	devices               map[string]trustedDevice
	deviceDirty           bool
	deviceVersion         uint64
	deviceFlushedAt       time.Time
	deviceFlushRetryAfter time.Time

	now         func() time.Time
	rateLimiter *authRateLimiter
}

func newBootstrapAuthManager(cfg runtimeConfig) *authManager {
	manager := &authManager{
		enabled:     cfg.AuthEnabled,
		sessions:    make(map[[32]byte]time.Time),
		now:         time.Now,
		rateLimiter: newAuthRateLimiter(time.Now),
	}
	manager.usernameHash = sha256.Sum256([]byte(basicAuthUsername))
	return manager
}

func (a *authManager) nowTime() time.Time {
	if a == nil || a.now == nil {
		return time.Now()
	}
	return a.now()
}

func (a *authManager) setClock(now func() time.Time) {
	if a == nil {
		return
	}
	if now == nil {
		now = time.Now
	}
	a.now = now
	if a.rateLimiter != nil {
		a.rateLimiter.now = now
	}
}

type authCredentialsFile struct {
	SchemaVersion  int    `json:"schema_version"`
	PasswordSHA256 string `json:"password_sha256"`
}

func newAuthManager(cfg runtimeConfig, paths appPaths) (*authManager, string, error) {
	manager := newBootstrapAuthManager(cfg)
	if !cfg.AuthEnabled {
		manager.initDeviceStore(cfg.TrustDeviceEnabled, cfg.TrustDeviceDays, paths.TrustedDevicesFile)
		return manager, "", nil
	}
	if err := persistence.EnsurePrivateDirectory(paths.ConfigsRoot); err != nil {
		return nil, "", err
	}
	passwordHash, generated, err := resolveAuthPasswordHash(cfg, paths)
	if err != nil {
		return nil, "", err
	}
	manager.passwordHash = passwordHash
	manager.initDeviceStore(cfg.TrustDeviceEnabled, cfg.TrustDeviceDays, paths.TrustedDevicesFile)
	return manager, generated, nil
}

func resolveAuthPasswordHash(cfg runtimeConfig, paths appPaths) ([32]byte, string, error) {
	if cfg.AdminPasswordFile != "" {
		password, err := readAdminPassword(cfg.AdminPasswordFile, false)
		if err != nil {
			return [32]byte{}, "", err
		}
		return sha256.Sum256([]byte(password)), "", nil
	}
	digest, err := readAuthDigest(paths.AuthCredentialsFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return [32]byte{}, "", err
	}
	hasDigest := err == nil
	password, err := readAdminPassword(paths.AdminPasswordFile, true)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return [32]byte{}, "", err
	}
	if hasDigest {
		if err == nil && !constantDigestEqual(sha256.Sum256([]byte(password)), digest) {
			return [32]byte{}, "", errors.New("default administrator password file does not match the existing authentication digest; restore the original file or explicitly configure IOSBK_ADMIN_PASSWORD_FILE")
		}
		return digest, "", nil
	}
	generated := ""
	if errors.Is(err, os.ErrNotExist) {
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			return [32]byte{}, "", fmt.Errorf("generate administrator password: %w", err)
		}
		candidate := base64.RawURLEncoding.EncodeToString(raw)
		created, err := persistence.CreatePrivateFile(paths.AdminPasswordFile, []byte(candidate+"\n"))
		if err != nil {
			return [32]byte{}, "", fmt.Errorf("save administrator password: %w", err)
		}
		if created {
			generated = candidate
		}
		// 始终读取已发布的赢家；不会读取另一个实例尚未写完的临时文件。
		password, err = readAdminPassword(paths.AdminPasswordFile, true)
		if err != nil {
			return [32]byte{}, "", err
		}
	}
	passwordHash := sha256.Sum256([]byte(password))
	stored := authCredentialsFile{SchemaVersion: authCredentialsSchemaVersion, PasswordSHA256: hex.EncodeToString(passwordHash[:])}
	encoded, err := json.MarshalIndent(stored, "", "  ")
	if err != nil {
		return [32]byte{}, "", err
	}
	if _, err := persistence.CreatePrivateFile(paths.AuthCredentialsFile, encoded); err != nil {
		return [32]byte{}, "", fmt.Errorf("save authentication credentials: %w", err)
	}
	digest, err = readAuthDigest(paths.AuthCredentialsFile)
	if err != nil {
		return [32]byte{}, "", err
	}
	if !constantDigestEqual(digest, passwordHash) {
		return [32]byte{}, "", errors.New("default administrator password file does not match the existing authentication digest")
	}
	return passwordHash, generated, nil
}

// constantDigestEqual 以恒定时间比较两个 SHA-256 摘要，与同包其他凭据校验路径保持一致，
// 避免直接比较引入可被误复制到在线认证路径的例外。
func constantDigestEqual(left, right [32]byte) bool {
	return subtle.ConstantTimeCompare(left[:], right[:]) == 1
}

func readAdminPassword(path string, private bool) (string, error) {
	data, err := persistence.ReadSecretFile(path, 64<<10, private)
	if err != nil {
		return "", fmt.Errorf("read administrator password file: %w", err)
	}
	password := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	if len(password) < 24 {
		return "", errors.New("administrator password file must provide a high-entropy password of at least 24 characters")
	}
	if len(password) > maxAuthCredentialBytes {
		return "", fmt.Errorf("administrator password file must not exceed %d bytes", maxAuthCredentialBytes)
	}
	return password, nil
}

func readAuthDigest(path string) ([32]byte, error) {
	var result [32]byte
	data, err := persistence.ReadSecretFile(path, 4<<10, true)
	if err != nil {
		return result, fmt.Errorf("read authentication credentials: %w", err)
	}
	var stored authCredentialsFile
	if err := decodeStrictJSON(data, &stored); err != nil {
		return result, fmt.Errorf("parse authentication credentials: %w", err)
	}
	if stored.SchemaVersion != authCredentialsSchemaVersion {
		return result, fmt.Errorf("unsupported authentication credentials schema_version: %d", stored.SchemaVersion)
	}
	digest, err := hex.DecodeString(stored.PasswordSHA256)
	if err != nil || len(digest) != sha256.Size {
		return result, errors.New("invalid authentication credentials digest")
	}
	copy(result[:], digest)
	return result, nil
}

func (a *authManager) Enabled() bool { return a != nil && a.enabled }

func (a *authManager) Authenticate(username, password string) bool {
	if !a.Enabled() {
		return true
	}
	usernameHash := sha256.Sum256([]byte(username))
	usernameOK := subtle.ConstantTimeCompare(usernameHash[:], a.usernameHash[:])
	passwordHash := sha256.Sum256([]byte(password))
	passwordOK := subtle.ConstantTimeCompare(passwordHash[:], a.passwordHash[:])
	return usernameOK&passwordOK == 1
}

func (a *authManager) AuthenticatePassword(password string) bool {
	if !a.Enabled() {
		return true
	}
	passwordHash := sha256.Sum256([]byte(password))
	return constantDigestEqual(passwordHash, a.passwordHash)
}

func (a *authManager) createSession(now time.Time) (string, error) {
	if !a.Enabled() {
		return "", errors.New("authentication is disabled")
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate login session: %w", err)
	}
	key := sha256.Sum256(raw)
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	if a.sessions == nil {
		a.sessions = make(map[[32]byte]time.Time)
	}
	for existing, expires := range a.sessions {
		if !now.Before(expires) {
			delete(a.sessions, existing)
		}
	}
	if len(a.sessions) >= maxAuthSessions {
		var oldestKey [32]byte
		var oldestExpiry time.Time
		for existing, expires := range a.sessions {
			if oldestExpiry.IsZero() || expires.Before(oldestExpiry) {
				oldestKey, oldestExpiry = existing, expires
			}
		}
		delete(a.sessions, oldestKey)
	}
	a.sessions[key] = now.Add(authSessionLifetime)
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func sessionKey(token string) ([32]byte, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(raw) != 32 {
		return [32]byte{}, false
	}
	return sha256.Sum256(raw), true
}

func (a *authManager) validateSession(token string, now time.Time) bool {
	if !a.Enabled() {
		return true
	}
	key, ok := sessionKey(token)
	if !ok {
		return false
	}
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	expires, exists := a.sessions[key]
	if !exists {
		return false
	}
	if !now.Before(expires) {
		delete(a.sessions, key)
		return false
	}
	return true
}

func (a *authManager) revokeSession(token string) {
	key, ok := sessionKey(token)
	if !ok || a == nil {
		return
	}
	a.sessionMu.Lock()
	delete(a.sessions, key)
	a.sessionMu.Unlock()
}

type csrfManager struct {
	token string
}

type csrfSecretFile struct {
	SchemaVersion int    `json:"schema_version"`
	Secret        string `json:"secret"`
}

func newCSRFManager(path string) (*csrfManager, error) {
	data, err := persistence.ReadSecretFile(path, 4<<10, true)
	if errors.Is(err, os.ErrNotExist) {
		secret := make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return nil, err
		}
		stored := csrfSecretFile{SchemaVersion: 1, Secret: base64.RawURLEncoding.EncodeToString(secret)}
		encoded, marshalErr := json.MarshalIndent(stored, "", "  ")
		if marshalErr != nil {
			return nil, marshalErr
		}
		if _, err := persistence.CreatePrivateFile(path, encoded); err != nil {
			return nil, err
		}
		data, err = persistence.ReadSecretFile(path, 4<<10, true)
	}
	if err != nil {
		return nil, err
	}
	var stored csrfSecretFile
	if err := decodeStrictJSON(data, &stored); err != nil {
		return nil, fmt.Errorf("parse CSRF secret: %w", err)
	}
	if stored.SchemaVersion != 1 {
		return nil, fmt.Errorf("unsupported CSRF schema_version: %d", stored.SchemaVersion)
	}
	secret, err := base64.RawURLEncoding.DecodeString(stored.Secret)
	if err != nil || len(secret) != 32 {
		return nil, errors.New("invalid CSRF secret")
	}
	return csrfManagerFromSecret(secret), nil
}

func newEphemeralCSRFManager() *csrfManager {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		panic(fmt.Sprintf("event=auth.csrf_secret_failed Generate CSRF secret: %v", err))
	}
	return csrfManagerFromSecret(secret)
}

func csrfManagerFromSecret(secret []byte) *csrfManager {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte("iosbackup-browser-csrf-v1"))
	return &csrfManager{token: base64.RawURLEncoding.EncodeToString(mac.Sum(nil))}
}

func (c *csrfManager) Token() string {
	if c == nil {
		return ""
	}
	return c.token
}
