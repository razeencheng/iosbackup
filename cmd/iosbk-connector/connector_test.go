package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"iosbackup/internal/connector"
)

func TestExchangeCodeReturnsSessionID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != exchangePath {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		var body struct {
			Code string `json:"code"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		if body.Code != "ABCD2345" {
			t.Errorf("code not forwarded: %q", body.Code)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"session_id": "sess-1", "token": "tok-1"})
	}))
	defer srv.Close()

	u := mustParseURL(t, srv.URL)
	sid, token, err := exchangeCode(u, "ABCD2345", false)
	if err != nil {
		t.Fatalf("exchangeCode: %v", err)
	}
	if sid != "sess-1" || token != "tok-1" {
		t.Fatalf("got sid=%q token=%q", sid, token)
	}
}

func TestExchangeCodeRejectsBadCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": "api.connector_code_invalid"})
	}))
	defer srv.Close()
	if _, _, err := exchangeCode(mustParseURL(t, srv.URL), "WRONG123", false); err == nil {
		t.Fatal("non-200 response must return error")
	} else if !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestExchangeCodeHintsOnHTMLProxyAndStatusCodes(t *testing.T) {
	t.Run("html_sso_intercept", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<!-- Authelia -->\n<!doctype html><html></html>"))
		}))
		defer srv.Close()
		_, _, err := exchangeCode(mustParseURL(t, srv.URL), "ABCD2345", false)
		if err == nil || !strings.Contains(err.Error(), "reverse proxy") || !strings.Contains(err.Error(), "/connector/ws") {
			t.Fatalf("expected reverse proxy bypass guidance, got %v", err)
		}
	})

	t.Run("disabled_403", func(t *testing.T) {
		err := exchangeRejectedError(http.StatusForbidden, "")
		if !strings.Contains(err.Error(), "IOSBK_CONNECTOR_ENABLED=true") {
			t.Fatalf("expected enablement hint, got %v", err)
		}
	})

	t.Run("consumed_409", func(t *testing.T) {
		err := exchangeRejectedError(http.StatusConflict, "")
		if !strings.Contains(err.Error(), "already used") {
			t.Fatalf("expected already-used hint, got %v", err)
		}
	})

	t.Run("ws_upgrade_hints", func(t *testing.T) {
		if err := wsUpgradeRejectedError(http.StatusConflict); !strings.Contains(err.Error(), "already active") {
			t.Fatalf("expected busy tunnel hint, got %v", err)
		}
		if err := wsUpgradeRejectedError(http.StatusFound); !strings.Contains(err.Error(), "reverse proxy") {
			t.Fatalf("expected redirect proxy hint, got %v", err)
		}
	})
}

func TestMuxerUnavailableErrorPerPlatform(t *testing.T) {
	winErr := muxerUnavailableError("windows").Error()
	if !strings.Contains(winErr, "Apple Devices") || !strings.Contains(winErr, "iTunes") || !strings.Contains(winErr, "9NP83LWLPZ9K") {
		t.Fatalf("windows muxer hint missing Apple Devices / iTunes guidance: %s", winErr)
	}
	linuxErr := muxerUnavailableError("linux").Error()
	if !strings.Contains(linuxErr, "sudo apt install usbmuxd") || !strings.Contains(linuxErr, "systemctl") {
		t.Fatalf("linux muxer hint missing usbmuxd guidance: %s", linuxErr)
	}
	macErr := muxerUnavailableError("darwin").Error()
	if !strings.Contains(macErr, "macOS includes usbmuxd") || strings.Contains(macErr, "apt install") {
		t.Fatalf("macOS muxer hint unexpected: %s", macErr)
	}
}

func TestWSEndpointAndDefaultPorts(t *testing.T) {
	for _, tc := range []struct{ base, wantURL, wantAddr string }{
		{"https://nas.example.com", "wss://nas.example.com/connector/ws", "nas.example.com:443"},
		{"http://nas.local", "ws://nas.local/connector/ws", "nas.local:80"},
		{"https://nas.local:9000", "wss://nas.local:9000/connector/ws", "nas.local:9000"},
		{"https://[::1]", "wss://[::1]/connector/ws", "[::1]:443"},
		{"http://[::1]:8080", "ws://[::1]:8080/connector/ws", "[::1]:8080"},
	} {
		u := mustParseURL(t, tc.base)
		gotURL := wsEndpointURL(u)
		if gotURL != tc.wantURL {
			t.Fatalf("%s -> url %q, want %q", tc.base, gotURL, tc.wantURL)
		}
		wsU := mustParseURL(t, gotURL)
		gotAddr, err := wsDialAddress(wsU)
		if err != nil || gotAddr != tc.wantAddr {
			t.Fatalf("%s -> addr %q err=%v, want %q", gotURL, gotAddr, err, tc.wantAddr)
		}
	}
}

func TestResolveMuxerClosesProbeConnection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket probe test is non-Windows")
	}
	dir, err := os.MkdirTemp("", "mx-")
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "u")
	if len(sock) > 96 {
		_ = os.RemoveAll(dir)
		dir, err = os.MkdirTemp("/tmp", "mx-")
		if err != nil {
			t.Fatal(err)
		}
		sock = filepath.Join(dir, "u")
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	closed := make(chan struct{}, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var buf [1]byte
		_, _ = conn.Read(buf[:])
		closed <- struct{}{}
	}()

	orig := defaultUnixMuxerAddr
	defaultUnixMuxerAddr = "unix://" + sock
	defer func() { defaultUnixMuxerAddr = orig }()

	got, err := resolveMuxer("")
	if err != nil || got != "unix://"+sock {
		t.Fatalf("resolveMuxer: %q %v", got, err)
	}
	<-closed
}

func TestResolveMuxerExplicit(t *testing.T) {
	got, err := resolveMuxer("tcp://127.0.0.1:27016")
	if err != nil || got != "tcp://127.0.0.1:27016" {
		t.Fatalf("explicit muxer: %q %v", got, err)
	}
}

func TestParseAddr(t *testing.T) {
	for _, tc := range []struct{ in, network, addr string }{
		{"tcp://127.0.0.1:27015", "tcp", "127.0.0.1:27015"},
		{"unix:///var/run/usbmuxd", "unix", "/var/run/usbmuxd"},
		{"192.0.2.10:27015", "tcp", "192.0.2.10:27015"},
	} {
		network, addr := parseAddr(tc.in)
		if network != tc.network || addr != tc.addr {
			t.Fatalf("%s -> %s %s", tc.in, network, addr)
		}
	}
}

func TestWSDialSendsBearerHeaderNotQueryToken(t *testing.T) {
	var gotAuth, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotQuery = r.URL.RawQuery
		key := r.Header.Get("Sec-WebSocket-Key")
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + connector.ComputeWebSocketAccept(key) + "\r\n\r\n")
		_ = rw.Flush()
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + wsPath
	client, err := wsDial(wsURL, "secret-token-123", false)
	if err != nil {
		t.Fatalf("wsDial: %v", err)
	}
	_ = client.Close()
	if gotAuth != "Bearer secret-token-123" {
		t.Fatalf("Authorization=%q, want Bearer secret-token-123", gotAuth)
	}
	if gotQuery != "" {
		t.Fatalf("unexpected query string %q", gotQuery)
	}
}

func TestWSDialRejectsMissingUpgradeHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Sec-WebSocket-Key")
		hj := w.(http.Hijacker)
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nSec-WebSocket-Accept: " + connector.ComputeWebSocketAccept(key) + "\r\n\r\n")
		_ = rw.Flush()
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + wsPath
	if _, err := wsDial(wsURL, "tok", false); err == nil {
		t.Fatal("expected wsDial to reject 101 missing Upgrade/Connection headers")
	}
}

func TestWSClientReadTimeoutFiresOnSilentServer(t *testing.T) {
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	c := &wsClient{conn: left, br: newBufReader(left)}
	c.SetReadTimeout(40 * time.Millisecond)
	if _, _, err := c.readMessage(); err == nil {
		t.Fatal("expected read timeout on silent server")
	}
}

func TestWSClientReadMessageRejectsMalformedFrames(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
	}{
		{"64bit_msb_overflow", []byte{0x82, 0x7F, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}},
		{"fragmented_frame", []byte{0x02, 0x01, 'a'}},
		{"masked_server_frame", []byte{0x82, 0x81, 0x01, 0x02, 0x03, 0x04, 'a'}},
		{"oversized_control_frame", []byte{0x89, 0x7E, 0x00, 0x7E}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			left, right := net.Pipe()
			defer left.Close()
			defer right.Close()
			c := &wsClient{conn: left, br: newBufReader(bytes.NewReader(tc.raw))}
			if _, _, err := c.readMessage(); err == nil {
				t.Fatalf("%s: expected error", tc.name)
			}
		})
	}
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
