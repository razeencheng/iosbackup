package app

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"time"

	"iosbackup/internal/persistence"
)

// 设备信任：一次密码登录后签发长期凭据，避免反复输入 24 位管理员密码。
//
// 设计约束：
//   - 可选能力：只有 IOSBK_TRUST_DEVICE_ENABLED=true 时才生效。默认关闭，关闭时既不
//     读写设备文件，也不下发 cookie，认证行为与引入该能力之前完全一致。
//   - 凭据只放 HttpOnly cookie。Safari 的 ITP 会把脚本写入的 cookie 限制到 7 天，
//     服务端 Set-Cookie 的 HttpOnly cookie 不受该限制，因此不能用 localStorage。
//   - 服务端只保存绑定到当前管理员密码摘要的 HMAC-SHA256 摘要：轮换管理员密码重启后
//     旧受信设备自动失效；文件损坏时降级为“无受信设备”，不阻断启动。
//   - 有效期为“最后使用时间 + N 天”，每次使用滑动续期；落盘按节流窗口与退避策略控制，
//     避免对 NAS 存储造成高频同步写入与锁阻塞。
const (
	authDeviceCookieName    = "iosbk_device"
	authDeviceSchemaVersion = 1
	authDeviceIDBytes       = 8
	authDeviceSecretBytes   = 32
	authDeviceLabelLimit    = 80
	authDeviceTokenLimit    = 128
	maxTrustedDevices       = 32
	authDeviceFlushInterval = 30 * time.Minute
	authDeviceFlushBackoff  = 5 * time.Minute
	authDeviceBindingDomain = "iosbackup-trusted-devices-binding-v1"
	authDeviceSecretDomain  = "iosbackup-trusted-device-v1\x00"
)

type trustedDevice struct {
	ID           string    `json:"id"`
	SecretHash   string    `json:"secret_hmac_sha256"`
	Label        string    `json:"label,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	LastUsedAt   time.Time `json:"last_used_at"`
	secretDigest [32]byte
}

type trustedDeviceFile struct {
	SchemaVersion int             `json:"schema_version"`
	AuthBinding   string          `json:"auth_binding,omitempty"`
	Devices       []trustedDevice `json:"devices"`
}

func (a *authManager) initDeviceStore(enabled bool, days int, path string) {
	a.deviceEnabled = enabled
	a.deviceDays = days
	a.devicePath = path
	a.devices = make(map[string]trustedDevice)
	a.deviceDirty = false
	a.deviceVersion = 0
	a.deviceFlushedAt = time.Time{}
	a.deviceFlushRetryAfter = time.Time{}
	if !a.Enabled() || !enabled || days <= 0 || path == "" {
		return
	}
	if err := a.loadDevices(time.Now()); err != nil {
		// 损坏的设备文件不应把管理员锁在门外：按“无受信设备”继续，只要求重新用密码登录。
		log.Printf("event=auth.devices_load_failed path=%s error=%v", path, err)
	}
}

func (a *authManager) deviceLifetime() time.Duration {
	if !a.deviceEnabled || a.deviceDays <= 0 {
		return 0
	}
	return time.Duration(a.deviceDays) * 24 * time.Hour
}

func (a *authManager) deviceTrustEnabled() bool {
	return a != nil && a.Enabled() && a.deviceEnabled && a.deviceDays > 0 && a.devicePath != ""
}

func (a *authManager) deviceAuthBindingBytes() [32]byte {
	mac := hmac.New(sha256.New, a.passwordHash[:])
	_, _ = mac.Write([]byte(authDeviceBindingDomain))
	var out [32]byte
	copy(out[:], mac.Sum(nil))
	return out
}

func (a *authManager) deviceAuthBinding() string {
	binding := a.deviceAuthBindingBytes()
	return hex.EncodeToString(binding[:])
}

func (a *authManager) deviceSecretDigest(secret string) [32]byte {
	mac := hmac.New(sha256.New, a.passwordHash[:])
	_, _ = mac.Write([]byte(authDeviceSecretDomain))
	_, _ = mac.Write([]byte(secret))
	var out [32]byte
	copy(out[:], mac.Sum(nil))
	return out
}

func (a *authManager) loadDevices(now time.Time) error {
	data, err := persistence.ReadSecretFile(a.devicePath, 1<<20, true)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var stored trustedDeviceFile
	if err := decodeStrictJSON(data, &stored); err != nil {
		return err
	}
	if stored.SchemaVersion != authDeviceSchemaVersion {
		return fmt.Errorf("unsupported trusted device schema_version: %d", stored.SchemaVersion)
	}
	rawBinding, err := hex.DecodeString(stored.AuthBinding)
	if err != nil || len(rawBinding) != sha256.Size {
		log.Printf("event=auth.devices_invalidated reason=password_changed")
		a.devices = make(map[string]trustedDevice)
		return nil
	}
	var storedBinding [32]byte
	copy(storedBinding[:], rawBinding)
	if !constantDigestEqual(storedBinding, a.deviceAuthBindingBytes()) {
		log.Printf("event=auth.devices_invalidated reason=password_changed")
		a.devices = make(map[string]trustedDevice)
		return nil
	}

	lifetime := a.deviceLifetime()
	valid := make([]trustedDevice, 0, len(stored.Devices))
	for _, device := range stored.Devices {
		if !validDeviceID(device.ID) {
			continue
		}
		rawDigest, err := hex.DecodeString(device.SecretHash)
		if err != nil || len(rawDigest) != sha256.Size {
			continue
		}
		copy(device.secretDigest[:], rawDigest)
		if !now.Before(device.LastUsedAt.Add(lifetime)) {
			continue
		}
		valid = append(valid, device)
	}
	if len(valid) > maxTrustedDevices {
		sort.Slice(valid, func(i, j int) bool {
			if valid[i].LastUsedAt.Equal(valid[j].LastUsedAt) {
				return valid[i].ID < valid[j].ID
			}
			return valid[i].LastUsedAt.After(valid[j].LastUsedAt)
		})
		valid = valid[:maxTrustedDevices]
	}
	loaded := make(map[string]trustedDevice, len(valid))
	for _, device := range valid {
		loaded[device.ID] = device
	}
	a.devices = loaded
	return nil
}

// trustDevice 为当前浏览器签发一个新的设备令牌，返回写入 cookie 的明文值。
// 若 replaceToken 对应本机已信任设备且校验通过，则在同一持久化事务中替换旧记录。
func (a *authManager) trustDevice(now time.Time, userAgent string, replaceToken string) (string, error) {
	if !a.deviceTrustEnabled() {
		return "", errors.New("device trust is disabled")
	}
	idRaw := make([]byte, authDeviceIDBytes)
	if _, err := rand.Read(idRaw); err != nil {
		return "", fmt.Errorf("generate device identifier: %w", err)
	}
	secretRaw := make([]byte, authDeviceSecretBytes)
	if _, err := rand.Read(secretRaw); err != nil {
		return "", fmt.Errorf("generate device secret: %w", err)
	}
	id := base64.RawURLEncoding.EncodeToString(idRaw)
	secret := base64.RawURLEncoding.EncodeToString(secretRaw)
	digest := a.deviceSecretDigest(secret)

	var replaceID string
	var replaceDigest [32]byte
	var checkReplace bool
	if replaceToken != "" && len(replaceToken) <= authDeviceTokenLimit {
		if oldID, oldSecret, ok := splitDeviceToken(replaceToken); ok {
			replaceID = oldID
			replaceDigest = a.deviceSecretDigest(oldSecret)
			checkReplace = true
		}
	}

	a.deviceFlushMu.Lock()
	defer a.deviceFlushMu.Unlock()

	a.deviceMu.Lock()
	candidate := cloneDeviceMap(a.devices)
	pruneDeviceMap(candidate, now, a.deviceLifetime())
	if checkReplace {
		if existing, exists := candidate[replaceID]; exists && constantDigestEqual(replaceDigest, existing.secretDigest) {
			delete(candidate, replaceID)
		}
	}
	for len(candidate) >= maxTrustedDevices {
		evictOldestDevice(candidate)
	}
	candidate[id] = trustedDevice{
		ID:           id,
		SecretHash:   hex.EncodeToString(digest[:]),
		Label:        deviceLabel(userAgent),
		CreatedAt:    now,
		LastUsedAt:   now,
		secretDigest: digest,
	}
	encoded, err := encodeTrustedDevices(a.deviceAuthBinding(), candidate)
	a.deviceMu.Unlock()
	if err != nil {
		return "", err
	}
	if err := persistence.WriteFileAtomic(a.devicePath, encoded, 0o600); err != nil {
		return "", err
	}

	a.deviceMu.Lock()
	dirty := mergeRecentLastUsed(candidate, a.devices)
	a.devices = candidate
	a.deviceVersion++
	a.deviceDirty = dirty
	a.deviceFlushedAt = now
	a.deviceFlushRetryAfter = time.Time{}
	a.deviceMu.Unlock()

	return id + "." + secret, nil
}

// validateDevice 校验设备令牌并滑动续期；返回 true 表示该请求可免密通过。
func (a *authManager) validateDevice(token string, now time.Time) bool {
	if !a.deviceTrustEnabled() {
		return false
	}
	if len(token) > authDeviceTokenLimit {
		return false
	}
	id, secret, ok := splitDeviceToken(token)
	if !ok {
		return false
	}
	digest := a.deviceSecretDigest(secret)

	a.deviceMu.Lock()
	device, exists := a.devices[id]
	if !exists || !constantDigestEqual(digest, device.secretDigest) {
		a.deviceMu.Unlock()
		return false
	}
	if !now.Before(device.LastUsedAt.Add(a.deviceLifetime())) {
		delete(a.devices, id)
		a.deviceDirty = true
		a.deviceVersion++
		shouldFlush := a.flushRetryAllowedLocked(now)
		a.deviceMu.Unlock()
		if shouldFlush {
			a.flushDevices(now, true)
		}
		return false
	}
	if now.After(device.LastUsedAt) {
		device.LastUsedAt = now
		a.devices[id] = device
		a.deviceDirty = true
		a.deviceVersion++
	}
	shouldFlush := a.deviceDirty && a.flushDueLocked(now)
	a.deviceMu.Unlock()

	if shouldFlush {
		a.flushDevices(now, false)
	}
	return true
}

// revokeDevice 校验完整设备令牌（ID 与 secret 摘要）并原子持久化撤销结果。
func (a *authManager) revokeDevice(token string, now time.Time) (bool, error) {
	if a == nil || !a.deviceTrustEnabled() {
		return false, nil
	}
	if len(token) > authDeviceTokenLimit {
		return false, nil
	}
	id, secret, ok := splitDeviceToken(token)
	if !ok {
		return false, nil
	}
	digest := a.deviceSecretDigest(secret)

	a.deviceFlushMu.Lock()
	defer a.deviceFlushMu.Unlock()

	a.deviceMu.Lock()
	device, exists := a.devices[id]
	if !exists || !constantDigestEqual(digest, device.secretDigest) {
		a.deviceMu.Unlock()
		return false, nil
	}
	candidate := cloneDeviceMap(a.devices)
	delete(candidate, id)
	encoded, err := encodeTrustedDevices(a.deviceAuthBinding(), candidate)
	a.deviceMu.Unlock()
	if err != nil {
		return false, err
	}
	if err := persistence.WriteFileAtomic(a.devicePath, encoded, 0o600); err != nil {
		return false, err
	}

	a.deviceMu.Lock()
	dirty := mergeRecentLastUsed(candidate, a.devices)
	a.devices = candidate
	a.deviceVersion++
	a.deviceDirty = dirty
	a.deviceFlushedAt = now
	a.deviceFlushRetryAfter = time.Time{}
	a.deviceMu.Unlock()
	return true, nil
}

func (a *authManager) trustedDeviceCount() int {
	if a == nil || !a.deviceTrustEnabled() {
		return 0
	}
	a.deviceMu.Lock()
	defer a.deviceMu.Unlock()
	return len(a.devices)
}

func (a *authManager) flushRetryAllowedLocked(now time.Time) bool {
	return a.deviceFlushRetryAfter.IsZero() || !now.Before(a.deviceFlushRetryAfter)
}

func (a *authManager) flushDueLocked(now time.Time) bool {
	if !a.flushRetryAllowedLocked(now) {
		return false
	}
	return a.deviceFlushedAt.IsZero() || now.Sub(a.deviceFlushedAt) >= authDeviceFlushInterval
}

func (a *authManager) flushDevices(now time.Time, force bool) {
	a.deviceFlushMu.Lock()
	defer a.deviceFlushMu.Unlock()

	a.deviceMu.Lock()
	if !a.deviceDirty || a.devicePath == "" {
		a.deviceMu.Unlock()
		return
	}
	if force {
		if !a.flushRetryAllowedLocked(now) {
			a.deviceMu.Unlock()
			return
		}
	} else if !a.flushDueLocked(now) {
		a.deviceMu.Unlock()
		return
	}
	snapVersion := a.deviceVersion
	encoded, err := encodeTrustedDevices(a.deviceAuthBinding(), a.devices)
	a.deviceMu.Unlock()
	if err != nil {
		a.deviceMu.Lock()
		a.deviceFlushRetryAfter = now.Add(authDeviceFlushBackoff)
		a.deviceMu.Unlock()
		log.Printf("event=auth.devices_flush_failed error=%v", err)
		return
	}
	if err := persistence.WriteFileAtomic(a.devicePath, encoded, 0o600); err != nil {
		a.deviceMu.Lock()
		a.deviceFlushRetryAfter = now.Add(authDeviceFlushBackoff)
		a.deviceMu.Unlock()
		log.Printf("event=auth.devices_flush_failed error=%v", err)
		return
	}
	a.deviceMu.Lock()
	a.deviceFlushedAt = now
	a.deviceFlushRetryAfter = time.Time{}
	if a.deviceVersion == snapVersion {
		a.deviceDirty = false
	}
	a.deviceMu.Unlock()
}

func cloneDeviceMap(src map[string]trustedDevice) map[string]trustedDevice {
	cloned := make(map[string]trustedDevice, len(src))
	for id, device := range src {
		cloned[id] = device
	}
	return cloned
}

func mergeRecentLastUsed(candidate, live map[string]trustedDevice) bool {
	dirty := false
	for id, device := range candidate {
		if current, exists := live[id]; exists && current.LastUsedAt.After(device.LastUsedAt) {
			device.LastUsedAt = current.LastUsedAt
			candidate[id] = device
			dirty = true
		}
	}
	return dirty
}

func pruneDeviceMap(devices map[string]trustedDevice, now time.Time, lifetime time.Duration) {
	for id, device := range devices {
		if !now.Before(device.LastUsedAt.Add(lifetime)) {
			delete(devices, id)
		}
	}
}

func evictOldestDevice(devices map[string]trustedDevice) {
	var oldestID string
	var oldest time.Time
	for id, device := range devices {
		if oldestID == "" || device.LastUsedAt.Before(oldest) || (device.LastUsedAt.Equal(oldest) && id < oldestID) {
			oldestID, oldest = id, device.LastUsedAt
		}
	}
	if oldestID != "" {
		delete(devices, oldestID)
	}
}

func encodeTrustedDevices(authBinding string, devices map[string]trustedDevice) ([]byte, error) {
	list := make([]trustedDevice, 0, len(devices))
	for _, device := range devices {
		list = append(list, device)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].CreatedAt.Equal(list[j].CreatedAt) {
			return list[i].ID < list[j].ID
		}
		return list[i].CreatedAt.Before(list[j].CreatedAt)
	})
	return json.MarshalIndent(trustedDeviceFile{
		SchemaVersion: authDeviceSchemaVersion,
		AuthBinding:   authBinding,
		Devices:       list,
	}, "", "  ")
}

func validDeviceID(id string) bool {
	if id == "" {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(id)
	return err == nil && len(raw) == authDeviceIDBytes && base64.RawURLEncoding.EncodeToString(raw) == id
}

func splitDeviceToken(token string) (string, string, bool) {
	id, secret, found := strings.Cut(token, ".")
	if !found || !validDeviceID(id) || secret == "" {
		return "", "", false
	}
	secretRaw, err := base64.RawURLEncoding.DecodeString(secret)
	if err != nil || len(secretRaw) != authDeviceSecretBytes {
		return "", "", false
	}
	return id, secret, true
}

// deviceLabel 只保留可打印字符并截断，避免把超长或带控制字符的 UA 写进配置文件。
func deviceLabel(userAgent string) string {
	cleaned := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, userAgent)
	cleaned = strings.TrimSpace(cleaned)
	if len(cleaned) <= authDeviceLabelLimit {
		return cleaned
	}
	runes := []rune(cleaned)
	if len(runes) <= authDeviceLabelLimit {
		return cleaned
	}
	return string(runes[:authDeviceLabelLimit])
}
