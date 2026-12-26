package ioscrypto

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"sort"
)

const (
	// Strict keybag limits (preserved identically for sameHistoryEncryption fail-closed checks).
	strictMaxKeybagBytes   = 64 << 10
	strictMaxKeybagClasses = 32

	// Decrypt-tolerant keybag limits (relaxed to bounded values for newer iOS versions).
	MaxKeybagBytes   = 128 << 10
	MaxKeybagClasses = 128

	minSaltBytes = 16
	maxSaltBytes = 64

	// KeybagTypeBackup identifies a backup keybag after masking high flag bits (rawType & 0x3FFFFFFF).
	KeybagTypeBackup uint32 = 1
	keybagTypeMask   uint32 = 0x3FFFFFFF

	// Wrap flag bitmask values used in iOS keybag class entries.
	WrapNone     uint32 = 0 // Unwrapped / unsupported offline
	WrapDevice   uint32 = 1 // Wrapped with device hardware UID key (32B AES-CBC WPKY, or absent)
	WrapPasscode uint32 = 2 // Wrapped with passcode-derived key (40B RFC 3394 WPKY)
	WrapBoth     uint32 = WrapDevice | WrapPasscode

	// KeyType values used in iOS keybag class entries (KTYP). Missing KTYP defaults to KeyTypeAES.
	KeyTypeAES        uint32 = 0
	KeyTypeCurve25519 uint32 = 1
)

// StrictKeybag is the fail-closed TLV representation used for history generation
// equivalence and retention checks. Unknown tags, duplicate tags, non-standard wrap/key
// types, or truncated payloads are rejected rather than inferred as equivalent.
type StrictKeybag struct {
	Header map[string][]byte
	Keys   []map[string][]byte
}

// ParseStrictKeybag parses a backup keybag under the strict fail-closed rules required by
// history generation retention checks.
func ParseStrictKeybag(data []byte) (*StrictKeybag, error) {
	if len(data) == 0 {
		return nil, ErrInvalidKeybag
	}
	if len(data) > strictMaxKeybagBytes {
		return nil, ErrKeybagTooLarge
	}
	bag := &StrictKeybag{Header: map[string][]byte{}}
	group := bag.Header
	uuids := map[string]bool{}
	classes := map[uint32]bool{}

	for len(data) != 0 {
		if len(data) < 8 {
			return nil, ErrInvalidKeybag
		}
		tag := string(data[:4])
		size := uint64(binary.BigEndian.Uint32(data[4:8]))
		if size > uint64(len(data)-8) {
			return nil, ErrInvalidKeybag
		}
		value := bytes.Clone(data[8 : 8+int(size)])
		data = data[8+int(size):]

		if tag == "UUID" {
			if len(value) != 16 || uuids[string(value)] {
				return nil, ErrInvalidKeybag
			}
			uuids[string(value)] = true
			if bag.Header["UUID"] != nil {
				if len(bag.Keys) >= strictMaxKeybagClasses {
					return nil, ErrKeybagTooLarge
				}
				group = map[string][]byte{}
				bag.Keys = append(bag.Keys, group)
			}
		}
		if _, exists := group[tag]; exists {
			return nil, ErrInvalidKeybag
		}
		allowed := false
		if len(bag.Keys) == 0 {
			switch tag {
			case "VERS", "TYPE", "WRAP", "ITER", "DPWT", "DPIC":
				allowed = len(value) == 4
			case "UUID":
				allowed = len(value) == 16
			case "HMCK", "SALT", "DPSL":
				allowed = len(value) >= minSaltBytes && len(value) <= maxSaltBytes
			}
		} else {
			switch tag {
			case "UUID":
				allowed = len(value) == 16
			case "CLAS", "WRAP", "KTYP":
				allowed = len(value) == 4
			case "WPKY":
				allowed = len(value) == 40
			}
		}
		if !allowed {
			return nil, ErrInvalidKeybag
		}
		group[tag] = value
	}

	for _, tag := range []string{"VERS", "TYPE", "UUID", "HMCK", "WRAP", "SALT", "ITER"} {
		if bag.Header[tag] == nil {
			return nil, ErrInvalidKeybag
		}
	}
	if binary.BigEndian.Uint32(bag.Header["TYPE"]) != KeybagTypeBackup || len(bag.Keys) == 0 {
		return nil, ErrUnsupportedKeybag
	}
	version := binary.BigEndian.Uint32(bag.Header["VERS"])
	if version < 2 || version > 5 {
		return nil, ErrUnsupportedKeybag
	}
	if (bag.Header["DPIC"] == nil) != (bag.Header["DPSL"] == nil) {
		return nil, ErrInvalidKeybag
	}
	for _, key := range bag.Keys {
		for _, tag := range []string{"UUID", "CLAS", "WRAP", "KTYP", "WPKY"} {
			if key[tag] == nil {
				return nil, ErrInvalidKeybag
			}
		}
		class := binary.BigEndian.Uint32(key["CLAS"])
		if class == 0 || classes[class] {
			return nil, ErrInvalidKeybag
		}
		classes[class] = true
	}
	return bag, nil
}

// Identity computes the canonical structural SHA-256 identity ("iosbackup-keybag-v1\x00")
// of a strict keybag. Only field order within a group and class group order are normalized;
// class-to-key bindings and all raw bytes participate in the digest.
func (b *StrictKeybag) Identity() [32]byte {
	encode := func(group map[string][]byte) []byte {
		tags := make([]string, 0, len(group))
		for tag := range group {
			tags = append(tags, tag)
		}
		sort.Strings(tags)
		var out []byte
		for _, tag := range tags {
			out = append(out, tag...)
			out = binary.BigEndian.AppendUint32(out, uint32(len(group[tag])))
			out = append(out, group[tag]...)
		}
		return out
	}
	encoded := append([]byte("iosbackup-keybag-v1\x00"), encode(b.Header)...)
	groups := make([][]byte, 0, len(b.Keys))
	for _, key := range b.Keys {
		groups = append(groups, encode(key))
	}
	sort.Slice(groups, func(i, j int) bool { return bytes.Compare(groups[i], groups[j]) < 0 })
	for _, group := range groups {
		encoded = binary.BigEndian.AppendUint32(encoded, uint32(len(group)))
		encoded = append(encoded, group...)
	}
	return sha256.Sum256(encoded)
}

// VerifyPassword proves that password unwraps every class key in the strict keybag under
// the fail-closed rules: every class must have KTYP=0 and WRAP in {2, 3}, and its 40-byte
// WPKY must pass RFC 3394 AIV verification. Unwrapped key material is discarded immediately.
func (b *StrictKeybag) VerifyPassword(ctx context.Context, password []byte) error {
	if b == nil {
		return ErrInvalidKeybag
	}
	if len(password) == 0 {
		return ErrEmptyPassword
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	iterRaw := b.Header["ITER"]
	if len(iterRaw) != 4 {
		return ErrInvalidKeybag
	}
	iterations := binary.BigEndian.Uint32(iterRaw)
	if iterations == 0 {
		return ErrInvalidKeybag
	}
	if iterations > MaxIterations {
		return ErrIterationLimitExceeded
	}
	if (b.Header["DPIC"] == nil) != (b.Header["DPSL"] == nil) {
		return ErrInvalidKeybag
	}

	tempBag := &Keybag{
		Salt:       b.Header["SALT"],
		Iterations: iterations,
	}
	if dpicRaw := b.Header["DPIC"]; dpicRaw != nil {
		if len(dpicRaw) != 4 {
			return ErrInvalidKeybag
		}
		dpic := binary.BigEndian.Uint32(dpicRaw)
		if dpic == 0 {
			return ErrInvalidKeybag
		}
		if dpic > MaxDPIC {
			return ErrIterationLimitExceeded
		}
		tempBag.HasDoubleProtection = true
		tempBag.DPIC = dpic
		tempBag.DPSL = b.Header["DPSL"]
	}

	passcodeKey, err := DerivePasscodeKey(ctx, tempBag, password)
	if err != nil {
		return err
	}
	defer clear(passcodeKey[:])

	verified := 0
	for _, class := range b.Keys {
		if len(class["WRAP"]) != 4 || len(class["KTYP"]) != 4 || len(class["WPKY"]) != 40 {
			return ErrInvalidKeybag
		}
		wrap := binary.BigEndian.Uint32(class["WRAP"])
		ktyp := binary.BigEndian.Uint32(class["KTYP"])
		// In strict mode, only WRAP=2 (passcode) and WRAP=3 (outer passcode + inner device)
		// with KTYP=0 (AES) are accepted; all classes must verify or the whole bag fails closed.
		if (wrap != WrapPasscode && wrap != WrapBoth) || ktyp != KeyTypeAES {
			return ErrUnsupportedKeybag
		}
		unwrapped, err := UnwrapKey32(passcodeKey[:], class["WPKY"])
		clear(unwrapped[:])
		if err != nil {
			return ErrIncorrectPassword
		}
		verified++
	}
	if verified == 0 {
		return ErrNoPasscodeWrappedClasses
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

// VerifyStrictKeybagPassword parses data in strict mode and verifies password against every class.
func VerifyStrictKeybagPassword(ctx context.Context, data []byte, password []byte) error {
	bag, err := ParseStrictKeybag(data)
	if err != nil {
		return err
	}
	return bag.VerifyPassword(ctx, password)
}

// Keybag is the read-only decryption-tolerant parsed representation of an iOS BackupKeyBag.
// Unlike StrictKeybag, it tolerates device-only classes (WRAP=1, 32-byte or absent WPKY),
// unwrapped classes (WRAP=0), asymmetric classes (KTYP=1 with 32-byte PBKY), missing KTYP
// (defaulting to 0), high flag bits in TYPE, and unknown ASCII TLV tags.
type Keybag struct {
	RawDigest           [32]byte // SHA-256 of raw BackupKeyBag bytes
	Version             uint32
	RawType             uint32 // Unmasked TYPE field as stored in TLV
	Type                uint32 // Masked TYPE (RawType & 0x3FFFFFFF), must equal KeybagTypeBackup (1)
	UUID                [16]byte
	HMCK                []byte
	HeaderWrap          uint32
	HasHeaderWrap       bool
	Salt                []byte
	Iterations          uint32
	DPWT                uint32
	HasDPWT             bool
	HasDoubleProtection bool
	DPIC                uint32
	DPSL                []byte
	Classes             []KeybagClass
	UnknownTags         []string
}

// KeybagClass describes one protection class entry in a BackupKeyBag.
type KeybagClass struct {
	UUID       [16]byte
	Class      uint32
	Wrap       uint32
	HasWrap    bool
	KeyType    uint32 // Defaults to KeyTypeAES (0) when KTYP is omitted
	HasKeyType bool
	WrappedKey []byte // 40B RFC 3394 when (Wrap & WrapPasscode) != 0; 32B or absent when Wrap == WrapDevice
	PublicKey  []byte // Optional 32B PBKY (Curve25519 public key)
}

// ParseKeybag parses an iOS BackupKeyBag in read-only decryption-tolerant mode.
func ParseKeybag(data []byte) (*Keybag, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("%w: empty keybag", ErrInvalidKeybag)
	}
	if len(data) > MaxKeybagBytes {
		return nil, fmt.Errorf("%w: %d bytes > %d", ErrKeybagTooLarge, len(data), MaxKeybagBytes)
	}

	bag := &Keybag{
		RawDigest: sha256.Sum256(data),
	}
	headerSeen := map[string]bool{}
	unknownSeen := map[string]bool{}
	uuids := map[[16]byte]bool{}
	classes := map[uint32]bool{}

	var curClass *KeybagClass
	var curClassSeen map[string]bool

	remaining := data
	for len(remaining) != 0 {
		if len(remaining) < 8 {
			return nil, fmt.Errorf("%w: truncated TLV header", ErrInvalidKeybag)
		}
		tagBytes := remaining[:4]
		if !isASCIIKeybagTag(tagBytes) {
			return nil, fmt.Errorf("%w: non-ASCII TLV tag", ErrInvalidKeybag)
		}
		tag := string(tagBytes)
		size := uint64(binary.BigEndian.Uint32(remaining[4:8]))
		if size > uint64(len(remaining)-8) {
			return nil, fmt.Errorf("%w: truncated TLV value for %s", ErrInvalidKeybag, tag)
		}
		value := remaining[8 : 8+int(size)]
		remaining = remaining[8+int(size):]

		if tag == "UUID" {
			if len(value) != 16 {
				return nil, fmt.Errorf("%w: UUID length %d != 16", ErrInvalidKeybag, len(value))
			}
			var u [16]byte
			copy(u[:], value)
			if uuids[u] {
				return nil, fmt.Errorf("%w: duplicate UUID", ErrInvalidKeybag)
			}
			uuids[u] = true
			if !headerSeen["UUID"] {
				headerSeen["UUID"] = true
				bag.UUID = u
				continue
			}
			if len(bag.Classes) >= MaxKeybagClasses {
				return nil, fmt.Errorf("%w: class count exceeds %d", ErrKeybagTooLarge, MaxKeybagClasses)
			}
			bag.Classes = append(bag.Classes, KeybagClass{UUID: u})
			curClass = &bag.Classes[len(bag.Classes)-1]
			curClassSeen = map[string]bool{"UUID": true}
			continue
		}

		if curClass == nil {
			// Header TLV
			switch tag {
			case "VERS", "TYPE", "WRAP", "ITER", "DPWT", "DPIC":
				if headerSeen[tag] {
					return nil, fmt.Errorf("%w: duplicate header tag %s", ErrInvalidKeybag, tag)
				}
				if len(value) != 4 {
					return nil, fmt.Errorf("%w: header tag %s length %d != 4", ErrInvalidKeybag, tag, len(value))
				}
				headerSeen[tag] = true
				v := binary.BigEndian.Uint32(value)
				switch tag {
				case "VERS":
					bag.Version = v
				case "TYPE":
					bag.RawType = v
					bag.Type = v & keybagTypeMask
				case "WRAP":
					bag.HeaderWrap = v
					bag.HasHeaderWrap = true
				case "ITER":
					bag.Iterations = v
				case "DPWT":
					bag.DPWT = v
					bag.HasDPWT = true
				case "DPIC":
					bag.DPIC = v
				}
			case "HMCK", "SALT", "DPSL":
				if headerSeen[tag] {
					return nil, fmt.Errorf("%w: duplicate header tag %s", ErrInvalidKeybag, tag)
				}
				if len(value) < minSaltBytes || len(value) > maxSaltBytes {
					return nil, fmt.Errorf("%w: header tag %s length %d out of range", ErrInvalidKeybag, tag, len(value))
				}
				headerSeen[tag] = true
				cloned := bytes.Clone(value)
				switch tag {
				case "HMCK":
					bag.HMCK = cloned
				case "SALT":
					bag.Salt = cloned
				case "DPSL":
					bag.DPSL = cloned
				}
			default:
				if !unknownSeen[tag] {
					unknownSeen[tag] = true
					bag.UnknownTags = append(bag.UnknownTags, tag)
				}
			}
			continue
		}

		// Class entry TLV
		switch tag {
		case "CLAS", "WRAP", "KTYP":
			if curClassSeen[tag] {
				return nil, fmt.Errorf("%w: duplicate class tag %s", ErrInvalidKeybag, tag)
			}
			if len(value) != 4 {
				return nil, fmt.Errorf("%w: class tag %s length %d != 4", ErrInvalidKeybag, tag, len(value))
			}
			curClassSeen[tag] = true
			v := binary.BigEndian.Uint32(value)
			switch tag {
			case "CLAS":
				curClass.Class = v
			case "WRAP":
				curClass.Wrap = v
				curClass.HasWrap = true
			case "KTYP":
				curClass.KeyType = v
				curClass.HasKeyType = true
			}
		case "WPKY":
			if curClassSeen[tag] {
				return nil, fmt.Errorf("%w: duplicate class tag WPKY", ErrInvalidKeybag)
			}
			if len(value) == 0 || len(value) > maxSaltBytes {
				return nil, fmt.Errorf("%w: class WPKY length %d out of range", ErrInvalidKeybag, len(value))
			}
			curClassSeen[tag] = true
			curClass.WrappedKey = bytes.Clone(value)
		case "PBKY":
			if curClassSeen[tag] {
				return nil, fmt.Errorf("%w: duplicate class tag PBKY", ErrInvalidKeybag)
			}
			if len(value) != 32 {
				return nil, fmt.Errorf("%w: class PBKY length %d != 32", ErrInvalidKeybag, len(value))
			}
			curClassSeen[tag] = true
			curClass.PublicKey = bytes.Clone(value)
		default:
			if !unknownSeen[tag] {
				unknownSeen[tag] = true
				bag.UnknownTags = append(bag.UnknownTags, tag)
			}
		}
	}

	for _, req := range []string{"VERS", "TYPE", "UUID", "SALT", "ITER"} {
		if !headerSeen[req] {
			return nil, fmt.Errorf("%w: missing required header tag %s", ErrInvalidKeybag, req)
		}
	}
	if bag.Version < 2 || bag.Version > 5 {
		return nil, fmt.Errorf("%w: unsupported keybag version %d", ErrUnsupportedKeybag, bag.Version)
	}
	if bag.Type != KeybagTypeBackup {
		return nil, fmt.Errorf("%w: unsupported keybag type 0x%x", ErrUnsupportedKeybag, bag.RawType)
	}
	if bag.Iterations == 0 {
		return nil, fmt.Errorf("%w: ITER must be positive", ErrInvalidKeybag)
	}
	if headerSeen["DPIC"] != headerSeen["DPSL"] {
		return nil, fmt.Errorf("%w: half-paired DPIC/DPSL", ErrInvalidKeybag)
	}
	if headerSeen["DPIC"] {
		if bag.DPIC == 0 {
			return nil, fmt.Errorf("%w: explicit DPIC=0 is invalid", ErrInvalidKeybag)
		}
		bag.HasDoubleProtection = true
	}
	if len(bag.Classes) == 0 {
		return nil, fmt.Errorf("%w: keybag contains no classes", ErrInvalidKeybag)
	}

	for i := range bag.Classes {
		c := &bag.Classes[i]
		if c.Class == 0 || classes[c.Class] {
			return nil, fmt.Errorf("%w: missing, zero, or duplicate CLAS %d", ErrInvalidKeybag, c.Class)
		}
		if !c.HasWrap {
			return nil, fmt.Errorf("%w: class %d missing required WRAP tag", ErrInvalidKeybag, c.Class)
		}
		classes[c.Class] = true
		if (c.Wrap & WrapPasscode) != 0 {
			if len(c.WrappedKey) != 40 {
				return nil, fmt.Errorf("%w: passcode-wrapped class %d requires 40-byte WPKY, got %d", ErrInvalidKeybag, c.Class, len(c.WrappedKey))
			}
		} else if c.Wrap == WrapDevice && len(c.WrappedKey) != 0 && len(c.WrappedKey) != 32 {
			// Device-only classes carry a 32-byte AES-CBC WPKY (or omit WPKY).
			return nil, fmt.Errorf("%w: device-only class %d WPKY length %d must be 0 or 32", ErrInvalidKeybag, c.Class, len(c.WrappedKey))
		}
	}

	sort.Strings(bag.UnknownTags)
	return bag, nil
}

func isASCIIKeybagTag(b []byte) bool {
	if len(b) != 4 {
		return false
	}
	for _, ch := range b {
		if ch < 0x20 || ch > 0x7e {
			return false
		}
	}
	return true
}

// UnlockedKeybag holds the offline-usable symmetric AES class keys unwrapped from a
// BackupKeyBag, alongside explicit classifications for non-offline classes.
//
// Memory-clearing note: Zeroize overwrites map values with zero arrays and deletes map entries,
// which clears the active keybag map slots; however, Go map bucket storage copies and GC
// internals cannot be guaranteed physically erased in user space.
type UnlockedKeybag struct {
	RawDigest [32]byte // SHA-256 of raw BackupKeyBag bytes

	// ClassKeys stores ONLY offline-decryptable symmetric AES keys (WRAP == 2 && KTYP == 0).
	// WRAP == 3 (outer passcode + inner hardware UID) and KTYP == 1 (Curve25519) are NEVER
	// placed in ClassKeys.
	ClassKeys map[uint32][32]byte

	// DeviceOnlyClasses records classes requiring device hardware keys (WRAP == 1 or WRAP == 3).
	DeviceOnlyClasses map[uint32]struct{}

	// UnsupportedKeyTypeClasses records passcode-wrapped classes whose KTYP != 0
	// (such as WRAP == 2 && KTYP == 1 Curve25519).
	UnsupportedKeyTypeClasses map[uint32]struct{}

	// UnsupportedClasses records classes with WRAP == 0 or unknown wrap bit combinations.
	UnsupportedClasses map[uint32]struct{}

	// VerifiedClassCount is the number of passcode-wrapped classes whose outer RFC 3394
	// integrity check succeeded during UnlockKeybag.
	VerifiedClassCount int
}

// Zeroize overwrites symmetric class key entries and clears the key maps.
func (u *UnlockedKeybag) Zeroize() {
	if u == nil {
		return
	}
	var zero [32]byte
	for class := range u.ClassKeys {
		u.ClassKeys[class] = zero
		delete(u.ClassKeys, class)
	}
	clear(u.DeviceOnlyClasses)
	clear(u.UnsupportedKeyTypeClasses)
	clear(u.UnsupportedClasses)
	clear(u.RawDigest[:])
	u.VerifiedClassCount = 0
}

// LookupClassKey returns the offline symmetric key for class, or a specific sentinel error
// distinguishing device-only, unsupported key type, unsupported wrap, and missing classes.
func (u *UnlockedKeybag) LookupClassKey(class uint32) ([32]byte, error) {
	var zero [32]byte
	if u == nil || class == 0 {
		return zero, ErrClassKeyNotFound
	}
	if key, ok := u.ClassKeys[class]; ok {
		return key, nil
	}
	if _, ok := u.DeviceOnlyClasses[class]; ok {
		return zero, fmt.Errorf("%w: class %d", ErrDeviceOnlyClass, class)
	}
	if _, ok := u.UnsupportedKeyTypeClasses[class]; ok {
		return zero, fmt.Errorf("%w: class %d", ErrUnsupportedKeyType, class)
	}
	if _, ok := u.UnsupportedClasses[class]; ok {
		return zero, fmt.Errorf("%w: class %d", ErrUnsupportedClass, class)
	}
	return zero, fmt.Errorf("%w: class %d", ErrClassKeyNotFound, class)
}

// UnlockKeybag derives the passcode key and unwraps all offline-decryptable classes in bag.
//
// Class handling matrix:
//   - WRAP == 0: classified into UnsupportedClasses (no error).
//   - WRAP == 1: classified into DeviceOnlyClasses without RFC 3394 unwrap (no error).
//   - WRAP == 2 && KTYP == 0: RFC 3394 unwrapped into ClassKeys.
//   - WRAP == 2 && KTYP != 0 (e.g. KTYP == 1 Curve25519): outer RFC 3394 verifies password,
//     unwrapped bytes are cleared immediately, classified into UnsupportedKeyTypeClasses.
//   - WRAP == 3 (any KTYP): outer RFC 3394 verifies password, unwrapped bytes are cleared
//     immediately, classified into DeviceOnlyClasses (and UnsupportedKeyTypeClasses if KTYP != 0),
//     NEVER stored in ClassKeys.
//   - Other WRAP with (WRAP & 2) != 0: outer RFC 3394 verifies password, unwrapped bytes are
//     cleared immediately, classified into UnsupportedClasses.
//   - Other WRAP with (WRAP & 2) == 0: classified into UnsupportedClasses (no error).
func UnlockKeybag(ctx context.Context, bag *Keybag, password []byte) (*UnlockedKeybag, error) {
	if bag == nil {
		return nil, ErrInvalidKeybag
	}
	if len(password) == 0 {
		return nil, ErrEmptyPassword
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Pre-validate that at least one passcode-wrapped class exists (with 40B WPKY) BEFORE
	// running potentially expensive PBKDF2 derivation (up to 20M iterations).
	hasPasscodeClass := false
	for _, c := range bag.Classes {
		if (c.Wrap & WrapPasscode) != 0 {
			if len(c.WrappedKey) != 40 {
				return nil, fmt.Errorf("%w: passcode-wrapped class %d WPKY length %d != 40", ErrInvalidKeybag, c.Class, len(c.WrappedKey))
			}
			hasPasscodeClass = true
		}
	}
	if !hasPasscodeClass {
		return nil, ErrNoPasscodeWrappedClasses
	}
	passcodeKey, err := DerivePasscodeKey(ctx, bag, password)
	if err != nil {
		return nil, err
	}
	defer clear(passcodeKey[:])

	out := &UnlockedKeybag{
		RawDigest:                 bag.RawDigest,
		ClassKeys:                 make(map[uint32][32]byte),
		DeviceOnlyClasses:         make(map[uint32]struct{}),
		UnsupportedKeyTypeClasses: make(map[uint32]struct{}),
		UnsupportedClasses:        make(map[uint32]struct{}),
	}

	for _, c := range bag.Classes {
		if err := ctx.Err(); err != nil {
			out.Zeroize()
			return nil, err
		}
		if (c.Wrap & WrapPasscode) == 0 {
			switch c.Wrap {
			case WrapDevice:
				out.DeviceOnlyClasses[c.Class] = struct{}{}
			default:
				out.UnsupportedClasses[c.Class] = struct{}{}
			}
			continue
		}

		if len(c.WrappedKey) != 40 {
			out.Zeroize()
			return nil, fmt.Errorf("%w: passcode-wrapped class %d WPKY length %d != 40", ErrInvalidKeybag, c.Class, len(c.WrappedKey))
		}
		unwrapped, err := UnwrapKey32(passcodeKey[:], c.WrappedKey)
		if err != nil {
			clear(unwrapped[:])
			out.Zeroize()
			return nil, ErrIncorrectPassword
		}
		out.VerifiedClassCount++

		switch c.Wrap {
		case WrapPasscode:
			if c.KeyType == KeyTypeAES {
				out.ClassKeys[c.Class] = unwrapped
				clear(unwrapped[:])
			} else {
				clear(unwrapped[:])
				out.UnsupportedKeyTypeClasses[c.Class] = struct{}{}
			}
		case WrapBoth:
			clear(unwrapped[:])
			out.DeviceOnlyClasses[c.Class] = struct{}{}
			if c.KeyType != KeyTypeAES {
				out.UnsupportedKeyTypeClasses[c.Class] = struct{}{}
			}
		default:
			clear(unwrapped[:])
			out.UnsupportedClasses[c.Class] = struct{}{}
		}
	}

	if out.VerifiedClassCount == 0 {
		out.Zeroize()
		return nil, ErrNoPasscodeWrappedClasses
	}
	if err := ctx.Err(); err != nil {
		out.Zeroize()
		return nil, err
	}
	return out, nil
}
