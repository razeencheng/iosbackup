package autoauth

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"iosbackup/internal/netguard"
	"iosbackup/internal/webhooksig"
)

// localBypassResolver maps a synthetic hostname to an allowlisted RFC 1918 IP, while
// a custom transport rewrites dials to the local httptest.Server listener cleanly.
func newTestReceiverClient(t *testing.T, srv *httptest.Server, spki string, replayMode string, hmacSecret []byte) *Client {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	allow := []netip.Prefix{netip.MustParsePrefix("192.168.50.0/24")}
	c, err := NewClient(ClientConfig{
		Endpoint:     "https://192.168.50.42:" + u.Port(),
		TLSMode:      TLSModePinnedSPKI,
		SPKISHA256:   spki,
		ReplayMode:   replayMode,
		AllowPrivate: allow,
		HMACPrimary:  hmacSecret,
		Timeout:      2 * time.Second,
		ProbeTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	// Redirect the validated private-IP dial to the local httptest listener so unit tests
	// exercise real TLS + SPKI pinning + redirects without touching external interfaces.
	tr := c.httpClient.Transport.(*http.Transport)
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, u.Host)
	}
	return c
}

func serverSPKIPin(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	sum := sha256.Sum256(srv.Certificate().RawSubjectPublicKeyInfo)
	return netguard.FormatSPKIPin(sum)
}

func TestClientChallengeUnlockConfirmAndShareIsolation(t *testing.T) {
	hmacKey, _ := webhooksig.ParseSecret("whsec_QEFCQ0RFRkdISUpLTE1OT1BRUlNUVVZXWFlaW1xdXl8=")
	shareB, _ := ParseShareB("ICEiIyQlJicoKSorLC0uLzAxMjM0NTY3ODk6Ozw9Pj8=")
	devHash := DeviceIDHash("demo-iphone-rfc17-vector-01")

	var unlockHits atomic.Int32
	var sawShareOnNonUnlock atomic.Bool

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		id := r.Header.Get(webhooksig.HeaderWebhookID)
		ts := r.Header.Get(webhooksig.HeaderWebhookTS)
		sig := r.Header.Get(webhooksig.HeaderWebhookSig)
		var tsInt int64
		if err := json.Unmarshal([]byte(ts), &tsInt); err != nil {
			http.Error(w, "bad ts", 401)
			return
		}
		if err := webhooksig.Verify(id, tsInt, body, sig, hmacKey); err != nil {
			http.Error(w, "bad sig", 401)
			return
		}
		if r.URL.Path != "/v1/auth/unlock" && r.Header.Get(HeaderAuthShare) != "" {
			sawShareOnNonUnlock.Store(true)
		}

		switch r.URL.Path {
		case "/v1/status":
			_ = json.NewEncoder(w).Encode(StatusResponse{
				ProtocolVersion: 1, Receiver: "esp32c3-ble-hid", ReplayMode: "challenge",
				BLEBonded: true, BLEConnected: true, BLEEncrypted: true,
			})
		case "/v1/auth/challenge":
			_ = json.NewEncoder(w).Encode(ChallengeResponse{Challenge: "8PHy8/T19vf4+fr7/P3+/w==", ExpiresInSec: 15})
		case "/v1/auth/unlock":
			n := unlockHits.Add(1)
			if r.Header.Get(HeaderAuthShare) == "" {
				w.WriteHeader(403)
				return
			}
			if n == 1 {
				// First attempt simulates expired challenge -> client refreshes once.
				w.WriteHeader(401)
				_ = json.NewEncoder(w).Encode(ErrorResponse{ErrorCode: "challenge_expired"})
				return
			}
			w.WriteHeader(202)
			_ = json.NewEncoder(w).Encode(UnlockResponse{Status: "accepted", JobID: "job1", KeystrokesSent: true, FuseCount: 1, FuseMax: 2})
		case "/v1/auth/confirmed":
			_ = json.NewEncoder(w).Encode(ConfirmedResponse{Status: "confirmed", FuseCount: 0, FuseLocked: false})
		case "/v1/auth/aborted":
			_ = json.NewEncoder(w).Encode(AbortedResponse{Status: "aborted", FuseCount: 1, FuseLocked: false})
		}
	}))
	defer srv.Close()

	client := newTestReceiverClient(t, srv, serverSPKIPin(t, srv), ReplayModeChallenge, hmacKey)
	st, err := client.Status(context.Background())
	if err != nil || !st.BLEEncrypted {
		t.Fatalf("Status = (%+v, %v)", st, err)
	}
	uresp, err := client.Unlock(context.Background(), UnlockRequest{
		JobID: "job1", DeviceIDHash: devHash, KeyID: "k1", TriggerMode: SourceAutomatic, AuthorizationTimeoutSec: 300,
	}, shareB)
	if err != nil || !uresp.KeystrokesSent || unlockHits.Load() != 2 {
		t.Fatalf("Unlock = (%+v, %v), hits=%d", uresp, err, unlockHits.Load())
	}
	cresp, err := client.Confirmed(context.Background(), ConfirmedRequest{JobID: "job1", DeviceIDHash: devHash, Trigger: TriggerTransferStarted})
	if err != nil || cresp.FuseCount != 0 {
		t.Fatalf("Confirmed = (%+v, %v)", cresp, err)
	}
	if _, err := client.Aborted(context.Background(), AbortedRequest{JobID: "job1", DeviceIDHash: devHash, Reason: AbortReasonDeviceLocked}); err != nil {
		t.Fatalf("Aborted failed: %v", err)
	}
	if sawShareOnNonUnlock.Load() {
		t.Fatal("X-IOSBK-Auth-Share must NEVER be sent on non-unlock endpoints")
	}
}

func TestClientRejectsWrongSPKIRedirectsAndDoesNotRetryTimeout(t *testing.T) {
	hmacKey, _ := webhooksig.ParseSecret("whsec_QEFCQ0RFRkdISUpLTE1OT1BRUlNUVVZXWFlaW1xdXl8=")
	shareB, _ := ParseShareB("ICEiIyQlJicoKSorLC0uLzAxMjM0NTY3ODk6Ozw9Pj8=")
	devHash := DeviceIDHash("demo-iphone-rfc17-vector-01")

	var unlockHits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/status":
			http.Redirect(w, r, "https://example.com/steal", http.StatusFound)
		case "/v1/auth/unlock":
			unlockHits.Add(1)
			time.Sleep(400 * time.Millisecond)
			w.WriteHeader(202)
		}
	}))
	defer srv.Close()

	// 1. Wrong SPKI pin rejected.
	wrongPin := "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	badClient := newTestReceiverClient(t, srv, wrongPin, ReplayModeTimestamp, hmacKey)
	if _, err := badClient.Status(context.Background()); !errors.Is(err, netguard.ErrSPKIMismatch) {
		t.Fatalf("wrong SPKI error = %v, want ErrSPKIMismatch", err)
	}

	// 2. 302 redirect rejected without following.
	goodClient := newTestReceiverClient(t, srv, serverSPKIPin(t, srv), ReplayModeTimestamp, hmacKey)
	if _, err := goodClient.Status(context.Background()); !errors.Is(err, netguard.ErrRedirectDisallowed) {
		t.Fatalf("redirect error = %v, want ErrRedirectDisallowed", err)
	}

	// 3. Transport timeout after write: strictly 1 attempt + ErrUnlockUncertain + no Share_B in error text.
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	_, err := goodClient.Unlock(ctx, UnlockRequest{
		JobID: "job-timeout", DeviceIDHash: devHash, KeyID: "k1", TriggerMode: SourceAutomatic,
	}, shareB)
	if !errors.Is(err, ErrUnlockUncertain) {
		t.Fatalf("timeout after write error = %v, want ErrUnlockUncertain", err)
	}
	if unlockHits.Load() != 1 {
		t.Fatalf("unlock retries = %d, want strictly 1", unlockHits.Load())
	}
	if strings.Contains(err.Error(), "ICEiIyQl") {
		t.Fatal("error leaked Share_B")
	}
}

func TestClientConfirmedRejectsEmptyMalformedOrIncompleteBodies(t *testing.T) {
	hmacKey, _ := webhooksig.ParseSecret("whsec_QEFCQ0RFRkdISUpLTE1OT1BRUlNUVVZXWFlaW1xdXl8=")
	devHash := DeviceIDHash("demo-iphone-rfc17-vector-01")

	bodies := []struct {
		name string
		body string
	}{
		{name: "empty", body: ""},
		{name: "null", body: "null"},
		{name: "empty_object", body: "{}"},
		{name: "missing_fuse_fields", body: `{"status":"ok"}`},
		{name: "missing_status", body: `{"fuse_count":0,"fuse_locked":false}`},
		{name: "error_status", body: `{"status":"error","fuse_count":0,"fuse_locked":false}`},
		{name: "negative_fuse_count", body: `{"status":"ok","fuse_count":-1,"fuse_locked":false}`},
	}

	for _, tc := range bodies {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/auth/confirmed" {
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(tc.body))
					return
				}
				http.NotFound(w, r)
			}))
			defer srv.Close()

			c := newTestReceiverClient(t, srv, serverSPKIPin(t, srv), ReplayModeTimestamp, hmacKey)
			if resp, err := c.Confirmed(context.Background(), ConfirmedRequest{
				JobID: "job-bad-confirm", DeviceIDHash: devHash, Trigger: TriggerTransferStarted,
			}); err == nil {
				t.Fatalf("Confirmed(%s) unexpectedly succeeded with %+v", tc.name, resp)
			}
		})
	}
}
