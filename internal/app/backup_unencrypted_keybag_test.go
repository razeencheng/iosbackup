package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"iosbackup/internal/backupstore"
	"iosbackup/internal/persistence"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mustNewID(t *testing.T) string {
	t.Helper()
	id, err := backupstore.NewID()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func unencryptedKeybagManifest(rawKeybag []byte) string {
	return `<plist><dict><key>IsEncrypted</key><false/><key>BackupKeyBag</key><data>` + base64.StdEncoding.EncodeToString(rawKeybag) + `</data></dict></plist>`
}

func unencryptedKeybagHistoryCommand(t *testing.T, app *application, rawKeybag []byte, payload string, full *bool) {
	t.Helper()
	historyCommand(t, app, "finished", payload, 0, nil)
	command := app.backupCommand
	app.backupCommand = func(ctx context.Context, name string, args ...string) *execCmd {
		if full != nil {
			*full = argsHas(args, "--full")
		}
		cmd := command(ctx, name, args...)
		manifestPath := filepath.Join(args[len(args)-1], "CONTROL", "Manifest.plist")
		if err := os.WriteFile(manifestPath, []byte(unencryptedKeybagManifest(rawKeybag)), 0600); err != nil {
			t.Fatal(err)
		}
		return cmd
	}
}

func TestBackupHistoryUnencryptedManifestWithKeybagEndToEnd(t *testing.T) {
	app := historyTestApp(t)
	rawKeybag := bytes.Repeat([]byte{0x42, 0x19, 0x7f, 0x01}, 415) // 1660 字节，贴近真机未加密清单中的 BackupKeyBag

	var full bool
	unencryptedKeybagHistoryCommand(t, app, rawKeybag, "first-unencrypted", &full)
	if err := app.PerformBackup("CONTROL"); err != nil {
		t.Fatal(err)
	}
	if !full {
		t.Fatal("first backup must request --full")
	}

	points := historyPoints(t, app)
	if len(points) != 1 {
		t.Fatalf("expected 1 committed history point, got %d", len(points))
	}
	var first backupstore.Point
	for _, p := range points {
		first = p
	}
	if first.State != "normal" || first.Generation.Kind != "unencrypted" || first.Generation.KeybagDigest != "" {
		t.Fatalf("unexpected committed point: %+v", first)
	}
	if err := first.Generation.Validate(); err != nil {
		t.Fatalf("committed generation invalid: %v", err)
	}

	st, err := app.backupStorage.deviceState("CONTROL")
	if err != nil {
		t.Fatal(err)
	}
	if st.LatestPoint != first.ID || st.LatestStore != first.StoreID {
		t.Fatalf("latest point reference not recorded: %+v", st)
	}

	// 验证原始 Manifest.plist 字节完整保留，索引来源可正常解析。
	store, err := app.backupStorage.store(first.StoreID)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := store.Acquire(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := testPlistLimit.readPlist(context.Background(), lease.Root, "Manifest.plist", nil)
	lease.Close()
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := manifest["BackupKeyBag"].([]byte); !ok || !bytes.Equal(got, rawKeybag) {
		t.Fatalf("committed Manifest.plist BackupKeyBag changed: ok=%v len=%d", ok, len(got))
	}
	sourceRoot, err := app.historySourceRoot("CONTROL", app.paths.BackupsRoot)
	if err != nil {
		t.Fatalf("historySourceRoot failed: %v", err)
	}
	if _, err = resolveBackupIndexSourceAt(context.Background(), "CONTROL", sourceRoot); err != nil {
		t.Fatalf("resolveBackupIndexSourceAt failed: %v", err)
	}

	// 重启恢复后，第二次普通 auto 备份应复用基线且不发送 --full。
	app.closeBackupIndex()
	if err = app.backupStorage.close(); err != nil {
		t.Fatal(err)
	}
	app.backupGenerations = nil
	if err = app.recoverBackupStorage(context.Background()); err != nil {
		t.Fatalf("restart recovery failed: %v", err)
	}
	unencryptedKeybagHistoryCommand(t, app, rawKeybag, "second-unencrypted", &full)
	if err = app.PerformBackup("CONTROL"); err != nil {
		t.Fatal(err)
	}
	if full {
		t.Fatal("second unencrypted backup unexpectedly requested --full after restart")
	}
	points = historyPoints(t, app)
	if len(points) != 2 {
		t.Fatalf("expected 2 committed history points, got %d", len(points))
	}
	for _, p := range points {
		if p.State != "normal" || p.Generation.Kind != "unencrypted" || p.Generation.KeybagDigest != "" || p.Generation.ID != first.Generation.ID {
			t.Fatalf("unexpected second-run point: %+v", p)
		}
	}
}

func TestBackupHistoryEncryptedManifestKeybagControl(t *testing.T) {
	app := historyTestApp(t)
	secrets, err := newAESSecretStore(testKey32(), filepath.Join(app.paths.ConfigsRoot, "control-secrets.enc"))
	if err != nil {
		t.Fatal(err)
	}
	app.secretStore = secrets
	app.backupGenerations.secrets = secrets
	if err = secrets.SetBackupPassword("CONTROL", "saved-password"); err != nil {
		t.Fatal(err)
	}

	rawKeybag := string(bytes.Repeat([]byte{0x33, 0x77}, 830))
	wantDigest := historyKeybagDigest(map[string]any{"BackupKeyBag": []byte(rawKeybag)})
	var full bool
	encryptedHistoryCommand(t, app, rawKeybag, &full)
	if err = app.PerformBackup("CONTROL"); err != nil {
		t.Fatal(err)
	}
	if !full {
		t.Fatal("first encrypted backup must request --full")
	}

	points := historyPoints(t, app)
	if len(points) != 1 {
		t.Fatalf("expected 1 encrypted point, got %d", len(points))
	}
	var first backupstore.Point
	for _, p := range points {
		first = p
	}
	if first.State != "normal" || first.Generation.Kind != "encrypted" || first.Generation.KeybagDigest != wantDigest || first.Generation.CredentialRef == "" || first.Generation.CredentialVerified {
		t.Fatalf("unexpected encrypted generation metadata: %+v", first.Generation)
	}

	app.closeBackupIndex()
	if err = app.backupStorage.close(); err != nil {
		t.Fatal(err)
	}
	app.backupGenerations = nil
	if err = app.recoverBackupStorage(context.Background()); err != nil {
		t.Fatalf("restart recovery failed for encrypted control: %v", err)
	}
	encryptedHistoryCommand(t, app, rawKeybag, &full)
	if err = app.PerformBackup("CONTROL"); err != nil {
		t.Fatal(err)
	}
	if full {
		t.Fatal("second encrypted backup unexpectedly requested --full after restart")
	}
}

func TestHistoryBackupGenerationIgnoresUnencryptedKeybagAndValidates(t *testing.T) {
	s := generationFixture(t)
	g, err := s.historyBackupGeneration("PHONE", "unencrypted", strings.Repeat("a", 64))
	if err != nil {
		t.Fatalf("unencrypted generation rejected: %v", err)
	}
	if g.Kind != "unencrypted" || g.KeybagDigest != "" {
		t.Fatalf("unencrypted generation kept digest: %+v", g)
	}
	state, err := s.load("PHONE")
	if err != nil || state.Current != g.ID || state.Generations[g.ID].KeybagDigest != "" {
		t.Fatalf("persisted generation invalid: state=%+v err=%v", state, err)
	}

	// 加密代传入非法摘要必须在写凭据与落盘前拒绝，不能污染磁盘或留下孤儿凭据。
	s2 := generationFixture(t)
	if err = s2.secrets.SetBackupPassword("PHONE", "existing-password"); err != nil {
		t.Fatal(err)
	}
	secretsPath := filepath.Join(filepath.Dir(s2.root), "secrets.enc")
	beforeSecrets, err := os.ReadFile(secretsPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s2.historyBackupGeneration("PHONE", "encrypted", "not-a-valid-sha256"); !errors.Is(err, backupstore.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for malformed encrypted digest, got %v", err)
	}
	if _, err = os.Stat(filepath.Join(s2.root, "PHONE.json")); !os.IsNotExist(err) {
		t.Fatalf("invalid generation was persisted to disk: %v", err)
	}
	afterSecrets, err := os.ReadFile(secretsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeSecrets, afterSecrets) {
		t.Fatal("malformed encrypted digest wrote an orphan credential before failing validation")
	}

	// saveDevice 同样必须拒绝非法 WritableGeneration，且不能把 storage 置为 uncertain。
	m := newBackupStorage(filepath.Join(t.TempDir(), "history-stores.json"), testPlistLimit)
	badID := mustNewID(t)
	err = m.saveDevice("PHONE", historyDeviceState{
		WritableGeneration: backupstore.Generation{
			ID:           badID,
			Kind:         "unencrypted",
			KeybagDigest: strings.Repeat("b", 64),
			CreatedAt:    time.Now().UTC(),
		},
	})
	if !errors.Is(err, backupstore.ErrInvalid) {
		t.Fatalf("expected ErrInvalid from saveDevice, got %v", err)
	}
	if m.uncertain {
		t.Fatal("validation rejection marked storage uncertain")
	}
}

func TestGenerationStoreRecoverMigratesPollutedUnencryptedRegistry(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	validDigest := strings.Repeat("a", 64)
	otherDigest := strings.Repeat("b", 64)
	encDigest := strings.Repeat("c", 64)

	t.Run("migrates_current_and_non_current_preserving_encrypted_and_changes", func(t *testing.T) {
		s := generationFixture(t)
		if err := os.MkdirAll(s.root, 0700); err != nil {
			t.Fatal(err)
		}
		curID := mustNewID(t)
		oldUnencID := mustNewID(t)
		encID := mustNewID(t)
		credRef := mustNewID(t)
		changeID := mustNewID(t)
		unresolvedID := mustNewID(t)

		polluted := backupGenerations{
			Schema:  1,
			UDID:    "PHONE",
			Current: curID,
			Generations: map[string]backupstore.Generation{
				curID: {
					ID:           curID,
					Kind:         "unencrypted",
					KeybagDigest: validDigest,
					CreatedAt:    now,
				},
				oldUnencID: {
					ID:           oldUnencID,
					Kind:         "unencrypted",
					KeybagDigest: otherDigest,
					CreatedAt:    now.Add(-time.Hour),
				},
				encID: {
					ID:                 encID,
					Kind:               "encrypted",
					KeybagDigest:       encDigest,
					CredentialRef:      credRef,
					CredentialVerified: true,
					CreatedAt:          now.Add(-2 * time.Hour),
				},
			},
			Pending:    &generationChange{ID: changeID, Target: encID, Action: "enable"},
			Unresolved: []generationChange{{ID: unresolvedID, Target: oldUnencID, Action: "disable", OldCredentialRef: credRef}},
		}
		raw, err := json.Marshal(polluted)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(s.root, "PHONE.json")
		if err = os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}

		// 普通只读 load 仍保持严格拒绝，不隐式写盘。
		if _, err = s.load("PHONE"); !errors.Is(err, backupstore.ErrInvalid) {
			t.Fatalf("expected strict load to reject polluted file, got %v", err)
		}

		if err = s.recover("PHONE"); err != nil {
			t.Fatalf("recover failed to migrate polluted generation registry: %v", err)
		}
		loaded, err := s.load("PHONE")
		if err != nil {
			t.Fatalf("load after migrate failed: %v", err)
		}
		if !loaded.Recovered || loaded.Current != curID {
			t.Fatalf("unexpected state after migration: %+v", loaded)
		}
		if loaded.Generations[curID].KeybagDigest != "" || loaded.Generations[oldUnencID].KeybagDigest != "" {
			t.Fatalf("unencrypted digests were not cleared: %+v", loaded.Generations)
		}
		if loaded.Generations[encID].KeybagDigest != encDigest || loaded.Generations[encID].CredentialRef != credRef || !loaded.Generations[encID].CredentialVerified {
			t.Fatalf("encrypted generation modified: %+v", loaded.Generations[encID])
		}
		if loaded.Pending == nil || loaded.Pending.ID != changeID || len(loaded.Unresolved) != 1 || loaded.Unresolved[0].ID != unresolvedID {
			t.Fatalf("pending/unresolved changes lost: pending=%+v unresolved=%+v", loaded.Pending, loaded.Unresolved)
		}

		diskBytes, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(diskBytes), validDigest) || strings.Contains(string(diskBytes), otherDigest) {
			t.Fatal("stale unencrypted digests remain on disk")
		}

		// 二次重启幂等且不再触发重写。
		restarted := &generationStore{
			root:    s.root,
			secrets: s.secrets,
			now:     time.Now,
			write: func(string, []byte, os.FileMode) error {
				return errors.New("unexpected rewrite on clean registry")
			},
		}
		if err = restarted.recover("PHONE"); err != nil {
			t.Fatalf("second recover failed: %v", err)
		}
		state2, err := restarted.load("PHONE")
		if err != nil || !state2.Recovered {
			t.Fatalf("clean restart state invalid: state=%+v err=%v", state2, err)
		}
	})

	t.Run("migrates_when_current_empty_without_marking_verified", func(t *testing.T) {
		s := generationFixture(t)
		if err := os.MkdirAll(s.root, 0700); err != nil {
			t.Fatal(err)
		}
		genID := mustNewID(t)
		polluted := backupGenerations{
			Schema: 1,
			UDID:   "PHONE",
			Generations: map[string]backupstore.Generation{
				genID: {ID: genID, Kind: "unencrypted", KeybagDigest: validDigest, CreatedAt: now},
			},
		}
		raw, _ := json.Marshal(polluted)
		if err := os.WriteFile(filepath.Join(s.root, "PHONE.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
		if err := s.recover("PHONE"); err != nil {
			t.Fatalf("recover with empty current failed: %v", err)
		}
		loaded, err := s.load("PHONE")
		if err != nil {
			t.Fatalf("load failed after empty-current migration: %v", err)
		}
		if loaded.Recovered || loaded.Generations[genID].KeybagDigest != "" {
			t.Fatalf("unexpected empty-current state: %+v", loaded)
		}
	})

	t.Run("rejects_invalid_digest_formats_and_other_corruption", func(t *testing.T) {
		genID := mustNewID(t)
		credRef := mustNewID(t)
		cases := []struct {
			name string
			gen  backupstore.Generation
		}{
			{"uppercase_hex", backupstore.Generation{ID: genID, Kind: "unencrypted", KeybagDigest: strings.Repeat("A", 64), CreatedAt: now}},
			{"short_hex", backupstore.Generation{ID: genID, Kind: "unencrypted", KeybagDigest: strings.Repeat("a", 63), CreatedAt: now}},
			{"non_hex", backupstore.Generation{ID: genID, Kind: "unencrypted", KeybagDigest: strings.Repeat("g", 64), CreatedAt: now}},
			{"unencrypted_with_credential", backupstore.Generation{ID: genID, Kind: "unencrypted", KeybagDigest: validDigest, CredentialRef: credRef, CreatedAt: now}},
			{"unknown_with_digest", backupstore.Generation{ID: genID, Kind: "unknown", KeybagDigest: validDigest, CreatedAt: now}},
			{"encrypted_bad_digest", backupstore.Generation{ID: genID, Kind: "encrypted", KeybagDigest: "bad", CreatedAt: now}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				s := generationFixture(t)
				if err := os.MkdirAll(s.root, 0700); err != nil {
					t.Fatal(err)
				}
				raw, _ := json.Marshal(backupGenerations{
					Schema:      1,
					UDID:        "PHONE",
					Current:     genID,
					Generations: map[string]backupstore.Generation{genID: tc.gen},
				})
				path := filepath.Join(s.root, "PHONE.json")
				if err := os.WriteFile(path, raw, 0600); err != nil {
					t.Fatal(err)
				}
				if err := s.recover("PHONE"); !errors.Is(err, backupstore.ErrInvalid) {
					t.Fatalf("expected ErrInvalid for %s, got %v", tc.name, err)
				}
				after, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(after, raw) {
					t.Fatalf("rejected file was mutated on disk: err=%v", err)
				}
			})
		}
	})

	t.Run("recovers_cleanly_after_migration_write_failure", func(t *testing.T) {
		for _, afterRename := range []bool{false, true} {
			name := map[bool]string{false: "before_rename", true: "after_rename"}[afterRename]
			t.Run(name, func(t *testing.T) {
				s := generationFixture(t)
				if err := os.MkdirAll(s.root, 0700); err != nil {
					t.Fatal(err)
				}
				genID := mustNewID(t)
				raw, _ := json.Marshal(backupGenerations{
					Schema:  1,
					UDID:    "PHONE",
					Current: genID,
					Generations: map[string]backupstore.Generation{
						genID: {ID: genID, Kind: "unencrypted", KeybagDigest: validDigest, CreatedAt: now},
					},
				})
				if err := os.WriteFile(filepath.Join(s.root, "PHONE.json"), raw, 0600); err != nil {
					t.Fatal(err)
				}
				s.write = func(path string, data []byte, mode os.FileMode) error {
					if afterRename {
						if err := persistence.WriteFileAtomic(path, data, mode); err != nil {
							return err
						}
					}
					return errors.New("injected migration write error")
				}
				if err := s.recover("PHONE"); err == nil {
					t.Fatal("expected migration write failure to error")
				}
				if s.verified["PHONE"] {
					t.Fatal("failed migration marked generation verified")
				}

				restarted := &generationStore{root: s.root, secrets: s.secrets, now: time.Now}
				if err := restarted.recover("PHONE"); err != nil {
					t.Fatalf("retry recover failed after %s: %v", name, err)
				}
				loaded, err := restarted.load("PHONE")
				if err != nil || !loaded.Recovered || loaded.Generations[genID].KeybagDigest != "" {
					t.Fatalf("unexpected state after retry: state=%+v err=%v", loaded, err)
				}
			})
		}
	})
}

func TestRecoverBackupStorageMigratesPollutedActiveInstance(t *testing.T) {
	app := historyTestApp(t)
	ctx := context.Background()

	// 构造与 v1.6.0 报告一致的现场：store 已建好、catalog 为空、有一个未提交 work 目录、
	// 且 backup-generations/v1/CONTROL.json 被写入了 unencrypted + 64 位小写 hex 摘要。
	storeID, err := app.backupStorage.create(ctx, app.paths.BackupsRoot, "CONTROL")
	if err != nil {
		t.Fatal(err)
	}
	epochID := mustNewID(t)
	if err = app.backupStorage.saveDevice("CONTROL", historyDeviceState{
		EpochID:       epochID,
		Phase:         "active",
		Count:         3,
		Root:          app.paths.BackupsRoot,
		StoreID:       storeID,
		MigrationDone: true,
		LegacyState:   "missing",
	}); err != nil {
		t.Fatal(err)
	}
	store, err := app.backupStorage.store(storeID)
	if err != nil {
		t.Fatal(err)
	}
	orphan, err := store.NewWork("bkp-uncommitted")
	if err != nil {
		t.Fatal(err)
	}
	writeHistoryBackup(t, orphan.Directory, "finished", "uncommitted-68gb-fixture")

	genID := mustNewID(t)
	reg := app.generationRegistry()
	if err = os.MkdirAll(reg.root, 0700); err != nil {
		t.Fatal(err)
	}
	polluted, _ := json.Marshal(backupGenerations{
		Schema:  1,
		UDID:    "CONTROL",
		Current: genID,
		Generations: map[string]backupstore.Generation{
			genID: {
				ID:           genID,
				Kind:         "unencrypted",
				KeybagDigest: strings.Repeat("d", 64),
				CreatedAt:    time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC),
			},
		},
	})
	if err = os.WriteFile(filepath.Join(reg.root, "CONTROL.json"), polluted, 0600); err != nil {
		t.Fatal(err)
	}

	app.closeBackupIndex()
	if err = app.backupStorage.close(); err != nil {
		t.Fatal(err)
	}
	app.backupGenerations = nil

	if err = app.recoverBackupStorage(ctx); err != nil {
		t.Fatalf("recoverBackupStorage failed on v1.6.0 polluted active instance: %v", err)
	}
	if _, err = os.Stat(orphan.Parent); !os.IsNotExist(err) {
		t.Fatalf("uncommitted work directory not reclaimed after recovery: %v", err)
	}
	state, err := app.generationRegistry().load("CONTROL")
	if err != nil || !state.Recovered || state.Generations[genID].KeybagDigest != "" {
		t.Fatalf("migrated generation invalid: state=%+v err=%v", state, err)
	}

	// 恢复后执行一次带 BackupKeyBag 的未加密备份应正常提交，再次备份应复用基线。
	rawKeybag := bytes.Repeat([]byte{0x11, 0x22}, 830)
	var full bool
	unencryptedKeybagHistoryCommand(t, app, rawKeybag, "recovered-first", &full)
	if err = app.PerformBackup("CONTROL"); err != nil {
		t.Fatal(err)
	}
	if !full {
		t.Fatal("first backup without committed baseline must request --full")
	}
	if len(historyPoints(t, app)) != 1 {
		t.Fatalf("expected 1 point after first recovered backup, got %d", len(historyPoints(t, app)))
	}
	unencryptedKeybagHistoryCommand(t, app, rawKeybag, "recovered-second", &full)
	if err = app.PerformBackup("CONTROL"); err != nil {
		t.Fatal(err)
	}
	if full {
		t.Fatal("second backup after recovery should reuse baseline without --full")
	}
}

func TestRecoverBackupStorageMigratesPollutedDisabledWritableAndReenables(t *testing.T) {
	app := historyTestApp(t)
	ctx := context.Background()
	rawKeybag := bytes.Repeat([]byte{0x5a, 0xa5}, 830)

	unencryptedKeybagHistoryCommand(t, app, rawKeybag, "base", nil)
	if err := app.PerformBackup("CONTROL"); err != nil {
		t.Fatal(err)
	}
	// 关闭历史保留受管 WritableID，再在关闭状态下完成一次未加密备份。
	if err := app.applyHistoryPolicy(ctx, "CONTROL", backupstore.Policy{Count: 3}, nil); err != nil {
		t.Fatal(err)
	}
	app.configs["CONTROL"].History = backupstore.Policy{Enabled: false, Count: 3}
	unencryptedKeybagHistoryCommand(t, app, rawKeybag, "disabled-run", nil)
	if err := app.PerformBackup("CONTROL"); err != nil {
		t.Fatal(err)
	}

	st, err := app.backupStorage.deviceState("CONTROL")
	if err != nil {
		t.Fatal(err)
	}
	if st.Phase != "disabled" || st.WritableID == "" || st.WritableCompletedAt.IsZero() || st.WritableGeneration.Kind != "unencrypted" || st.WritableGeneration.KeybagDigest != "" {
		t.Fatalf("unexpected disabled state: %+v", st)
	}
	wantWritableID := st.WritableID
	wantCompletedAt := st.WritableCompletedAt
	wantGenID := st.WritableGeneration.ID

	store, err := app.backupStorage.store(st.WritableStore)
	if err != nil {
		t.Fatal(err)
	}
	currentWork, err := store.WorkLocation(st.WritableID)
	if err != nil {
		t.Fatal(err)
	}
	orphan, err := store.NewWork("stale-orphan")
	if err != nil {
		t.Fatal(err)
	}
	writeHistoryBackup(t, orphan.Directory, "unfinished", "orphan")

	// 模拟 v1.6.0 同时污染 history-stores.json 的 WritableGeneration 与 backup-generations/v1/CONTROL.json。
	digest := strings.Repeat("e", 64)
	registryPath := filepath.Join(app.paths.ConfigsRoot, "history-stores.json")
	rawLoc, err := os.ReadFile(registryPath)
	if err != nil {
		t.Fatal(err)
	}
	var locs historyLocations
	if err = json.Unmarshal(rawLoc, &locs); err != nil {
		t.Fatal(err)
	}
	dev := locs.Devices["CONTROL"]
	dev.WritableGeneration.KeybagDigest = digest
	locs.Devices["CONTROL"] = dev
	pollutedLoc, _ := json.Marshal(locs)
	if err = os.WriteFile(registryPath, pollutedLoc, 0600); err != nil {
		t.Fatal(err)
	}

	genPath := filepath.Join(app.generationRegistry().root, "CONTROL.json")
	rawGen, err := os.ReadFile(genPath)
	if err != nil {
		t.Fatal(err)
	}
	var gens backupGenerations
	if err = json.Unmarshal(rawGen, &gens); err != nil {
		t.Fatal(err)
	}
	g := gens.Generations[wantGenID]
	g.KeybagDigest = digest
	gens.Generations[wantGenID] = g
	pollutedGen, _ := json.Marshal(gens)
	if err = os.WriteFile(genPath, pollutedGen, 0600); err != nil {
		t.Fatal(err)
	}

	app.closeBackupIndex()
	if err = app.backupStorage.close(); err != nil {
		t.Fatal(err)
	}

	// 模拟只迁完 history-stores.json、在 generationStore 阶段失败后的二次重启幂等性。
	app.backupGenerations = &generationStore{
		root:    filepath.Join(app.paths.ConfigsRoot, "backup-generations", "v1"),
		secrets: app.secretStore,
		now:     app.nowTime,
		write: func(string, []byte, os.FileMode) error {
			return errors.New("injected generation migration error")
		},
	}
	if err = app.recoverBackupStorage(ctx); err == nil {
		t.Fatal("expected partial migration failure")
	}
	// 两次恢复之间确认磁盘状态：history-stores.json 已清掉脏摘要，CONTROL.json 尚未完成迁移。
	midLocBytes, err := os.ReadFile(registryPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(midLocBytes), digest) {
		t.Fatal("history-stores.json was not migrated before generationStore failed")
	}
	midGenBytes, err := os.ReadFile(genPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(midGenBytes), digest) {
		t.Fatal("generation registry unexpectedly changed despite write failure")
	}

	// 再次重启：history-stores.json 已干净，generationStore 继续完成迁移。
	app.backupGenerations = nil
	if err = app.recoverBackupStorage(ctx); err != nil {
		t.Fatalf("second recoverBackupStorage failed: %v", err)
	}

	// 验证孤儿 work 被清理，受管 WritableID 与完成时间保留，WritableGeneration 已净化。
	if _, err = os.Stat(orphan.Parent); !os.IsNotExist(err) {
		t.Fatalf("orphan work retained: %v", err)
	}
	if _, err = os.Stat(currentWork.Directory); err != nil {
		t.Fatalf("disabled writable backup lost during recovery: %v", err)
	}
	recovered, err := app.backupStorage.deviceState("CONTROL")
	if err != nil {
		t.Fatal(err)
	}
	if recovered.WritableID != wantWritableID || !recovered.WritableCompletedAt.Equal(wantCompletedAt) || recovered.WritableGeneration.ID != wantGenID || recovered.WritableGeneration.KeybagDigest != "" {
		t.Fatalf("disabled writable metadata changed: %+v", recovered)
	}

	// 重新启用历史时应成功导入该受管目录并沿用原 generation ID。
	if err = app.applyHistoryPolicy(ctx, "CONTROL", backupstore.Policy{Enabled: true, Count: 3}, nil); err != nil {
		t.Fatalf("re-enable history failed after migration: %v", err)
	}
	points := historyPoints(t, app)
	if len(points) != 2 {
		t.Fatalf("expected 2 points after re-enabling history, got %d", len(points))
	}
	stAfter, _ := app.backupStorage.deviceState("CONTROL")
	imported := points[stAfter.LatestPoint]
	if imported.Generation.ID != wantGenID || imported.Generation.KeybagDigest != "" || imported.Generation.Kind != "unencrypted" {
		t.Fatalf("re-enabled import lost generation continuity: %+v", imported)
	}
}

func TestBackupStorageLoadMigrationValidationAndFailures(t *testing.T) {
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)

	makeFixture := func(t *testing.T, mutate func(*historyDeviceState)) string {
		t.Helper()
		dir := t.TempDir()
		backups := filepath.Join(dir, "backups")
		if err := os.MkdirAll(backups, 0700); err != nil {
			t.Fatal(err)
		}
		registry := filepath.Join(dir, "configs", "history-stores.json")
		m := newBackupStorage(registry, testPlistLimit)
		storeID, err := m.create(context.Background(), backups, "PHONE")
		if err != nil {
			t.Fatal(err)
		}
		epochID := mustNewID(t)
		genID := mustNewID(t)
		st := historyDeviceState{
			EpochID: epochID,
			Phase:   "disabled",
			Count:   2,
			Root:    backups,
			StoreID: storeID,
			WritableGeneration: backupstore.Generation{
				ID:        genID,
				Kind:      "unencrypted",
				CreatedAt: now,
			},
		}
		if err = m.saveDevice("PHONE", st); err != nil {
			t.Fatal(err)
		}
		if err = m.close(); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(registry)
		if err != nil {
			t.Fatal(err)
		}
		var locs historyLocations
		if err = json.Unmarshal(raw, &locs); err != nil {
			t.Fatal(err)
		}
		dev := locs.Devices["PHONE"]
		mutate(&dev)
		locs.Devices["PHONE"] = dev
		updated, _ := json.Marshal(locs)
		if err = os.WriteFile(registry, updated, 0600); err != nil {
			t.Fatal(err)
		}
		return registry
	}

	t.Run("rejects_bad_writable_digest_and_point_deletion_generation", func(t *testing.T) {
		badDigestReg := makeFixture(t, func(st *historyDeviceState) {
			st.WritableGeneration.KeybagDigest = strings.Repeat("F", 64) // 大写十六进制必须拒绝
		})
		m := newBackupStorage(badDigestReg, testPlistLimit)
		if err := m.load(context.Background()); !errors.Is(err, backupstore.ErrInvalid) {
			t.Fatalf("expected ErrInvalid for uppercase writable digest, got %v", err)
		}

		// 兼容旧约定：load 仅在 WritableGeneration.ID != "" 时校验或迁移。
		emptyIDReg := makeFixture(t, func(st *historyDeviceState) {
			st.WritableGeneration = backupstore.Generation{Kind: "unencrypted"}
		})
		mCompat := newBackupStorage(emptyIDReg, testPlistLimit)
		if err := mCompat.load(context.Background()); err != nil {
			t.Fatalf("load unexpectedly tightened empty-ID WritableGeneration check: %v", err)
		}
		if err := mCompat.close(); err != nil {
			t.Fatal(err)
		}

		// 正向对照：合法的 PointDeletion.Generation 可正常加载。
		goodPendingReg := makeFixture(t, func(st *historyDeviceState) {
			ptID := mustNewID(t)
			st.Phase = "active"
			st.CurrentDeleted = true
			st.DeletedAt = now
			st.WritableGeneration = backupstore.Generation{}
			st.PointDeletion = &historyPointDeletion{
				StoreID:  st.StoreID,
				PointID:  ptID,
				Revision: 1,
				Generation: backupstore.Generation{
					ID:        ptID,
					Kind:      "unencrypted",
					CreatedAt: now,
				},
			}
		})
		mGood := newBackupStorage(goodPendingReg, testPlistLimit)
		if err := mGood.load(context.Background()); err != nil {
			t.Fatalf("expected valid PointDeletion.Generation to load, got %v", err)
		}
		if err := mGood.close(); err != nil {
			t.Fatal(err)
		}

		badPendingReg := makeFixture(t, func(st *historyDeviceState) {
			ptID := mustNewID(t)
			st.Phase = "active"
			st.CurrentDeleted = true
			st.DeletedAt = now
			st.WritableGeneration = backupstore.Generation{}
			st.PointDeletion = &historyPointDeletion{
				StoreID:  st.StoreID,
				PointID:  ptID,
				Revision: 1,
				Generation: backupstore.Generation{
					ID:           ptID,
					Kind:         "unencrypted",
					KeybagDigest: strings.Repeat("a", 64),
					CreatedAt:    now,
				},
			}
		})
		m2 := newBackupStorage(badPendingReg, testPlistLimit)
		if err := m2.load(context.Background()); !errors.Is(err, backupstore.ErrInvalid) {
			t.Fatalf("expected ErrInvalid for polluted PointDeletion.Generation, got %v", err)
		}
	})

	t.Run("write_failure_before_and_after_rename", func(t *testing.T) {
		for _, afterRename := range []bool{false, true} {
			name := map[bool]string{false: "before_rename", true: "after_rename"}[afterRename]
			t.Run(name, func(t *testing.T) {
				registry := makeFixture(t, func(st *historyDeviceState) {
					st.WritableGeneration.KeybagDigest = strings.Repeat("f", 64)
				})
				m := newBackupStorage(registry, testPlistLimit)
				m.write = func(path string, data []byte, mode os.FileMode) error {
					if afterRename {
						if err := persistence.WriteFileAtomic(path, data, mode); err != nil {
							return err
						}
					}
					return errors.New("injected storage migration write failure")
				}
				if err := m.load(context.Background()); err == nil {
					t.Fatal("expected load to fail on migration write error")
				}
				if len(m.locations.Devices) != 0 || len(m.stores) != 0 {
					t.Fatal("failed migration published locations or opened stores")
				}

				restarted := newBackupStorage(registry, testPlistLimit)
				defer restarted.close()
				if err := restarted.load(context.Background()); err != nil {
					t.Fatalf("restart load failed after %s: %v", name, err)
				}
				dev, err := restarted.deviceState("PHONE")
				if err != nil || dev.WritableGeneration.KeybagDigest != "" {
					t.Fatalf("unexpected device state after retry: dev=%+v err=%v", dev, err)
				}
			})
		}
	})
}
