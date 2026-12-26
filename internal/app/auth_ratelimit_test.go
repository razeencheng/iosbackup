package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"iosbackup/internal/i18n"
)

func TestNormalizeRateLimitIP(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"192.0.2.10", "192.0.2.10"},
		{"  192.0.2.10  ", "192.0.2.10"},
		{"::ffff:192.0.2.10", "192.0.2.10"},
		{"127.0.0.1", "127.0.0.1"},
		{"::1", "::1"},
		{"2001:db8:abcd:1234::1", "2001:db8:abcd:1234::/64"},
		{"2001:db8:abcd:1234:ffff:ffff:ffff:ffff", "2001:db8:abcd:1234::/64"},
		{"fe80::1%eth0", "fe80::/64"},
		{"", "unknown"},
		{"not-an-ip", "unknown"},
	}
	for _, tc := range cases {
		if got := normalizeRateLimitIP(tc.in); got != tc.want {
			t.Errorf("normalizeRateLimitIP(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestAuthRateLimiterBurstEscalationNoExtensionAndReset(t *testing.T) {
	now := time.Date(2026, 12, 26, 8, 0, 0, 0, time.UTC)
	limiter := newAuthRateLimiter(func() time.Time { return now })
	ip := "198.51.100.7"

	// First 5 failures are within burst allowance and must not block.
	for i := 1; i <= authRateLimitBurst; i++ {
		if allowed, retry := limiter.Allow(ip, now); !allowed || retry != 0 {
			t.Fatalf("attempt %d: Allow() = (%v, %v), want (true, 0)", i, allowed, retry)
		}
		limiter.RecordFailure(ip, now)
	}
	if allowed, retry := limiter.Allow(ip, now); !allowed || retry != 0 {
		t.Fatalf("after %d failures: Allow() = (%v, %v), want (true, 0)", authRateLimitBurst, allowed, retry)
	}

	// 6th failure triggers 5s cooldown.
	limiter.RecordFailure(ip, now)
	allowed, retry := limiter.Allow(ip, now)
	if allowed || retry != 5*time.Second {
		t.Fatalf("after 6th failure: Allow() = (%v, %v), want (false, 5s)", allowed, retry)
	}

	// Advance 2s into cooldown: still blocked with 3s left, and calling RecordFailure must NOT extend cooldown.
	now = now.Add(2 * time.Second)
	limiter.RecordFailure(ip, now)
	allowed, retry = limiter.Allow(ip, now)
	if allowed || retry != 3*time.Second {
		t.Fatalf("2s into 5s cooldown: Allow() = (%v, %v), want (false, 3s)", allowed, retry)
	}

	// Advance past 5s cooldown -> allowed again; 7th failure triggers 15s cooldown.
	now = now.Add(3 * time.Second)
	if allowed, _ := limiter.Allow(ip, now); !allowed {
		t.Fatal("expected Allow() == true once 5s cooldown elapsed")
	}
	limiter.RecordFailure(ip, now)
	allowed, retry = limiter.Allow(ip, now)
	if allowed || retry != 15*time.Second {
		t.Fatalf("after 7th failure: Allow() = (%v, %v), want (false, 15s)", allowed, retry)
	}

	// Advance past 15s -> 8th and 9th failures cap at 30s (never permanent).
	now = now.Add(15 * time.Second)
	limiter.RecordFailure(ip, now)
	allowed, retry = limiter.Allow(ip, now)
	if allowed || retry != 30*time.Second {
		t.Fatalf("after 8th failure: Allow() = (%v, %v), want (false, 30s)", allowed, retry)
	}
	now = now.Add(30 * time.Second)
	limiter.RecordFailure(ip, now)
	allowed, retry = limiter.Allow(ip, now)
	if allowed || retry != 30*time.Second {
		t.Fatalf("after 9th failure: Allow() = (%v, %v), want (false, 30s cap)", allowed, retry)
	}

	// Success clears all failure history immediately.
	now = now.Add(30 * time.Second)
	limiter.RecordSuccess(ip)
	limiter.RecordFailure(ip, now)
	if allowed, retry := limiter.Allow(ip, now); !allowed || retry != 0 {
		t.Fatalf("first failure after RecordSuccess should be allowed, got (%v, %v)", allowed, retry)
	}
}

func TestAuthRateLimiterWindowReset(t *testing.T) {
	now := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	limiter := newAuthRateLimiter(func() time.Time { return now })
	ip := "198.51.100.8"

	for i := 0; i < 6; i++ {
		limiter.RecordFailure(ip, now)
	}
	if allowed, _ := limiter.Allow(ip, now); allowed {
		t.Fatal("expected IP to be blocked after 6 failures")
	}

	// Advance beyond 5m window -> next failure starts fresh at count=1.
	now = now.Add(authRateLimitWindow + time.Second)
	if allowed, _ := limiter.Allow(ip, now); !allowed {
		t.Fatal("expected IP to be allowed after window expiry")
	}
	limiter.RecordFailure(ip, now)
	if allowed, retry := limiter.Allow(ip, now); !allowed || retry != 0 {
		t.Fatalf("fresh window after expiry should allow 1st failure, got (%v, %v)", allowed, retry)
	}
}

func TestAuthRateLimiterCapacityEvictionProtectsBlockedEntries(t *testing.T) {
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	limiter := newAuthRateLimiter(func() time.Time { return now })
	limiter.maxEntries = 4

	attacker := "203.0.113.9"
	for i := 0; i < 6; i++ {
		limiter.RecordFailure(attacker, now)
	}
	// Fill remaining 3 slots with unblocked cold IPs.
	limiter.RecordFailure("203.0.113.10", now.Add(1*time.Second))
	limiter.RecordFailure("203.0.113.11", now.Add(2*time.Second))
	limiter.RecordFailure("203.0.113.12", now.Add(3*time.Second))

	// Inserting a 5th IP must evict the oldest unblocked entry (203.0.113.10), NOT the actively blocked attacker.
	limiter.RecordFailure("203.0.113.13", now.Add(4*time.Second))
	if len(limiter.entries) != 4 {
		t.Fatalf("len(entries) = %d, want 4", len(limiter.entries))
	}
	if allowed, _ := limiter.Allow(attacker, now.Add(4*time.Second)); allowed {
		t.Fatal("actively blocked attacker was unexpectedly evicted by cold IP flood")
	}
	if _, stillPresent := limiter.entries["203.0.113.10"]; stillPresent {
		t.Fatal("expected oldest unblocked entry 203.0.113.10 to be evicted")
	}

	// When ALL entries are actively blocked, eviction removes the one with the earliest blockedUntil.
	now2 := now.Add(10 * time.Minute)
	limiter2 := newAuthRateLimiter(func() time.Time { return now2 })
	limiter2.maxEntries = 2
	// 203.0.113.20: 6 failures at now2+1s -> blocked until now2+6s
	for i := 0; i < 6; i++ {
		limiter2.RecordFailure("203.0.113.20", now2.Add(1*time.Second))
	}
	// 203.0.113.21: 6 failures at now2 (blocked until now2+5s), 7th at now2+5s -> blocked until now2+20s
	for i := 0; i < 6; i++ {
		limiter2.RecordFailure("203.0.113.21", now2)
	}
	limiter2.RecordFailure("203.0.113.21", now2.Add(5*time.Second))

	// At now2+5s BOTH 203.0.113.20 (until +6s) and 203.0.113.21 (until +20s) are actively blocked.
	tEvict := now2.Add(5 * time.Second)
	if allowed, _ := limiter2.Allow("203.0.113.20", tEvict); allowed {
		t.Fatal("precondition failed: 203.0.113.20 must be actively blocked at eviction time")
	}
	if allowed, _ := limiter2.Allow("203.0.113.21", tEvict); allowed {
		t.Fatal("precondition failed: 203.0.113.21 must be actively blocked at eviction time")
	}
	limiter2.RecordFailure("203.0.113.22", tEvict)
	if len(limiter2.entries) != 2 {
		t.Fatalf("len(limiter2.entries) = %d, want 2", len(limiter2.entries))
	}
	if _, stillPresent := limiter2.entries["203.0.113.20"]; stillPresent {
		t.Fatal("expected earliest-expiring blocked entry 203.0.113.20 to be evicted")
	}
	if allowed, _ := limiter2.Allow("203.0.113.21", tEvict); allowed {
		t.Fatal("longer-blocked entry 203.0.113.21 should remain protected")
	}
}

func TestAuthRateLimiterConcurrentBurstAtomicity(t *testing.T) {
	clock := time.Date(2026, 12, 26, 11, 0, 0, 0, time.UTC)
	_, handler, _ := newAuthRateLimitTestApp(t, &clock)
	remote := "198.51.100.99:40000"

	const workers = 32
	start := make(chan struct{})
	var (
		wg           sync.WaitGroup
		mu           sync.Mutex
		unauthorized int
		rateLimited  int
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
			req.RemoteAddr = remote
			req.SetBasicAuth("iosbackup", "wrong-password")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			mu.Lock()
			switch rec.Code {
			case http.StatusUnauthorized:
				unauthorized++
			case http.StatusTooManyRequests:
				rateLimited++
			default:
				t.Errorf("unexpected status %d", rec.Code)
			}
			mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()

	// Exactly burst+1 (6) concurrent failures reach verification (5 burst + 6th triggers 5s cooldown);
	// all remaining 26 must immediately receive 429 without TOCTOU burst bypass.
	if unauthorized != authRateLimitBurst+1 || rateLimited != workers-(authRateLimitBurst+1) {
		t.Fatalf("concurrent counts: 401=%d, 429=%d; want 401=%d, 429=%d",
			unauthorized, rateLimited, authRateLimitBurst+1, workers-(authRateLimitBurst+1))
	}
}

func TestAuthPasswordFileRejectsOversizedPassword(t *testing.T) {
	over4096 := strings.Repeat("z", maxAuthCredentialBytes+1)
	pwPath := filepath.Join(t.TempDir(), "oversized-password")
	if err := writeFileAtomic(pwPath, []byte(over4096+"\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	cfg := defaultRuntimeConfig()
	cfg.AuthEnabled = true
	cfg.ConfigsRoot = t.TempDir()
	cfg.AdminPasswordFile = pwPath
	if _, _, err := newAuthManager(cfg, newAppPaths(cfg)); err == nil || !strings.Contains(err.Error(), "4096") {
		t.Fatalf("expected startup rejection for >4096B password file, got %v", err)
	}
}

func newAuthRateLimitTestApp(t *testing.T, clock *time.Time) (*application, http.Handler, string) {
	t.Helper()
	cfg := defaultRuntimeConfig()
	cfg.AuthEnabled = true
	cfg.TrustDeviceEnabled = true
	cfg.ConfigsRoot = t.TempDir()
	cfg.BackupsRoot = t.TempDir()
	app := newApplicationWithRuntime(context.Background(), cfg)
	manager, password, err := newAuthManager(cfg, app.paths)
	if err != nil {
		t.Fatalf("newAuthManager: %v", err)
	}
	manager.setClock(func() time.Time { return *clock })
	app.authManager = manager
	app.secretStore = newUnavailableSecretStore(filepath.Join(cfg.ConfigsRoot, "secrets.enc"))
	return app, app.setupRoutes(), password
}

func postLoginRequest(handler http.Handler, csrfToken, password, remoteAddr string, headers map[string]string) *httptest.ResponseRecorder {
	form := url.Values{
		"csrf_token": {csrfToken},
		"password":   {password},
		"next":       {"/"},
	}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = remoteAddr
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	return rr
}

func TestAuthRateLimitSharedAcrossLoginAndBasicAuthWithHTTP429(t *testing.T) {
	clock := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	app, handler, validPassword := newAuthRateLimitTestApp(t, &clock)
	csrf := app.csrfManager.Token()
	remote := "198.51.100.42:54321"

	// 3 failures via POST /login
	for i := 0; i < 3; i++ {
		rr := postLoginRequest(handler, csrf, "wrong-password", remote, map[string]string{"X-Forwarded-For": fmt.Sprintf("10.0.0.%d", i+1)})
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("login failure %d: status = %d, want 401", i+1, rr.Code)
		}
	}

	// 3 more failures via Basic Auth from IPv4-mapped IPv6 of the SAME IP (shares the same bucket!)
	mappedRemote := "[::ffff:198.51.100.42]:60000"
	for i := 0; i < 3; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		req.RemoteAddr = mappedRemote
		req.SetBasicAuth("iosbackup", "wrong-password")
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("10.1.0.%d", i+1))
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("basic failure %d: status = %d, want 401", i+1, rr.Code)
		}
	}

	// 7th attempt (already in 5s cooldown after 6 shared failures):
	// 1) Basic Auth with Accept: text/html on "/" must STILL return 429 JSON (NOT 303 redirect to /login) and NO WWW-Authenticate.
	reqHTML := httptest.NewRequest(http.MethodGet, "/", nil)
	reqHTML.RemoteAddr = remote
	reqHTML.Header.Set("Accept", "text/html")
	reqHTML.SetBasicAuth("iosbackup", validPassword) // even valid password is blocked during cooldown
	rrHTML := httptest.NewRecorder()
	handler.ServeHTTP(rrHTML, reqHTML)
	if rrHTML.Code != http.StatusTooManyRequests {
		t.Fatalf("rate-limited HTML+Basic request status = %d, want 429 (must run before 303 redirect)", rrHTML.Code)
	}
	if rrHTML.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("429 response must not set WWW-Authenticate, got %q", rrHTML.Header().Get("WWW-Authenticate"))
	}
	if rrHTML.Header().Get("Retry-After") != "5" {
		t.Fatalf("Retry-After = %q, want 5", rrHTML.Header().Get("Retry-After"))
	}
	var body map[string]any
	if err := json.Unmarshal(rrHTML.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode 429 JSON: %v", err)
	}
	if body["code"] != i18n.AuthRateLimited || body["message_code"] != i18n.AuthRateLimited {
		t.Fatalf("unexpected 429 code/message_code: %#v", body)
	}
	if secs, ok := body["retry_after_seconds"].(float64); !ok || int(secs) != 5 {
		t.Fatalf("retry_after_seconds = %#v, want 5", body["retry_after_seconds"])
	}
	params, ok := body["params"].(map[string]any)
	if !ok || int(params["seconds"].(float64)) != 5 {
		t.Fatalf("params.seconds = %#v, want 5", body["params"])
	}

	// 2) POST /login during cooldown returns 429 HTML with Retry-After, data-error-code, data-error-params, and NO raw {seconds}.
	clock = clock.Add(2 * time.Second) // 3s left; hitting during cooldown must NOT extend cooldown
	rrLogin := postLoginRequest(handler, csrf, "wrong-password", remote, map[string]string{"Accept-Language": "zh-CN"})
	if rrLogin.Code != http.StatusTooManyRequests {
		t.Fatalf("rate-limited POST /login status = %d, want 429", rrLogin.Code)
	}
	if rrLogin.Header().Get("Retry-After") != "3" {
		t.Fatalf("POST /login Retry-After = %q, want 3", rrLogin.Header().Get("Retry-After"))
	}
	html := rrLogin.Body.String()
	if !strings.Contains(html, `data-error-code="api.auth_rate_limited"`) || !strings.Contains(html, `data-error-params="{&#34;seconds&#34;:3}"`) {
		t.Fatalf("login 429 HTML missing error code/params attributes: %s", html)
	}
	if !strings.Contains(html, "请等待 3 秒后重试") || strings.Contains(html, "{seconds}") {
		t.Fatalf("login 429 HTML did not interpolate seconds properly: %s", html)
	}

	// 3) Advance remaining 3s -> cooldown MUST have expired (proving rejected requests did not extend blockedUntil).
	clock = clock.Add(3 * time.Second)
	rrOK := postLoginRequest(handler, csrf, validPassword, remote, nil)
	if rrOK.Code != http.StatusSeeOther {
		t.Fatalf("POST /login after cooldown expired: status = %d, want 303", rrOK.Code)
	}
}

func TestAuthRateLimitGetLoginIsolationAndCookieBypass(t *testing.T) {
	clock := time.Date(2026, 12, 26, 13, 0, 0, 0, time.UTC)
	app, handler, validPassword := newAuthRateLimitTestApp(t, &clock)
	csrf := app.csrfManager.Token()
	remote := "198.51.100.77:12345"

	// GET /login with valid Basic Auth must NOT redirect or authenticate (isolated to cookies only).
	reqBasicOnLogin := httptest.NewRequest(http.MethodGet, "/login", nil)
	reqBasicOnLogin.RemoteAddr = remote
	reqBasicOnLogin.SetBasicAuth("iosbackup", validPassword)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, reqBasicOnLogin)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /login with Basic Auth status = %d, want 200 (must not accept Basic Auth)", rr.Code)
	}

	// GET /login with invalid Basic Auth must NOT count against the rate limiter.
	for i := 0; i < 10; i++ {
		req := httptest.NewRequest(http.MethodGet, "/login", nil)
		req.RemoteAddr = remote
		req.SetBasicAuth("iosbackup", "bad-pass")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /login with bad Basic Auth #%d status = %d, want 200", i+1, rec.Code)
		}
	}

	// Unauthenticated API requests without Basic Auth must NOT count against rate limiter.
	for i := 0; i < 10; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated /api/status #%d status = %d, want 401", i+1, rec.Code)
		}
	}

	// Login once to get valid session + device cookies.
	rrLogin := postLoginRequest(handler, csrf, validPassword, remote, nil)
	if rrLogin.Code != http.StatusSeeOther {
		t.Fatalf("valid POST /login status = %d, want 303", rrLogin.Code)
	}
	var sessionCookie, deviceCookie *http.Cookie
	for _, c := range rrLogin.Result().Cookies() {
		switch c.Name {
		case authSessionCookieName:
			sessionCookie = c
		case authDeviceCookieName:
			deviceCookie = c
		}
	}
	if sessionCookie == nil || deviceCookie == nil {
		t.Fatalf("expected both session and device cookies, got session=%v device=%v", sessionCookie != nil, deviceCookie != nil)
	}

	// Now rate-limit this IP via bad Basic Auth attempts.
	for i := 0; i < 6; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		req.RemoteAddr = remote
		req.SetBasicAuth("iosbackup", "wrong")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
	}

	// Valid session cookie MUST bypass rate limiter.
	reqSess := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	reqSess.RemoteAddr = remote
	reqSess.AddCookie(sessionCookie)
	recSess := httptest.NewRecorder()
	handler.ServeHTTP(recSess, reqSess)
	if recSess.Code != http.StatusOK {
		t.Fatalf("valid session cookie during cooldown status = %d, want 200", recSess.Code)
	}

	// Valid device cookie MUST bypass rate limiter and also work on GET /login (issuing refreshed session + redirect).
	reqDevAPI := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	reqDevAPI.RemoteAddr = remote
	reqDevAPI.AddCookie(deviceCookie)
	recDevAPI := httptest.NewRecorder()
	handler.ServeHTTP(recDevAPI, reqDevAPI)
	if recDevAPI.Code != http.StatusOK {
		t.Fatalf("valid device cookie on API during cooldown status = %d, want 200", recDevAPI.Code)
	}

	reqDevLogin := httptest.NewRequest(http.MethodGet, "/login?next=/notifications", nil)
	reqDevLogin.RemoteAddr = remote
	reqDevLogin.AddCookie(deviceCookie)
	recDevLogin := httptest.NewRecorder()
	handler.ServeHTTP(recDevLogin, reqDevLogin)
	if recDevLogin.Code != http.StatusSeeOther || recDevLogin.Header().Get("Location") != "/notifications" {
		t.Fatalf("GET /login with valid device cookie = (%d, %q), want (303, /notifications)", recDevLogin.Code, recDevLogin.Header().Get("Location"))
	}
	hasNewSession := false
	for _, c := range recDevLogin.Result().Cookies() {
		if c.Name == authSessionCookieName && c.Value != "" {
			hasNewSession = true
		}
	}
	if !hasNewSession {
		t.Fatal("GET /login with valid device cookie did not issue refreshed session cookie")
	}
}

func TestAuthRateLimitCredentialLengthBoundary(t *testing.T) {
	clock := time.Date(2026, 12, 26, 14, 0, 0, 0, time.UTC)
	_, handler, _ := newAuthRateLimitTestApp(t, &clock)
	remote := "198.51.100.88:55555"

	// Password of exactly 4096 bytes is allowed to be evaluated (not rejected by length check alone).
	exact4096 := strings.Repeat("a", maxAuthCredentialBytes)
	over4096 := strings.Repeat("a", maxAuthCredentialBytes+1)

	// Verify 4096-byte password succeeds when it IS the configured password.
	cfg := defaultRuntimeConfig()
	cfg.AuthEnabled = true
	cfg.ConfigsRoot = t.TempDir()
	cfg.BackupsRoot = t.TempDir()
	pwPath := filepath.Join(t.TempDir(), "pw4096")
	app4096 := newApplicationWithRuntime(context.Background(), cfg)
	if err := writeFileAtomic(pwPath, []byte(exact4096+"\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	cfg.AdminPasswordFile = pwPath
	mgr4096, _, err := newAuthManager(cfg, app4096.paths)
	if err != nil {
		t.Fatalf("newAuthManager with 4096B password: %v", err)
	}
	mgr4096.setClock(func() time.Time { return clock })
	app4096.authManager = mgr4096
	app4096.secretStore = newUnavailableSecretStore(filepath.Join(cfg.ConfigsRoot, "secrets.enc"))
	h4096 := app4096.setupRoutes()

	reqExact := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	reqExact.RemoteAddr = remote
	reqExact.SetBasicAuth("iosbackup", exact4096)
	recExact := httptest.NewRecorder()
	h4096.ServeHTTP(recExact, reqExact)
	if recExact.Code != http.StatusOK {
		t.Fatalf("Basic Auth with exact 4096B valid password status = %d, want 200", recExact.Code)
	}

	// Oversized username (>4096) or password (>4096) must count as failures and trigger 429 on 7th attempt.
	for i := 0; i < 6; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		req.RemoteAddr = remote
		if i%2 == 0 {
			req.SetBasicAuth(over4096, "short")
		} else {
			req.SetBasicAuth("iosbackup", over4096)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("oversized credential #%d status = %d, want 401", i+1, rec.Code)
		}
	}
	reqBlocked := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	reqBlocked.RemoteAddr = remote
	reqBlocked.SetBasicAuth("iosbackup", "short")
	recBlocked := httptest.NewRecorder()
	handler.ServeHTTP(recBlocked, reqBlocked)
	if recBlocked.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after 6 oversized Basic Auth failures, got %d", recBlocked.Code)
	}
	if _, err := strconv.Atoi(recBlocked.Header().Get("Retry-After")); err != nil {
		t.Fatalf("expected numeric Retry-After header, got %q", recBlocked.Header().Get("Retry-After"))
	}
}
