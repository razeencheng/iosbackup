package app

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"iosbackup/internal/i18n"
)

const (
	configBodyLimit int64 = 1 << 20
	actionBodyLimit int64 = 64 << 10
)

type authMethod int

const (
	authMethodNone authMethod = iota
	authMethodDisabled
	authMethodSession
	authMethodDevice
	authMethodBasic
)

type authCheckResult struct {
	method      authMethod
	deviceToken string
	rateLimited bool
	retryAfter  time.Duration
}

func (a *authManager) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		res := a.authenticateRequestForMiddleware(r)
		if res.method == authMethodDisabled {
			next.ServeHTTP(w, r)
			return
		}
		if res.rateLimited {
			secs := retryAfterSeconds(res.retryAfter)
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			payload := apiMessage(w, i18n.AuthRateLimited, map[string]any{"seconds": secs}, true)
			payload["retry_after_seconds"] = secs
			writeJSON(w, http.StatusTooManyRequests, payload)
			return
		}
		if res.method == authMethodNone {
			w.Header().Set("Cache-Control", "no-store")
			if (r.Method == http.MethodGet || r.Method == http.MethodHead) && strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html") && !strings.HasPrefix(r.URL.Path, "/api/") {
				nextURL := r.URL.RequestURI()
				if nextURL == "" {
					nextURL = "/"
				}
				http.Redirect(w, r, "/login?"+url.Values{"next": {nextURL}}.Encode(), http.StatusSeeOther)
				return
			}
			writeError(w, http.StatusUnauthorized, i18n.Unauthenticated)
			return
		}
		if res.method == authMethodDevice {
			a.refreshTrustedDeviceSession(w, r, res.deviceToken, a.nowTime())
		}
		next.ServeHTTP(w, r)
	})
}

func (a *authManager) authenticateRequest(r *http.Request) bool {
	res := a.authenticateRequestForMiddleware(r)
	return res.method != authMethodNone
}

// authenticateCookieWithMethod 仅校验会话 Cookie 与受信任设备 Cookie，不接受 HTTP Basic Auth。
// 供 GET /login 使用，避免浏览器或客户端携带 Basic Auth 绕过或污染登录页入口。
func (a *authManager) authenticateCookieWithMethod(r *http.Request) (authMethod, string) {
	if !a.Enabled() {
		return authMethodDisabled, ""
	}
	now := a.nowTime()
	if cookie, err := r.Cookie(authSessionCookieName); err == nil && a.validateSession(cookie.Value, now) {
		return authMethodSession, ""
	}
	// 设备令牌：一次密码登录后长期有效，避免每次重新输入管理员密码。
	if cookie, err := r.Cookie(authDeviceCookieName); err == nil && a.validateDevice(cookie.Value, now) {
		return authMethodDevice, cookie.Value
	}
	return authMethodNone, ""
}

func (a *authManager) authenticateRequestForMiddleware(r *http.Request) authCheckResult {
	method, deviceToken := a.authenticateCookieWithMethod(r)
	if method != authMethodNone {
		return authCheckResult{method: method, deviceToken: deviceToken}
	}
	username, password, ok := r.BasicAuth()
	if !ok {
		return authCheckResult{method: authMethodNone}
	}
	now := a.nowTime()
	clientIP := requestIP(r)
	if allowed, retryAfter := a.rateLimiter.Allow(clientIP, now); !allowed {
		secs := retryAfterSeconds(retryAfter)
		log.Printf("event=auth.rate_limited path=%s ip=%s retry_after_s=%d", r.URL.Path, normalizeRateLimitIP(clientIP), secs)
		return authCheckResult{method: authMethodNone, rateLimited: true, retryAfter: retryAfter}
	}
	if len(username) > maxAuthCredentialBytes || len(password) > maxAuthCredentialBytes || !a.Authenticate(username, password) {
		a.rateLimiter.RecordFailure(clientIP, now)
		return authCheckResult{method: authMethodNone}
	}
	a.rateLimiter.RecordSuccess(clientIP)
	return authCheckResult{method: authMethodBasic}
}

// refreshTrustedDeviceSession 在使用设备令牌免密通过时，补发 12 小时内存会话并同步刷新
// 浏览器侧设备 Cookie 过期时间，实现端到端滑动续期并避免后续请求反复触发设备存储锁。
func (a *authManager) refreshTrustedDeviceSession(w http.ResponseWriter, r *http.Request, deviceToken string, now time.Time) {
	if r.URL.Path == "/logout" {
		return
	}
	if sessionToken, err := a.createSession(now); err == nil {
		setAuthSessionCookie(w, r, sessionToken)
	}
	setAuthDeviceCookie(w, r, deviceToken, a.deviceDays)
}

func (c *csrfManager) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isMutatingMethod(r.Method) {
			next.ServeHTTP(w, r)
			return
		}
		fetchSite := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
		if fetchSite == "cross-site" {
			writeError(w, http.StatusForbidden, i18n.CrossSiteRejected)
			return
		}
		if !requestOriginAllowed(r) {
			writeError(w, http.StatusForbidden, i18n.OriginMismatch)
			return
		}
		if !constantTokenEqual(r.Header.Get(csrfHeader), c.Token()) {
			writeError(w, http.StatusForbidden, i18n.CSRFInvalid)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func constantTokenEqual(provided, expected string) bool {
	providedBytes, expectedBytes := []byte(provided), []byte(expected)
	return len(providedBytes) == len(expectedBytes) && subtle.ConstantTimeCompare(providedBytes, expectedBytes) == 1
}

func sameOriginHost(origin, host string) bool {
	parsed, err := url.Parse(origin)
	return err == nil && parsed.Host != "" && strings.EqualFold(parsed.Host, host)
}

func requestOriginAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" || sameOriginHost(origin, r.Host) {
		return true
	}
	// Sec-Fetch-Site 由浏览器生成，页面脚本无法伪造；same-origin 可在反向代理
	// 改写 Host 时提供可靠的同源信号。CSRF token 仍需单独精确匹配。
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "same-origin")
}

func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func bodyLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isMutatingMethod(r.Method) {
			next.ServeHTTP(w, r)
			return
		}
		limit := actionBodyLimit
		if strings.HasPrefix(r.URL.Path, "/api/save-config/") || r.URL.Path == "/api/notifications/config" {
			limit = configBodyLimit
		}
		if r.ContentLength > limit {
			writeError(w, http.StatusRequestEntityTooLarge, i18n.RequestTooLarge)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
		if err != nil {
			writeError(w, http.StatusBadRequest, i18n.RequestReadFailed)
			return
		}
		if int64(len(body)) > limit {
			writeError(w, http.StatusRequestEntityTooLarge, i18n.RequestTooLarge)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		next.ServeHTTP(w, r)
	})
}

func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'; object-src 'none'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; font-src 'self'; connect-src 'self'; img-src 'self' data:")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		next.ServeHTTP(w, r)
	})
}

func decodeRequestJSON(r *http.Request, target any) error {
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("JSON must contain a single value")
		}
		return err
	}
	return nil
}
