package app

import (
	"testing"
	"time"
)

func TestWiFiProgressSampling(t *testing.T) {
	a := &backupActivity{}
	start := time.Unix(100, 0)
	send := func(sec int, s string) backupProgressUpdate {
		u, hidden := a.observe("IOSBK_ACTIVITY "+s, "STDERR", start.Add(time.Duration(sec)*time.Second))
		if !hidden {
			t.Fatal("internal event leaked")
		}
		return u
	}
	send(0, "0 waiting_authorization")
	send(100, "1 receiving")
	send(101, "1000001 receiving")
	if u := send(102, "2000001 receiving"); u.ReceiveRate != 1000000 {
		t.Fatalf("rate=%d", u.ReceiveRate)
	}
	if u := send(104, "2000001 receiving"); u.ReceiveRate != 0 || !u.LastActivityAt.IsZero() {
		t.Fatal("duplicate refreshed activity")
	}
	if u := send(105, "10 receiving"); u.Phase != "" {
		t.Fatal("accepted stale sample")
	}
	if u := send(120, "4000001 receiving"); u.ReceiveRate >= 0 {
		t.Fatal("averaged across idle gap")
	}
	send(121, "4000002 waiting_device")
	send(122, "5000002 sending")
	if u := send(124, "6000002 receiving"); u.ReceiveRate != 0 {
		t.Fatal("counted sent bytes")
	}
}
func TestWiFiOutputFiltering(t *testing.T) {
	a := &backupActivity{}
	now := time.Now()
	u, hide := a.observe("Receiving  /private/file", "STDOUT", now)
	if !hide || u.Phase != "receiving" || u.LastActivityAt.IsZero() {
		t.Fatal("fallback activity lost")
	}
	a.observe("IOSBK_ACTIVITY 7 receiving", "STDERR", now)
	for _, line := range []string{"Receiving  /private/file", "Sending  /private/file", "Receiving /private/Backup [###] 50%"} {
		u, hide = a.observe(line, "STDOUT", now.Add(time.Minute))
		if !hide || u.OverallPercent != nil || !u.LastActivityAt.IsZero() || !a.last.Equal(now) {
			t.Fatal("filename affected activity")
		}
	}
	progress := "Backup     [###]  35%"
	u, hide = a.observe(progress, "STDOUT", now)
	if !hide || u.OverallPercent == nil || *u.OverallPercent != 35 {
		t.Fatal("missing progress")
	}
	u, hide = a.observe(progress, "STDOUT", now)
	if !hide || u.OverallPercent != nil {
		t.Fatal("duplicate progress")
	}
	_, hide = a.observe("ErrorCode 208: Device locked (MBErrorDomain/208)", "STDOUT", now)
	if hide || !a.diagnosedDeviceLocked() {
		t.Fatal("missing error")
	}
	a.observe("Backup Successful.", "STDOUT", now)
	if !a.success {
		t.Fatal("missing success")
	}
}
