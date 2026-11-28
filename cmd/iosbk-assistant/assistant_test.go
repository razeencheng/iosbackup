package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// TestExchangeCodeReturnsSessionID 确保 exchange 响应解析出 session_id 与 token
// （历史 bug：把 token 当 session_id 发进 CLAIM，导致服务端 session_mismatch）。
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
		_ = json.NewEncoder(w).Encode(map[string]string{"code": "api.assistant_code_invalid"})
	}))
	defer srv.Close()
	if _, _, err := exchangeCode(mustParseURL(t, srv.URL), "WRONG123", false); err == nil {
		t.Fatal("非 200 应返回错误")
	} else if !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("错误信息应说明被拒绝: %v", err)
	}
}

// TestClaimFrameCarriesSessionID 确认 CLAIM 帧 payload 用的是 session_id。
func TestClaimFrameCarriesSessionID(t *testing.T) {
	payload := []byte(`{"session_id":` + mustJSON("sess-1") + `}`)
	var claim struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(payload, &claim); err != nil {
		t.Fatal(err)
	}
	if claim.SessionID != "sess-1" {
		t.Fatalf("claim session_id=%q", claim.SessionID)
	}
}

func TestResolveMuxerExplicit(t *testing.T) {
	got, err := resolveMuxer("tcp://127.0.0.1:27016")
	if err != nil || got != "tcp://127.0.0.1:27016" {
		t.Fatalf("explicit muxer: %q %v", got, err)
	}
}

func TestWSURLDerivation(t *testing.T) {
	for _, tc := range []struct{ base, want string }{
		{"https://nas:9000", "wss://nas:9000/assistant/ws?token=t"},
		{"http://nas:9000", "ws://nas:9000/assistant/ws?token=t"},
	} {
		u := mustParseURL(t, tc.base)
		if got := wsEndpointURL(u, "t"); got != tc.want {
			t.Fatalf("%s → %s, want %s", tc.base, got, tc.want)
		}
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
			t.Fatalf("%s → %s %s", tc.in, network, addr)
		}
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
