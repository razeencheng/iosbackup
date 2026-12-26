package netguard

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

var (
	ErrInvalidURL            = errors.New("netguard: invalid outbound URL")
	ErrHTTPSRequired         = errors.New("netguard: https is required")
	ErrMDNSUnsupported       = errors.New("netguard: .local mDNS hostnames are unsupported")
	ErrTargetDisallowed      = errors.New("netguard: target IP is disallowed")
	ErrPrivateTargetUnlisted = errors.New("netguard: private IP is not in allowlist CIDRs")
	ErrRedirectDisallowed    = errors.New("netguard: HTTP redirects are disabled")
	ErrSPKIInvalid           = errors.New("netguard: invalid SPKI SHA-256 pin")
	ErrSPKIMismatch          = errors.New("netguard: peer certificate SPKI pin mismatch")
)

var allowedPrivateRanges = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("fc00::/7"),
}

var blockedSpecialRanges = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
}

// Resolver matches *net.Resolver for deterministic testing.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Policy controls outbound URL and IP checks.
type Policy struct {
	AllowPrivate      []netip.Prefix
	AllowInsecureHTTP bool
	RequirePrivate    bool
	Resolver          Resolver
	Dialer            *net.Dialer
}

// NormalizePrivatePrefix validates p against RFC 1918, RFC 6598 (CGNAT), or RFC 4193 (ULA)
// and unmaps IPv4-mapped IPv6 prefixes so stored prefixes match ValidateIP's unmapped addresses.
func NormalizePrivatePrefix(p netip.Prefix) (netip.Prefix, bool) {
	if !p.IsValid() || p.Addr().Zone() != "" {
		return netip.Prefix{}, false
	}
	p = p.Masked()
	addr := p.Addr().Unmap()
	bits := p.Bits()
	if p.Addr().Is4In6() {
		bits -= 96
		if bits < 0 {
			return netip.Prefix{}, false
		}
		p = netip.PrefixFrom(addr, bits).Masked()
	}
	for _, r := range allowedPrivateRanges {
		if r.Addr().Is4() == p.Addr().Is4() && p.Bits() >= r.Bits() && r.Contains(p.Addr()) {
			return p, true
		}
	}
	return netip.Prefix{}, false
}

// ClonePrefixes returns a defensive, masked copy of prefixes (unmapping 4-in-6 prefixes).
func ClonePrefixes(prefixes []netip.Prefix) []netip.Prefix {
	if len(prefixes) == 0 {
		return nil
	}
	out := make([]netip.Prefix, len(prefixes))
	for i, p := range prefixes {
		p = p.Masked()
		if p.Addr().Is4In6() && p.Bits() >= 96 {
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96).Masked()
		}
		out[i] = p
	}
	return out
}

// IsAllowedPrivatePrefix reports whether p is strictly contained within RFC 1918,
// RFC 6598 (CGNAT/Tailscale), or RFC 4193 ULA private ranges.
func IsAllowedPrivatePrefix(p netip.Prefix) bool {
	_, ok := NormalizePrivatePrefix(p)
	return ok
}

func isAllowedPrivateAddr(addr netip.Addr) bool {
	for _, r := range allowedPrivateRanges {
		if r.Contains(addr) {
			return true
		}
	}
	return false
}

func isBlockedSpecialAddr(addr netip.Addr) bool {
	if addr.IsUnspecified() || addr.IsLoopback() || addr.IsMulticast() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsInterfaceLocalMulticast() {
		return true
	}
	for _, r := range blockedSpecialRanges {
		if r.Contains(addr) {
			return true
		}
	}
	return false
}

// IsMDNSHost reports whether host uses the link-local .local mDNS domain.
func IsMDNSHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	return h == "local" || strings.HasSuffix(h, ".local")
}

// ValidateIP checks whether addr is allowed by policy.
func ValidateIP(addr netip.Addr, policy Policy) error {
	if !addr.IsValid() || addr.Zone() != "" {
		return ErrTargetDisallowed
	}
	addr = addr.Unmap()
	if isBlockedSpecialAddr(addr) {
		return ErrTargetDisallowed
	}
	if isAllowedPrivateAddr(addr) {
		for _, p := range policy.AllowPrivate {
			if p.Contains(addr) {
				return nil
			}
		}
		return ErrPrivateTargetUnlisted
	}
	if policy.RequirePrivate {
		return ErrHTTPSRequired
	}
	return nil
}

// ValidateURL validates an outbound URL before dialing.
func ValidateURL(rawURL string, policy Policy) (*url.URL, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" || len(rawURL) > 4096 {
		return nil, ErrInvalidURL
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
		return nil, ErrInvalidURL
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && scheme != "http" {
		return nil, ErrInvalidURL
	}
	if scheme == "http" && !policy.AllowInsecureHTTP {
		return nil, ErrHTTPSRequired
	}
	host := parsed.Hostname()
	if host == "" {
		return nil, ErrInvalidURL
	}
	if IsMDNSHost(host) {
		return nil, ErrMDNSUnsupported
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		ipPolicy := policy
		if scheme == "http" {
			ipPolicy.RequirePrivate = true
		}
		if err := ValidateIP(addr, ipPolicy); err != nil {
			return nil, err
		}
	}
	return parsed, nil
}

// SafeDialContext resolves all IPs, fails closed if any IP violates policy,
// and dials the validated IP literal directly to prevent DNS rebinding.
func SafeDialContext(policy Policy) func(ctx context.Context, network, address string) (net.Conn, error) {
	allow := ClonePrefixes(policy.AllowPrivate)
	resolver := policy.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	dialer := policy.Dialer
	if dialer == nil {
		dialer = &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	}
	p := Policy{
		AllowPrivate:      allow,
		AllowInsecureHTTP: policy.AllowInsecureHTTP,
		RequirePrivate:    policy.RequirePrivate,
	}

	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidURL, err)
		}
		if IsMDNSHost(host) {
			return nil, ErrMDNSUnsupported
		}

		var addrs []netip.Addr
		if ip, err := netip.ParseAddr(host); err == nil {
			addrs = []netip.Addr{ip}
		} else {
			addrs, err = resolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			if len(addrs) == 0 {
				return nil, ErrTargetDisallowed
			}
		}

		for _, ip := range addrs {
			if err := ValidateIP(ip, p); err != nil {
				return nil, err
			}
		}

		var lastErr error
		for _, ip := range addrs {
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
}

// NoRedirect disables following HTTP 3xx redirects.
func NoRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// ParseSPKIPin parses "sha256:<44-char StdB64>" or "sha256:<64-char hex>".
func ParseSPKIPin(raw string) ([32]byte, error) {
	var out [32]byte
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "sha256:") {
		return out, ErrSPKIInvalid
	}
	val := strings.TrimPrefix(s, "sha256:")
	if len(val) == 64 {
		decoded, err := hex.DecodeString(val)
		if err == nil && len(decoded) == 32 {
			copy(out[:], decoded)
			return out, nil
		}
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(val)
	if err != nil || len(decoded) != 32 {
		return out, ErrSPKIInvalid
	}
	copy(out[:], decoded)
	return out, nil
}

// FormatSPKIPin returns canonical "sha256:<StdBase64>".
func FormatSPKIPin(sum [32]byte) string {
	return "sha256:" + base64.StdEncoding.EncodeToString(sum[:])
}

// PinSPKI returns a tls.Config.VerifyPeerCertificate callback pinning the leaf SPKI SHA-256.
func PinSPKI(expected [32]byte) func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
	return func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if len(rawCerts) == 0 {
			return ErrSPKIMismatch
		}
		leaf, err := x509.ParseCertificate(rawCerts[0])
		if err != nil {
			return fmt.Errorf("%w: %v", ErrSPKIMismatch, err)
		}
		sum := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
		if subtle.ConstantTimeCompare(sum[:], expected[:]) != 1 {
			return ErrSPKIMismatch
		}
		return nil
	}
}
