package app

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"iosbackup/internal/backupstore"
	"iosbackup/internal/persistence"
)

var errGenerationUncertain = errors.New("backup generation needs reconciliation")

type generationChange struct {
	OldCredentialRef string `json:"old_credential_ref,omitempty"`
	ID               string `json:"id"`
	Target           string `json:"target"`
	Action           string `json:"action"`
}
type backupGenerations struct {
	Recovered   bool                              `json:"-"`
	Schema      int                               `json:"schema"`
	UDID        string                            `json:"udid"`
	Current     string                            `json:"current"`
	Generations map[string]backupstore.Generation `json:"generations"`
	Unresolved  []generationChange                `json:"unresolved,omitempty"`
	Pending     *generationChange                 `json:"pending,omitempty"`
}
type generationStore struct {
	mu       sync.Mutex
	verified map[string]bool
	root     string
	secrets  secretStore
	now      func() time.Time
	write    func(string, []byte, os.FileMode) error
}

func isEmptyGeneration(g backupstore.Generation) bool {
	return g.ID == "" && g.Kind == "" && g.KeybagDigest == "" && g.CredentialRef == "" && !g.CredentialVerified && g.CreatedAt.IsZero()
}

func validEncryptedKeybagDigest(s string) bool {
	if s == "" {
		return true
	}
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func isLowerHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// v1.6.0 曾把未加密 Manifest.plist 中的 BackupKeyBag 摘要写入 unencrypted generation。
// 仅在启动恢复阶段清除该已知冗余字段，其他任何元数据损坏继续拒绝。
func migrateLegacyUnencryptedGeneration(g backupstore.Generation) (backupstore.Generation, bool, error) {
	if err := g.Validate(); err == nil {
		return g, false, nil
	}
	if g.Kind != "unencrypted" || !isLowerHexSHA256(g.KeybagDigest) {
		return g, false, backupstore.ErrInvalid
	}
	g.KeybagDigest = ""
	if err := g.Validate(); err != nil {
		return g, false, err
	}
	return g, true, nil
}

// load 不根据旧密码或目录存在推断可复用基线，也不迁移备份数据。
func (s *generationStore) load(udid string) (backupGenerations, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked(udid)
}
func (s *generationStore) loadLocked(udid string) (backupGenerations, error) {
	state, _, _, err := s.loadStateLocked(udid, false)
	return state, err
}
func (s *generationStore) loadStateLocked(udid string, migrate bool) (state backupGenerations, exists, dirty bool, err error) {
	if !udidPattern.MatchString(udid) {
		return backupGenerations{}, false, false, backupstore.ErrInvalid
	}
	data, err := persistence.ReadSecretFile(filepath.Join(s.root, udid+".json"), 8<<20, true)
	if errors.Is(err, os.ErrNotExist) {
		return backupGenerations{Schema: 1, UDID: udid, Generations: map[string]backupstore.Generation{}}, false, false, nil
	}
	if err != nil {
		return backupGenerations{}, false, false, err
	}
	if err = decodeStrictJSON(data, &state); err != nil {
		return state, true, false, err
	}
	if state.Schema != 1 || state.UDID != udid || state.Generations == nil {
		return state, true, false, backupstore.ErrInvalid
	}
	for id, g := range state.Generations {
		if id != g.ID {
			return state, true, false, backupstore.ErrInvalid
		}
		if migrate {
			fixed, changed, err := migrateLegacyUnencryptedGeneration(g)
			if err != nil {
				return state, true, false, err
			}
			if changed {
				state.Generations[id] = fixed
				dirty = true
			}
		} else if g.Validate() != nil {
			return state, true, false, backupstore.ErrInvalid
		}
	}
	if state.Current != "" {
		if _, ok := state.Generations[state.Current]; !ok {
			return state, true, false, backupstore.ErrInvalid
		}
	}
	changes := append([]generationChange(nil), state.Unresolved...)
	if state.Pending != nil {
		changes = append(changes, *state.Pending)
	}
	for _, p := range changes {
		if !backupstore.ValidID(p.ID) || state.Generations[p.Target].ID == "" || (p.Action != "enable" && p.Action != "disable" && p.Action != "change") || (p.OldCredentialRef != "" && !backupstore.ValidID(p.OldCredentialRef)) {
			return state, true, false, backupstore.ErrInvalid
		}
	}
	state.Recovered = s.verified[udid]
	return state, true, dirty, nil
}
func (s *generationStore) save(state backupGenerations) error {
	if err := persistence.EnsurePrivateDirectory(s.root); err != nil {
		return err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if len(data) > 8<<20 {
		return backupstore.ErrCapacity
	}
	write := s.write
	if write == nil {
		write = persistence.WriteFileAtomic
	}
	err = write(filepath.Join(s.root, state.UDID+".json"), data, 0600)
	if s.verified == nil {
		s.verified = map[string]bool{}
	}
	s.verified[state.UDID] = err == nil
	return err
}
func credentialKey(udid, ref string) string { return "backup-history/" + udid + "/" + ref }
func (s *generationStore) password(udid, ref string) (string, error) {
	if !udidPattern.MatchString(udid) || !backupstore.ValidID(ref) {
		return "", backupstore.ErrInvalid
	}
	if s.secrets == nil || !s.secrets.Available() {
		return "", errEncryptionUnavailable
	}
	return s.secrets.GetSecret(credentialKey(udid, ref))
}
func (s *generationStore) generation(udid, kind, pw string) (backupstore.Generation, error) {
	id, err := backupstore.NewID()
	if err != nil {
		return backupstore.Generation{}, err
	}
	g := backupstore.Generation{ID: id, Kind: kind, CreatedAt: s.now().UTC()}
	if pw != "" {
		g.CredentialRef, err = backupstore.NewID()
		if err != nil {
			return g, err
		}
		// 每个引用只写一次；失败留下未引用密文也不删除可能已落盘的旧凭据。
		if err = s.secrets.SetSecret(credentialKey(udid, g.CredentialRef), pw); err != nil {
			return g, err
		}
	}
	return g, nil
}
func (s *generationStore) begin(udid, action, oldPW, newPW string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.secrets == nil || !s.secrets.Available() {
		return "", errEncryptionUnavailable
	}
	if action != "enable" && action != "disable" && action != "change" {
		return "", backupstore.ErrInvalid
	}
	if (action != "disable" && newPW == "") || (action != "enable" && oldPW == "") {
		return "", backupstore.ErrInvalid
	}
	state, err := s.loadLocked(udid)
	if err != nil {
		return "", err
	}
	if state.Pending != nil {
		state.Unresolved = append(state.Unresolved, *state.Pending)
		state.Pending = nil
	}
	if state.Current == "" {
		pw, err := s.secrets.GetBackupPassword(udid)
		if err != nil && !errors.Is(err, errPasswordNotFound) {
			return "", err
		}
		if pw == "" {
			pw = oldPW
		}
		kind := "unknown"
		if pw != "" {
			kind = "encrypted"
		}
		g, err := s.generation(udid, kind, pw)
		if err != nil {
			return "", err
		}
		state.Current = g.ID
		state.Generations[g.ID] = g
	}
	kind := "encrypted"
	if action == "disable" {
		kind = "unencrypted"
		newPW = ""
	}
	target, err := s.generation(udid, kind, newPW)
	if err != nil {
		return "", err
	}
	state.Generations[target.ID] = target
	id, err := backupstore.NewID()
	if err != nil {
		return "", err
	}
	oldRef := ""
	if oldPW != "" {
		candidate, e := s.generation(udid, "encrypted", oldPW)
		if e != nil {
			return "", e
		}
		state.Generations[candidate.ID] = candidate
		oldRef = candidate.CredentialRef
	}
	state.Pending = &generationChange{ID: id, Target: target.ID, Action: action, OldCredentialRef: oldRef}
	// 必须先可靠保留旧凭据及意图，再允许手机侧发生不可回滚的变化。
	if err = s.save(state); err != nil {
		return "", err
	}
	return id, nil
}
func (s *generationStore) finish(udid, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.loadLocked(udid)
	if err != nil {
		return err
	}
	if state.Pending == nil || state.Pending.ID != id {
		return errGenerationUncertain
	}
	target := state.Generations[state.Pending.Target]
	if target.Kind == "encrypted" {
		pw, err := s.password(udid, target.CredentialRef)
		if err != nil {
			return err
		}
		if err = s.secrets.SetBackupPassword(udid, pw); err != nil {
			return err
		}
	} else if err = s.secrets.DeleteBackupPassword(udid); err != nil {
		return err
	}
	target.CredentialVerified = target.Kind == "encrypted"
	state.Generations[target.ID] = target
	state.Current = target.ID
	state.Pending = nil
	// 写入失败（包含 rename 后失败）仍按待核对处理；不伪造手机侧回滚。
	return s.save(state)
}

// cancelUnstarted 只用于可以确认工具进程未启动的失败，不猜测手机已收到请求的结果。
// 候选凭据仍然保留，避免清理影响其他未完成意图。
func (s *generationStore) cancelUnstarted(udid, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.loadLocked(udid)
	if err != nil {
		return err
	}
	if state.Pending == nil || state.Pending.ID != id {
		return errGenerationUncertain
	}
	state.Pending = nil
	return s.save(state)
}

// compatibleBaseline 选择同代正常候选；本地密码是否验证不决定手机能否增量。
// 加密导入和旧记录没有成功备份的密钥包证据，首次仍请求全量。
func (s backupGenerations) compatibleBaseline(p backupstore.Point, metadataKnown bool) bool {
	g, ok := s.Generations[s.Current]
	return s.Recovered && metadataKnown && ok && s.Pending == nil && g.Kind != "unknown" && p.State == "normal" && sameBackupGeneration(p.Generation, g) && (g.Kind != "encrypted" || p.Generation.KeybagDigest != "")
}

// ID/凭据属于保留代，密钥包摘要属于各备份来源；旧点保留自己的摘要。
func sameBackupGeneration(a, b backupstore.Generation) bool {
	a.KeybagDigest, b.KeybagDigest = "", ""
	return a == b
}

// 调用方已经在锁外核实两份来源等价。提交时再次核对完整前代快照，
// 避免验证期间发生改密或未可靠保存的变化被错误地视为同一代。
func (s *generationStore) continueHistoryGeneration(udid string, previous backupstore.Generation, keybag string) (backupstore.Generation, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.loadLocked(udid)
	if err != nil {
		return backupstore.Generation{}, false, err
	}
	if !state.Recovered || state.Pending != nil || state.Current != previous.ID || state.Generations[state.Current] != previous || previous.Kind != "encrypted" || previous.KeybagDigest == "" || keybag == "" {
		return backupstore.Generation{}, false, nil
	}
	next := previous
	next.KeybagDigest = keybag
	if err := next.Validate(); err != nil {
		return backupstore.Generation{}, false, err
	}
	state.Generations[next.ID] = next
	err = s.save(state)
	return next, err == nil, err
}

// 只由成功备份且轻量检查通过的结果调用。摘要识别备份中的加密材料，
// 不证明它与当前手机或保存的密码相同；实际增量协商仍由手机协议完成。
func (s *generationStore) historyBackupGeneration(udid, kind, keybag string) (backupstore.Generation, error) {
	if kind != "encrypted" && kind != "unencrypted" {
		return s.historyGeneration(udid, kind)
	}
	if kind == "unencrypted" {
		keybag = ""
	} else if !validEncryptedKeybagDigest(keybag) {
		return backupstore.Generation{}, backupstore.ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.loadLocked(udid)
	if err != nil {
		return backupstore.Generation{}, err
	}
	current := state.Generations[state.Current]
	if state.Pending == nil && state.Recovered && current.Kind == kind && (kind == "unencrypted" || (keybag != "" && current.KeybagDigest == keybag)) {
		return current, nil
	}
	pw := ""
	if state.Pending != nil {
		if kind == "unencrypted" || keybag != "" {
			// 成功备份只确认新来源，不证明哪次手机改密成功，更不能绑定候选密码。
			state.Unresolved = append(state.Unresolved, *state.Pending)
			state.Pending = nil
		} else {
			if current.Kind == "unknown" && current.ID != "" {
				return current, nil
			}
			kind, keybag = "unknown", ""
		}
	} else if kind == "encrypted" && s.secrets != nil && s.secrets.Available() {
		pw, err = s.secrets.GetBackupPassword(udid)
		if err != nil && !errors.Is(err, errPasswordNotFound) {
			return backupstore.Generation{}, err
		}
	}
	gen, err := s.generation(udid, kind, pw)
	if err != nil {
		return gen, err
	}
	if kind == "encrypted" {
		gen.KeybagDigest = keybag
	}
	if err := gen.Validate(); err != nil {
		return backupstore.Generation{}, err
	}
	state.Generations[gen.ID], state.Current = gen, gen.ID
	return gen, s.save(state)
}
func (app *application) generationRegistry() *generationStore {
	app.mu.Lock()
	defer app.mu.Unlock()
	if app.backupGenerations == nil {
		app.backupGenerations = &generationStore{root: filepath.Join(app.paths.ConfigsRoot, "backup-generations", "v1"), secrets: app.secretStore, now: app.nowTime}
	}
	return app.backupGenerations
}

// recover 只确认可见元数据的持久性，不猜测未完成手机操作的结果。
func (s *generationStore) recover(udid string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, exists, dirty, err := s.loadStateLocked(udid, true)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if dirty {
		// s.save 通过 WriteFileAtomic 原子替换并同步临时文件与父目录，成功后无需重复显式刷盘。
		if err = s.save(state); err != nil {
			if s.verified != nil {
				delete(s.verified, udid)
			}
			return fmt.Errorf("migrate backup generation registry %s: %w", udid, err)
		}
		if state.Current == "" && s.verified != nil {
			delete(s.verified, udid)
		}
		return nil
	}
	if state.Current == "" {
		return nil
	}
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, path := range []string{udid + ".json", "."} {
		f, err := root.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		err = f.Sync()
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	if s.verified == nil {
		s.verified = map[string]bool{}
	}
	s.verified[udid] = true
	return nil
}

func (s *generationStore) recoverExisting() error {
	entries, err := os.ReadDir(s.root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		udid := strings.TrimSuffix(entry.Name(), ".json")
		if entry.Name() != udid+".json" || !udidPattern.MatchString(udid) {
			return backupstore.ErrInvalid
		}
		if err = s.recover(udid); err != nil {
			return err
		}
	}
	return nil
}

// historyGeneration learns only the encryption flag of a newly checked backup.
// A password is never inferred from that flag or from an unverified legacy alias.
func (s *generationStore) historyGeneration(udid, observed string) (backupstore.Generation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.loadLocked(udid)
	if err != nil {
		return backupstore.Generation{}, err
	}
	current := state.Generations[state.Current]
	if current.ID != "" && state.Pending == nil && state.Recovered && (observed == "" || current.Kind == observed) {
		return current, nil
	}
	if observed == "" && current.ID != "" {
		return current, nil
	}
	kind := observed
	if kind == "" {
		kind = "unknown"
	}
	// An unresolved phone-side change must never acquire a compatible baseline.
	if state.Pending != nil {
		kind = "unknown"
	}
	if current.ID != "" && current.Kind == kind {
		return current, nil
	}
	pw := ""
	if kind == "encrypted" && s.secrets != nil && s.secrets.Available() {
		pw, err = s.secrets.GetBackupPassword(udid)
		if err != nil && !errors.Is(err, errPasswordNotFound) {
			return backupstore.Generation{}, err
		}
	}
	gen, err := s.generation(udid, kind, pw)
	if err != nil {
		return gen, err
	}
	state.Generations[gen.ID] = gen
	state.Current = gen.ID
	return gen, s.save(state)
}

// Imported encrypted data cannot be assigned to the device's current verified
// password generation merely because both report IsEncrypted=true.
func (s *generationStore) historyImportGeneration(udid, kind string) (backupstore.Generation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.loadLocked(udid)
	if err != nil {
		return backupstore.Generation{}, err
	}
	pw := ""
	if kind == "encrypted" && s.secrets != nil && s.secrets.Available() {
		pw, err = s.secrets.GetBackupPassword(udid)
		if err != nil && !errors.Is(err, errPasswordNotFound) {
			return backupstore.Generation{}, err
		}
	}
	gen, err := s.generation(udid, kind, pw)
	if err != nil {
		return gen, err
	}
	state.Generations[gen.ID] = gen
	if state.Pending == nil && (state.Current == "" || state.Generations[state.Current].Kind == "unknown") {
		state.Current = gen.ID
	}
	return gen, s.save(state)
}
