package notification

import (
	"strings"
	"testing"
	"time"
)

func TestBackupStaleNotificationLocalizationValidationAndMigration(t *testing.T) {
	// 1. Default rule migration inherits backup_failed when backup_stale is absent, respects explicit []
	migrated := MigrateBackupOutcomeRules(map[string][]string{
		string(BackupFailed): {"Bark_phone"},
	})
	if got := migrated[string(BackupStale)]; len(got) != 1 || got[0] != "Bark_phone" {
		t.Fatalf("migrated backup_stale = %#v, want [Bark_phone]", got)
	}
	explicitOff := MigrateBackupOutcomeRules(map[string][]string{
		string(BackupFailed): {"Bark_phone"},
		string(BackupStale):  {},
	})
	if got := explicitOff[string(BackupStale)]; len(got) != 0 {
		t.Fatalf("explicit off backup_stale = %#v, want empty", got)
	}

	// 2. Template & rule validation accept backup_stale and its variables
	if err := ValidateTemplates(map[string]string{
		string(BackupStale): "Overdue: ${device_name} ${days_since_backup}/${stale_threshold_days}",
	}); err != nil {
		t.Fatalf("ValidateTemplates(backup_stale): %v", err)
	}
	if err := ValidateRules(
		map[string][]string{string(BackupStale): {"Bark_phone"}},
		[]map[string]interface{}{{"name": "Bark_phone"}},
	); err != nil {
		t.Fatalf("ValidateRules(backup_stale): %v", err)
	}

	// 3. Bilingual default localization renders days_since_backup and stale_threshold_days
	for _, lang := range []string{"en", "zh-CN"} {
		msg := localizeMessage(Message{
			Type:       BackupStale,
			Level:      LevelWarning,
			EventCode:  string(BackupStale),
			DeviceName: "My iPhone",
			DeviceUDID: "TEST-UDID",
			Timestamp:  time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
			Params: map[string]string{
				"days_since_backup":    "10",
				"stale_threshold_days": "7",
			},
		}, lang)
		if !strings.Contains(msg.Content, "My iPhone") || !strings.Contains(msg.Content, "10") || !strings.Contains(msg.Content, "7") {
			t.Fatalf("lang=%s unexpected content: %q", lang, msg.Content)
		}
		if strings.Contains(msg.Content, "${") {
			t.Fatalf("lang=%s unexpanded placeholder in content: %q", lang, msg.Content)
		}
	}

	// 4. Test message support
	mgr := NewManager(Options{WorkerCount: 1})
	defer mgr.Close()
	testMsg := mgr.NewTestMessage(BackupStale)
	if testMsg == nil || testMsg.Type != BackupStale || testMsg.Level != LevelWarning {
		t.Fatalf("NewTestMessage(BackupStale) = %#v", testMsg)
	}
}
