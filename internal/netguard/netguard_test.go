package netguard

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net/netip"
	"testing"
	"time"
)

type fakeResolver map[string][]netip.Addr

func (f fakeResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	return f[host], nil
}

func TestIsAllowedPrivatePrefix(t *testing.T) {
	good := []string{"10.0.0.0/8", "172.16.1.0/24", "192.168.50.42/32", "100.64.0.0/10", "100.100.1.5/32", "fd00::/8"}
	for _, s := range good {
		if !IsAllowedPrivatePrefix(netip.MustParsePrefix(s)) {
			t.Fatalf("expected private prefix %s to be allowed", s)
		}
	}
	bad := []string{"0.0.0.0/0", "10.0.0.0/1", "127.0.0.0/8", "169.254.0.0/16", "fe80::/10", "198.51.100.0/24", "::1/128"}
	for _, s := range bad {
		if IsAllowedPrivatePrefix(netip.MustParsePrefix(s)) {
			t.Fatalf("expected prefix %s to be rejected", s)
		}
	}
}

func TestValidateIPAndURL(t *testing.T) {
	allow := []netip.Prefix{netip.MustParsePrefix("192.168.50.0/24")}
	p := Policy{AllowPrivate: allow}

	for _, blocked := range []string{"127.0.0.1", "::1", "::ffff:127.0.0.1", "0.1.2.3", "169.254.169.254", "fe80::1%en0", "64:ff9b::7f00:1"} {
		if err := ValidateIP(netip.MustParseAddr(blocked), p); !errors.Is(err, ErrTargetDisallowed) {
			t.Fatalf("ValidateIP(%s) = %v, want ErrTargetDisallowed", blocked, err)
		}
	}
	if err := ValidateIP(netip.MustParseAddr("192.168.1.1"), p); !errors.Is(err, ErrPrivateTargetUnlisted) {
		t.Fatalf("unlisted private IP error = %v", err)
	}
	if err := ValidateIP(netip.MustParseAddr("192.168.50.42"), p); err != nil {
		t.Fatalf("allowlisted private IP failed: %v", err)
	}

	if _, err := ValidateURL("https://unlocker.local:8443", p); !errors.Is(err, ErrMDNSUnsupported) {
		t.Fatalf(".local URL error = %v, want ErrMDNSUnsupported", err)
	}
	if _, err := ValidateURL("http://192.168.50.42:8080", p); !errors.Is(err, ErrHTTPSRequired) {
		t.Fatalf("http URL without opt-in error = %v, want ErrHTTPSRequired", err)
	}
	if _, err := ValidateURL("http://192.168.50.42:8080", Policy{AllowPrivate: allow, AllowInsecureHTTP: true}); err != nil {
		t.Fatalf("http URL with opt-in failed: %v", err)
	}
}

func TestSafeDialContextMultiIPFailClosed(t *testing.T) {
	allow := []netip.Prefix{netip.MustParsePrefix("192.168.50.0/24")}
	res := fakeResolver{
		"mixed.example":  {netip.MustParseAddr("192.168.50.10"), netip.MustParseAddr("127.0.0.1")},
		"public.example": {netip.MustParseAddr("192.168.50.10"), netip.MustParseAddr("198.51.100.5")},
	}
	dialMixed := SafeDialContext(Policy{AllowPrivate: allow, Resolver: res})
	if _, err := dialMixed(context.Background(), "tcp", "mixed.example:8443"); !errors.Is(err, ErrTargetDisallowed) {
		t.Fatalf("mixed private+loopback dial = %v, want ErrTargetDisallowed", err)
	}
	dialHTTP := SafeDialContext(Policy{AllowPrivate: allow, AllowInsecureHTTP: true, RequirePrivate: true, Resolver: res})
	if _, err := dialHTTP(context.Background(), "tcp", "public.example:8080"); !errors.Is(err, ErrHTTPSRequired) {
		t.Fatalf("http mixed private+public dial = %v, want ErrHTTPSRequired", err)
	}
}

func TestPinSPKI(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-unlocker"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	canonical := FormatSPKIPin(sum)
	parsed, err := ParseSPKIPin(canonical)
	if err != nil || parsed != sum {
		t.Fatalf("ParseSPKIPin(%q) failed: %v", canonical, err)
	}
	if err := PinSPKI(parsed)([][]byte{der}, nil); err != nil {
		t.Fatalf("matching SPKI rejected: %v", err)
	}
	wrong := parsed
	wrong[0] ^= 0xff
	if err := PinSPKI(wrong)([][]byte{der}, nil); !errors.Is(err, ErrSPKIMismatch) {
		t.Fatalf("mismatched SPKI = %v, want ErrSPKIMismatch", err)
	}
}
