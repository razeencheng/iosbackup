package app

import (
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	// maxAuthCredentialBytes 限制单次认证提交的用户名或密码长度；恰好 4096 字节允许通过，超过即拒。
	maxAuthCredentialBytes = 4096

	// authRateLimitMaxEntries 限制限流表的最大 IP 桶数量。
	// 在 64 位 Go 下，1024 个 map[string]authFailureRecord 槽位（含哈希桶与短 IP 字符串）
	// 稳态内存占用约 ~110 KiB。
	authRateLimitMaxEntries  = 1024
	authRateLimitBurst       = 5                // 窗口内允许前 5 次输错不阻塞
	authRateLimitWindow      = 5 * time.Minute  // 连续失败计数窗口；超过窗口且不在冷却期时重置
	authRateLimitEntryTTL    = 15 * time.Minute // 空闲条目过期淘汰阈值
	authRateLimitCooldown1   = 5 * time.Second  // 第 6 次失败触发冷却
	authRateLimitCooldown2   = 15 * time.Second // 第 7 次失败触发冷却
	authRateLimitMaxCooldown = 30 * time.Second // 第 >=8 次失败冷却封顶 30s，永不永久锁死
)

type authFailureRecord struct {
	failures     int
	windowStart  time.Time
	blockedUntil time.Time
	lastSeen     time.Time
}

// authRateLimiter 按归一化客户端 IP 限制连续认证失败频率。
// 它是独立的纯内存叶子锁组件，严禁嵌套获取其他应用锁或持锁执行 I/O。
type authRateLimiter struct {
	mu         sync.Mutex
	now        func() time.Time
	entries    map[string]authFailureRecord
	maxEntries int
}

func newAuthRateLimiter(now func() time.Time) *authRateLimiter {
	if now == nil {
		now = time.Now
	}
	return &authRateLimiter{
		now:        now,
		entries:    make(map[string]authFailureRecord),
		maxEntries: authRateLimitMaxEntries,
	}
}

func (l *authRateLimiter) nowTime() time.Time {
	if l == nil || l.now == nil {
		return time.Now()
	}
	return l.now()
}

// normalizeRateLimitIP 将 requestIP(r) 归一化为限流桶键：
//   - 先执行 Unmap() 并去除 IPv6 Zone，使 IPv4-mapped IPv6（如 ::ffff:192.0.2.1）按 IPv4 处理；
//   - 非回环 IPv6 归桶至 /64 前缀，防止单子网随机后缀洗桶绕过；
//   - 回环地址（127.0.0.1 / ::1）与 IPv4 保留精确地址；
//   - 无法解析时归入 "unknown"。
//
// 绝不读取 X-Forwarded-For 或 X-Real-IP。
func normalizeRateLimitIP(raw string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil {
		return "unknown"
	}
	addr = addr.WithZone("").Unmap()
	if addr.Is6() && !addr.IsLoopback() {
		return netip.PrefixFrom(addr, 64).Masked().String()
	}
	return addr.String()
}

// Allow 判断客户端 IP 当前是否允许进行一次凭据校验。
// 若处于 blockedUntil 冷却期内，返回 (false, retryAfter) 且绝不修改失败计数或顺延冷却截止时间。
func (l *authRateLimiter) Allow(rawIP string, now time.Time) (bool, time.Duration) {
	if l == nil {
		return true, 0
	}
	key := normalizeRateLimitIP(rawIP)
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.allowLocked(key, now)
}

func (l *authRateLimiter) allowLocked(key string, now time.Time) (bool, time.Duration) {
	rec, exists := l.entries[key]
	if !exists {
		return true, 0
	}
	if !rec.blockedUntil.IsZero() && now.Before(rec.blockedUntil) {
		return false, rec.blockedUntil.Sub(now)
	}
	if l.isRecordExpiredLocked(rec, now) {
		delete(l.entries, key)
		return true, 0
	}
	return true, 0
}

// Verify 在同一互斥锁区间内原子执行准入判定、纯内存凭据校验与成功/失败记账，
// 防止同一 IP 的并发请求在 Allow 与 RecordFailure 之间形成 TOCTOU 突发绕过。
// 调用方传入的 verify 回调必须是纯内存计算（如常量时间 SHA-256 比较），不得获取其他锁或执行 I/O。
func (l *authRateLimiter) Verify(rawIP string, now time.Time, verify func() bool) (authenticated bool, rateLimited bool, retryAfter time.Duration) {
	if l == nil {
		return verify(), false, 0
	}
	key := normalizeRateLimitIP(rawIP)
	l.mu.Lock()
	defer l.mu.Unlock()

	if allowed, wait := l.allowLocked(key, now); !allowed {
		return false, true, wait
	}
	if verify() {
		delete(l.entries, key)
		return true, false, 0
	}
	l.recordFailureLocked(key, now)
	return false, false, 0
}

// RecordFailure 记录一次认证失败并按阶梯规则更新冷却时间。
// 若该 IP 仍处于冷却期内，作为防御性保护直接返回，绝不顺延 blockedUntil。
func (l *authRateLimiter) RecordFailure(rawIP string, now time.Time) {
	if l == nil {
		return
	}
	key := normalizeRateLimitIP(rawIP)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.recordFailureLocked(key, now)
}

func (l *authRateLimiter) recordFailureLocked(key string, now time.Time) {
	rec, exists := l.entries[key]
	if exists && !rec.blockedUntil.IsZero() && now.Before(rec.blockedUntil) {
		return
	}
	if !exists {
		if len(l.entries) >= l.maxEntries {
			l.evictForInsertLocked(now)
		}
		rec = authFailureRecord{windowStart: now}
	} else if rec.windowStart.IsZero() || !now.Before(rec.windowStart.Add(authRateLimitWindow)) {
		rec = authFailureRecord{windowStart: now}
	}

	rec.failures++
	rec.lastSeen = now
	if cooldown := authFailureCooldown(rec.failures); cooldown > 0 {
		rec.blockedUntil = now.Add(cooldown)
	} else {
		rec.blockedUntil = time.Time{}
	}
	l.entries[key] = rec
}

// RecordSuccess 在凭据校验通过后立即清空该 IP 的失败计数与冷却状态。
func (l *authRateLimiter) RecordSuccess(rawIP string) {
	if l == nil {
		return
	}
	key := normalizeRateLimitIP(rawIP)
	l.mu.Lock()
	delete(l.entries, key)
	l.mu.Unlock()
}

func authFailureCooldown(failures int) time.Duration {
	switch {
	case failures <= authRateLimitBurst:
		return 0
	case failures == authRateLimitBurst+1:
		return authRateLimitCooldown1
	case failures == authRateLimitBurst+2:
		return authRateLimitCooldown2
	default:
		return authRateLimitMaxCooldown
	}
}

func (l *authRateLimiter) isRecordExpiredLocked(rec authFailureRecord, now time.Time) bool {
	if !rec.blockedUntil.IsZero() && now.Before(rec.blockedUntil) {
		return false
	}
	if !rec.lastSeen.IsZero() && !now.Before(rec.lastSeen.Add(authRateLimitEntryTTL)) {
		return true
	}
	if !rec.windowStart.IsZero() && !now.Before(rec.windowStart.Add(authRateLimitWindow)) {
		return true
	}
	return false
}

// evictForInsertLocked 按确定性优先级释放至少一个槽位：
//  1. 清理所有已过期条目；
//  2. 若仍满，优先淘汰当前未处于冷却期的条目（按失败次数最少 → lastSeen 最早 → 键字典序最小）；
//  3. 若全部条目均在冷却期，则淘汰 blockedUntil 最早到期者（按 blockedUntil → lastSeen → 键字典序）。
func (l *authRateLimiter) evictForInsertLocked(now time.Time) {
	for k, rec := range l.entries {
		if l.isRecordExpiredLocked(rec, now) {
			delete(l.entries, k)
		}
	}
	if len(l.entries) < l.maxEntries {
		return
	}

	var victimKey string
	var victimRec authFailureRecord
	var victimBlocked bool
	hasVictim := false

	for k, rec := range l.entries {
		blocked := !rec.blockedUntil.IsZero() && now.Before(rec.blockedUntil)
		if !hasVictim {
			victimKey, victimRec, victimBlocked, hasVictim = k, rec, blocked, true
			continue
		}
		if victimBlocked && !blocked {
			victimKey, victimRec, victimBlocked = k, rec, blocked
			continue
		}
		if !victimBlocked && blocked {
			continue
		}
		if !blocked {
			if rec.failures < victimRec.failures ||
				(rec.failures == victimRec.failures && rec.lastSeen.Before(victimRec.lastSeen)) ||
				(rec.failures == victimRec.failures && rec.lastSeen.Equal(victimRec.lastSeen) && k < victimKey) {
				victimKey, victimRec = k, rec
			}
		} else {
			if rec.blockedUntil.Before(victimRec.blockedUntil) ||
				(rec.blockedUntil.Equal(victimRec.blockedUntil) && rec.lastSeen.Before(victimRec.lastSeen)) ||
				(rec.blockedUntil.Equal(victimRec.blockedUntil) && rec.lastSeen.Equal(victimRec.lastSeen) && k < victimKey) {
				victimKey, victimRec = k, rec
			}
		}
	}
	if hasVictim {
		delete(l.entries, victimKey)
	}
}

func retryAfterSeconds(d time.Duration) int {
	if d <= 0 {
		return 1
	}
	secs := int((d + time.Second - 1) / time.Second)
	if secs < 1 {
		return 1
	}
	return secs
}
