package backupstore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRebindWorkJobPreservesRealJobIDAcrossCommit(t *testing.T) {
	storeDir := filepath.Join(t.TempDir(), "store")
	udid := "TEST-REBIND-01"
	storeID, err := NewID()
	if err != nil {
		t.Fatal(err)
	}
	s, err := Create(storeDir, udid, storeID, time.Now().UTC())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer s.Close()

	// Colons in job ID must be rejected by jobPattern.
	if _, err := s.NewWork("warm:invalid"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for colon jobID in NewWork, got %v", err)
	}

	warmJobID := "warm-" + storeID
	work, err := s.NewWork(warmJobID)
	if err != nil {
		t.Fatalf("NewWork(%q): %v", warmJobID, err)
	}
	if err := os.MkdirAll(work.Directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work.Directory, "Info.plist"), []byte("<plist><dict/></plist>"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Invalid newJobID must be rejected without corrupting tx.
	if err := s.RebindWorkJob(work.ID, "bkp:colon"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for colon newJobID, got %v", err)
	}

	realJobID := "bkp-real-job-42"
	if err := s.RebindWorkJob(work.ID, realJobID); err != nil {
		t.Fatalf("RebindWorkJob: %v", err)
	}

	epochID, _ := NewID()
	genID, _ := NewID()
	now := time.Now().UTC()
	pt := Point{
		EpochID:     epochID,
		Generation:  Generation{ID: genID, Kind: "unencrypted", CreatedAt: now},
		CompletedAt: now,
		Day:         now.Format("2006-01-02"),
		Timezone:    "UTC",
		State:       "normal",
		Check:       Check{Scope: "quick", State: "passed", CheckedAt: now},
	}
	if err := s.StageSealing(work.ID, pt); err != nil {
		t.Fatalf("StageSealing: %v", err)
	}

	// Once in sealing phase, RebindWorkJob must reject with ErrConflict.
	if err := s.RebindWorkJob(work.ID, "bkp-late-job"); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for sealing work, got %v", err)
	}

	saved, err := s.Commit(context.Background(), work.ID, pt)
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if saved.JobID != realJobID {
		t.Fatalf("saved.JobID = %q, want %q", saved.JobID, realJobID)
	}

	// Re-open store and Recover to confirm strict JSON schema compatibility.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(storeDir, udid, storeID)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	if _, err := s2.Recover(context.Background()); err != nil {
		t.Fatalf("Recover after rebind commit: %v", err)
	}
	snap, err := s2.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if got := snap.Points[saved.ID].JobID; got != realJobID {
		t.Fatalf("reloaded point JobID = %q, want %q", got, realJobID)
	}

	// ExplicitDelete work must also reject RebindWorkJob with ErrConflict.
	workDel, err := s2.NewWork("warm-delete-check")
	if err != nil {
		t.Fatalf("NewWork workDel: %v", err)
	}
	tx, err := s2.readTransaction(workDel.ID)
	if err != nil {
		t.Fatalf("readTransaction: %v", err)
	}
	tx.ExplicitDelete = true
	if err := s2.saveTransaction(tx); err != nil {
		t.Fatalf("saveTransaction: %v", err)
	}
	if err := s2.RebindWorkJob(workDel.ID, "bkp-should-fail"); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for ExplicitDelete work, got %v", err)
	}

	// Active HoldWorkWriter LOCK_SH must block RebindWorkJob with ErrBusy.
	workLocked, err := s2.NewWork("warm-locked-check")
	if err != nil {
		t.Fatalf("NewWork workLocked: %v", err)
	}
	if err := os.MkdirAll(workLocked.Directory, 0o700); err != nil {
		t.Fatal(err)
	}
	holder, err := s2.HoldWorkWriter(workLocked.ID)
	if err != nil {
		t.Fatalf("HoldWorkWriter: %v", err)
	}
	if err := s2.RebindWorkJob(workLocked.ID, "bkp-blocked"); !errors.Is(err, ErrBusy) {
		holder.Close()
		t.Fatalf("expected ErrBusy while writer holds LOCK_SH, got %v", err)
	}
	holder.Close()
	if err := s2.RebindWorkJob(workLocked.ID, "bkp-unblocked"); err != nil {
		t.Fatalf("RebindWorkJob after releasing LOCK_SH failed: %v", err)
	}
}

func TestStoreProbeCloneTransactionalAndCrashRecoverable(t *testing.T) {
	storeDir := filepath.Join(t.TempDir(), "store")
	udid := "TEST-PROBE-01"
	storeID, err := NewID()
	if err != nil {
		t.Fatal(err)
	}
	s, err := Create(storeDir, udid, storeID, time.Now().UTC())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer s.Close()

	if _, err := s.ProbeClone(context.Background()); err != nil {
		t.Fatalf("Store.ProbeClone failed: %v", err)
	}
	// ProbeClone must leave zero files or workdirs behind.
	entries, err := os.ReadDir(filepath.Join(storeDir, "work"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("ProbeClone left entries in store/work: %v", entries)
	}

	// Simulate crash mid-probe: a transactional warm-probe workdir containing leftover .atomic-clone-* files
	// AND a stray top-level .atomic-clone-probe-* file must BOTH allow Recover() to succeed cleanly (v1.6.1 compatible).
	crashedWork, err := s.NewWork("warm-probe")
	if err != nil {
		t.Fatalf("NewWork crashed probe: %v", err)
	}
	if err := os.WriteFile(filepath.Join(crashedWork.Parent, ".atomic-clone-probe-deadbeef"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(storeDir, "work", ".atomic-clone-probe-stray"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(storeDir, udid, storeID)
	if err != nil {
		t.Fatalf("Open after probe crash: %v", err)
	}
	defer s2.Close()
	if _, err := s2.Recover(context.Background()); err != nil {
		t.Fatalf("Recover must NOT fail with ErrUncertain after probe crash: %v", err)
	}
	uncommitted, err := s2.UncommittedWork()
	if err != nil {
		t.Fatalf("UncommittedWork: %v", err)
	}
	if len(uncommitted) != 1 || uncommitted[0] != crashedWork.ID {
		t.Fatalf("expected crashed probe work %s in UncommittedWork, got %v", crashedWork.ID, uncommitted)
	}
	if err := s2.AbortWork(context.Background(), crashedWork.ID); err != nil {
		t.Fatalf("AbortWork crashed probe: %v", err)
	}
}

func TestSupportsCloneLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	supported, err := SupportsClone(dir)
	if err != nil {
		t.Fatalf("SupportsClone: %v", err)
	}
	_ = supported
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("SupportsClone left stray files in %s: %v", dir, entries)
	}
}
