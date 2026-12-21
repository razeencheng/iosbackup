package notification

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestBarkWaitingAuthorizationSendsTimeSensitivePayload(t *testing.T) {
	var payloads []map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode Bark payload: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		payloads = append(payloads, body)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	bark := NewBarkNotifier(BarkConfig{Name: "phone", ServerURL: server.URL, DeviceKey: "key", Enabled: true})
	bark.allowUnsafeTestTarget = true

	authMsg := localizeMessage(Message{
		Type:       BackupWaitingAuthorization,
		Level:      LevelWarning,
		EventCode:  string(BackupWaitingAuthorization),
		DeviceName: "My iPhone",
		DeviceUDID: "u-1",
		BarkLevel:  "timeSensitive",
		BarkGroup:  "iosbackup-auth",
		Params:     map[string]string{"timeout_seconds": "45"},
	}, "zh-CN")
	if err := bark.Send(&authMsg); err != nil {
		t.Fatalf("send auth Bark: %v", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("payload count = %d, want 1", len(payloads))
	}
	if payloads[0]["level"] != "timeSensitive" || payloads[0]["group"] != "iosbackup-auth" {
		t.Fatalf("unexpected Bark urgent fields: %#v", payloads[0])
	}
	if !strings.Contains(payloads[0]["body"], "45 秒") || strings.Contains(payloads[0]["body"], "0 分钟") {
		t.Fatalf("sub-minute timeout rendered poorly: %q", payloads[0]["body"])
	}

	normalMsg := localizeMessage(Message{
		Type:       BackupStart,
		Level:      LevelInfo,
		EventCode:  string(BackupStart),
		DeviceName: "My iPhone",
		DeviceUDID: "u-1",
	}, "en")
	if err := bark.Send(&normalMsg); err != nil {
		t.Fatalf("send normal Bark: %v", err)
	}
	if _, hasLevel := payloads[1]["level"]; hasLevel {
		t.Fatalf("normal Bark message should not set level: %#v", payloads[1])
	}
}

func TestWaitingAuthorizationRuleMigrationAndTemplates(t *testing.T) {
	migrated := MigrateBackupOutcomeRules(map[string][]string{
		string(BackupFailed):         {"Bark_phone"},
		string(BackupCheckAttention): {},
	})
	if got := migrated[string(BackupWaitingAuthorization)]; len(got) != 1 || got[0] != "Bark_phone" {
		t.Fatalf("missing waiting_authorization rule did not inherit BackupFailed: %#v", got)
	}
	explicitOff := MigrateBackupOutcomeRules(map[string][]string{
		string(BackupFailed):               {"Bark_phone"},
		string(BackupWaitingAuthorization): {},
	})
	if got := explicitOff[string(BackupWaitingAuthorization)]; len(got) != 0 {
		t.Fatalf("explicit empty waiting_authorization rule should stay disabled: %#v", got)
	}
	if err := ValidateRules(migrated, []map[string]interface{}{{"name": "Bark_phone"}}); err != nil {
		t.Fatalf("ValidateRules rejected waiting_authorization: %v", err)
	}
	if err := ValidateTemplates(map[string]string{
		string(BackupWaitingAuthorization): "Unlock ${device_name} within ${timeout}",
	}); err != nil {
		t.Fatalf("ValidateTemplates rejected waiting_authorization/${timeout}: %v", err)
	}

	enMsg := localizeMessage(Message{
		Type:       BackupWaitingAuthorization,
		EventCode:  string(BackupWaitingAuthorization),
		DeviceName: "iPad",
		Params:     map[string]string{"timeout_seconds": "300"},
	}, "en")
	if !strings.Contains(enMsg.Content, "5 min") {
		t.Fatalf("en body missing formatted timeout: %q", enMsg.Content)
	}
	if got := formatAuthorizationTimeout("en", "45"); got != "45s" {
		t.Fatalf("formatAuthorizationTimeout(en, 45) = %q, want 45s", got)
	}
	if got := formatAuthorizationTimeout("en", "90"); got != "1m 30s" {
		t.Fatalf("formatAuthorizationTimeout(en, 90) = %q, want 1m 30s", got)
	}
	if got := formatAuthorizationTimeout("zh-CN", "90"); got != "1 分 30 秒" {
		t.Fatalf("formatAuthorizationTimeout(zh-CN, 90) = %q, want 1 分 30 秒", got)
	}
	if got := formatAuthorizationTimeout("zh-CN", "61"); got != "1 分 1 秒" {
		t.Fatalf("formatAuthorizationTimeout(zh-CN, 61) = %q, want 1 分 1 秒", got)
	}
	if got := formatAuthorizationTimeout("zh-CN", "0"); got != "5 分钟" {
		t.Fatalf("formatAuthorizationTimeout(zh-CN, 0) = %q, want 5 分钟", got)
	}
	_ = time.Second
}
