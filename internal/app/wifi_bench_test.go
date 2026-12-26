package app

import (
	"testing"
	"time"
)

func BenchmarkWiFiSmallFiles(b *testing.B) {
	app := &application{}
	act := &backupActivity{}
	now := time.Now()
	act.observe("IOSBK_ACTIVITY 10 receiving", "STDERR", now)
	lines := []string{"Receiving  .../Documents/Inbox/asset-0123456789", "Backup     [..........                     ]  33%"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, line := range lines {
			app.observeBackupMode("device", "job", line, "STDOUT")
			act.observe(line, "STDOUT", now)
		}
	}
}
