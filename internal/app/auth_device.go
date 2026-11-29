package app

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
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
// 设计约束（见 contrib/AUTH-UX-design.md）：
//   - 可选能力：只有 IOSBK_TRUST_DEVICE_ENABLED=true 时才生效。默认关闭，关闭时既不
//     读写设备文件，也不下发 cookie，认证行为与引入该能力之前完全一致。
//   - 凭据只放 HttpOnly cookie。Safari 的 ITP 会把脚本写入的 cookie 限制到 7 天，
//     服务端 Set-Cookie 的 HttpOnly cookie 不受该限制，因此不能用 localStorage。
//   - 服务端只保存 secret 的 SHA-256 摘要，文件损坏时降级为“无受信设备”，不阻断启动。
//   - 有效期为“最后使用时间 + N 天”，每次使用滑动续期；落盘按分钟节流，避免写放大。
const (
	authDeviceCookieName    = "iosbk_device"
	authDeviceSchemaVersion = 1
	authDeviceIDBytes       = 8
	authDeviceSecretBytes   = 32
	authDeviceLabelLimit    = 80
	authDeviceTokenLimit    = 128
	maxTrustedDevices       = 32
	authDeviceFlushInterval = time.Minute
)

type trustedDevice struct {
	ID         string    `json:"id"`
	SecretHash string    `json:"secret_sha256"`
	Label      string    `json:"label,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at"`
}

type trustedDeviceFile struct {
	SchemaVersion int             `json:"schema_version"`
	Devices       []trustedDevice `json:"devices"`
}

func (a *authManager) initDeviceStore(enabled bool, days int, path string) {
	a.deviceEnabled = enabled
	a.deviceDays = days
	a.devicePath = path
	a.devices = make(map[string]trustedDevice)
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
	lifetime := a.deviceLifetime()
	for _, device := range stored.Devices {
		if device.ID == "" || device.SecretHash == "" {
			continue
		}
		if !now.Before(device.LastUsedAt.Add(lifetime)) {
			continue
		}
		a.devices[device.ID] = device
	}
	return nil
}

// trustDevice 为当前浏览器签发一个新的设备令牌，返回写入 cookie 的明文值。
func (a *authManager) trustDevice(now time.Time, userAgent string) (string, error) {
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
	digest := sha256.Sum256([]byte(secret))

	a.deviceMu.Lock()
	defer a.deviceMu.Unlock()
	if a.devices == nil {
		a.devices = make(map[string]trustedDevice)
	}
	a.pruneDevicesLocked(now)
	if len(a.devices) >= maxTrustedDevices {
		a.evictOldestDeviceLocked()
	}
	a.devices[id] = trustedDevice{
		ID:         id,
		SecretHash: hex.EncodeToString(digest[:]),
		Label:      deviceLabel(userAgent),
		CreatedAt:  now,
		LastUsedAt: now,
	}
	a.deviceDirty = true
	if err := a.flushDevicesLocked(); err != nil {
		delete(a.devices, id)
		return "", err
	}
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
	digest := sha256.Sum256([]byte(secret))

	a.deviceMu.Lock()
	defer a.deviceMu.Unlock()
	device, exists := a.devices[id]
	if !exists {
		return false
	}
	stored, err := hex.DecodeString(device.SecretHash)
	if err != nil || len(stored) != sha256.Size || subtle.ConstantTimeCompare(digest[:], stored) != 1 {
		return false
	}
	if !now.Before(device.LastUsedAt.Add(a.deviceLifetime())) {
		delete(a.devices, id)
		a.deviceDirty = true
		if err := a.flushDevicesLocked(); err != nil {
			log.Printf("event=auth.devices_flush_failed error=%v", err)
		}
		return false
	}
	device.LastUsedAt = now
	a.devices[id] = device
	a.deviceDirty = true
	if now.Sub(a.deviceFlushedAt) >= authDeviceFlushInterval {
		if err := a.flushDevicesLocked(); err != nil {
			log.Printf("event=auth.devices_flush_failed error=%v", err)
		}
	}
	return true
}

func (a *authManager) revokeDevice(token string) bool {
	if a == nil || !a.deviceTrustEnabled() {
		return false
	}
	id, _, ok := splitDeviceToken(token)
	if !ok {
		return false
	}
	a.deviceMu.Lock()
	defer a.deviceMu.Unlock()
	if _, exists := a.devices[id]; !exists {
		return false
	}
	delete(a.devices, id)
	a.deviceDirty = true
	if err := a.flushDevicesLocked(); err != nil {
		log.Printf("event=auth.devices_flush_failed error=%v", err)
		return false
	}
	return true
}

func (a *authManager) trustedDeviceCount() int {
	if a == nil || !a.deviceTrustEnabled() {
		return 0
	}
	a.deviceMu.Lock()
	defer a.deviceMu.Unlock()
	return len(a.devices)
}

func (a *authManager) pruneDevicesLocked(now time.Time) {
	lifetime := a.deviceLifetime()
	for id, device := range a.devices {
		if !now.Before(device.LastUsedAt.Add(lifetime)) {
			delete(a.devices, id)
			a.deviceDirty = true
		}
	}
}

func (a *authManager) evictOldestDeviceLocked() {
	var oldestID string
	var oldest time.Time
	for id, device := range a.devices {
		if oldestID == "" || device.LastUsedAt.Before(oldest) {
			oldestID, oldest = id, device.LastUsedAt
		}
	}
	if oldestID != "" {
		delete(a.devices, oldestID)
		a.deviceDirty = true
	}
}

func (a *authManager) flushDevicesLocked() error {
	if !a.deviceDirty || a.devicePath == "" {
		return nil
	}
	list := make([]trustedDevice, 0, len(a.devices))
	for _, device := range a.devices {
		list = append(list, device)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].CreatedAt.Equal(list[j].CreatedAt) {
			return list[i].ID < list[j].ID
		}
		return list[i].CreatedAt.Before(list[j].CreatedAt)
	})
	encoded, err := json.MarshalIndent(trustedDeviceFile{
		SchemaVersion: authDeviceSchemaVersion,
		Devices:       list,
	}, "", "  ")
	if err != nil {
		return err
	}
	if err := persistence.WriteFileAtomic(a.devicePath, encoded, 0o600); err != nil {
		return err
	}
	a.deviceDirty = false
	a.deviceFlushedAt = time.Now()
	return nil
}

func splitDeviceToken(token string) (string, string, bool) {
	id, secret, found := strings.Cut(token, ".")
	if !found || id == "" || secret == "" {
		return "", "", false
	}
	idRaw, err := base64.RawURLEncoding.DecodeString(id)
	if err != nil || len(idRaw) != authDeviceIDBytes {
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
