package ioscrypto

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/pbkdf2"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"testing"
	"time"
)

func tlv(tag string, val []byte) []byte {
	out := make([]byte, 8+len(val))
	copy(out[:4], tag)
	binary.BigEndian.PutUint32(out[4:8], uint32(len(val)))
	copy(out[8:], val)
	return out
}

func u32(v uint32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, v)
	return b
}

// testRFC3394Wrap is an independent test-only RFC 3394 wrapper for synthetic fixtures.
func testRFC3394Wrap(t testing.TB, kek, plain []byte) []byte {
	t.Helper()
	blockCipher, err := aes.NewCipher(kek)
	if err != nil {
		t.Fatal(err)
	}
	if len(plain) != 32 {
		t.Fatalf("expected 32-byte plaintext key, got %d", len(plain))
	}
	r := make([]byte, 40)
	copy(r[:8], rfc3394DefaultAIV[:])
	copy(r[8:], plain)
	var block [16]byte
	for j := 0; j < 6; j++ {
		for i := 1; i <= 4; i++ {
			copy(block[:8], r[:8])
			copy(block[8:], r[i*8:(i+1)*8])
			blockCipher.Encrypt(block[:], block[:])
			binary.BigEndian.PutUint64(r[:8], binary.BigEndian.Uint64(block[:8])^uint64(4*j+i))
			copy(r[i*8:(i+1)*8], block[8:])
		}
	}
	return r
}

func testDerivePasscodeKey(t testing.TB, password string, salt, dpsl []byte, iter, dpic int) []byte {
	t.Helper()
	input := password
	if dpic > 0 {
		stage1, err := pbkdf2.Key(sha256.New, password, dpsl, dpic, 32)
		if err != nil {
			t.Fatal(err)
		}
		input = string(stage1)
	}
	out, err := pbkdf2.Key(sha1.New, input, salt, iter, 32)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

type testClassSpec struct {
	class     uint32
	wrap      uint32
	omitWrap  bool
	ktyp      uint32
	omitKTYP  bool
	wpky      []byte // explicit raw WPKY; nil generates wrapped plainKey when wrap&2 != 0
	omitWPKY  bool
	plainKey  []byte
	pbky      []byte
	extraTLVs [][2]any
}

func buildSyntheticKeybag(t testing.TB, rawType uint32, password string, salt, dpsl []byte, iter, dpic uint32, headerExtras [][2]any, specs []testClassSpec) ([]byte, []byte) {
	t.Helper()
	passKey := testDerivePasscodeKey(t, password, salt, dpsl, int(iter), int(dpic))

	var buf []byte
	buf = append(buf, tlv("VERS", u32(5))...)
	buf = append(buf, tlv("TYPE", u32(rawType))...)
	buf = append(buf, tlv("UUID", bytes.Repeat([]byte{0x01}, 16))...)
	buf = append(buf, tlv("HMCK", bytes.Repeat([]byte{0x02}, 40))...)
	buf = append(buf, tlv("WRAP", u32(0))...)
	buf = append(buf, tlv("SALT", salt)...)
	buf = append(buf, tlv("ITER", u32(iter))...)
	if dpic > 0 || dpsl != nil {
		buf = append(buf, tlv("DPWT", u32(1))...)
		if dpic > 0 {
			buf = append(buf, tlv("DPIC", u32(dpic))...)
		}
		if dpsl != nil {
			buf = append(buf, tlv("DPSL", dpsl)...)
		}
	}
	for _, extra := range headerExtras {
		buf = append(buf, tlv(extra[0].(string), extra[1].([]byte))...)
	}

	for idx, spec := range specs {
		var u [16]byte
		binary.BigEndian.PutUint32(u[:4], uint32(idx+100))
		binary.BigEndian.PutUint32(u[12:], spec.class)
		buf = append(buf, tlv("UUID", u[:])...)
		buf = append(buf, tlv("CLAS", u32(spec.class))...)
		if !spec.omitWrap {
			buf = append(buf, tlv("WRAP", u32(spec.wrap))...)
		}
		if !spec.omitKTYP {
			buf = append(buf, tlv("KTYP", u32(spec.ktyp))...)
		}
		if !spec.omitWPKY {
			wpky := spec.wpky
			if wpky == nil && (spec.wrap&WrapPasscode) != 0 {
				plain := spec.plainKey
				if plain == nil {
					plain = bytes.Repeat([]byte{byte(spec.class + 0x20)}, 32)
				}
				wpky = testRFC3394Wrap(t, passKey, plain)
			}
			if wpky != nil {
				buf = append(buf, tlv("WPKY", wpky)...)
			}
		}
		if spec.pbky != nil {
			buf = append(buf, tlv("PBKY", spec.pbky)...)
		}
		for _, extra := range spec.extraTLVs {
			buf = append(buf, tlv(extra[0].(string), extra[1].([]byte))...)
		}
	}
	return buf, passKey
}

func TestParseAndUnlockKeybagFullClassMatrix(t *testing.T) {
	salt := bytes.Repeat([]byte{0x11}, 20)
	dpsl := bytes.Repeat([]byte{0x22}, 20)
	class1Plain := bytes.Repeat([]byte{0xA1}, 32)
	class2Plain := bytes.Repeat([]byte{0xA2}, 32)
	class3Plain := bytes.Repeat([]byte{0xA3}, 32)
	class11Priv := bytes.Repeat([]byte{0xB1}, 32)
	class11Pub := bytes.Repeat([]byte{0xC1}, 32)
	class19Outer := bytes.Repeat([]byte{0xD1}, 32)
	deviceOnlyCBC := bytes.Repeat([]byte{0xE1}, 32)

	raw, _ := buildSyntheticKeybag(
		t,
		0x40000001, // High flag bit set on TYPE; masked value == 1
		"synthetic-passcode",
		salt, dpsl, 4, 4,
		[][2]any{{"FUTR", []byte{1, 2, 3, 4}}},
		[]testClassSpec{
			// Class 1: WRAP=2, explicit KTYP=0 (AES symmetric -> offline ClassKeys)
			{class: 1, wrap: WrapPasscode, ktyp: KeyTypeAES, plainKey: class1Plain},
			// Class 2: WRAP=2, omitted KTYP (defaults to 0 AES -> offline ClassKeys)
			{class: 2, wrap: WrapPasscode, omitKTYP: true, plainKey: class2Plain},
			// Class 3: WRAP=2, KTYP=0, unknown future class tag tolerated
			{class: 3, wrap: WrapPasscode, ktyp: KeyTypeAES, plainKey: class3Plain, extraTLVs: [][2]any{{"XTAG", []byte("ok")}}},
			// Class 4: WRAP=1 (device-only) with 32B AES-CBC WPKY (NOT 40B RFC 3394!)
			{class: 4, wrap: WrapDevice, ktyp: KeyTypeAES, wpky: deviceOnlyCBC},
			// Class 5: WRAP=1 (device-only) with missing WPKY
			{class: 5, wrap: WrapDevice, ktyp: KeyTypeAES, omitWPKY: true},
			// Class 6: WRAP=0 (unwrapped / unsupported) with missing WPKY
			{class: 6, wrap: WrapNone, omitKTYP: true, omitWPKY: true},
			// Class 7: WRAP=0 with 32B raw WPKY
			{class: 7, wrap: WrapNone, ktyp: KeyTypeAES, wpky: bytes.Repeat([]byte{0x07}, 32)},
			// Class 11: WRAP=2, KTYP=1 (Curve25519) + 32B PBKY -> outer verify only, NEVER in ClassKeys
			{class: 11, wrap: WrapPasscode, ktyp: KeyTypeCurve25519, plainKey: class11Priv, pbky: class11Pub},
			// Class 19: WRAP=3 (outer passcode + inner hardware) -> outer verify only, NEVER in ClassKeys
			{class: 19, wrap: WrapBoth, ktyp: KeyTypeAES, plainKey: class19Outer},
			// Class 20: WRAP=6 (unknown wrap bit with passcode bit 2) -> outer verify only, UnsupportedClasses
			{class: 20, wrap: 6, ktyp: KeyTypeAES, plainKey: bytes.Repeat([]byte{0x99}, 32)},
		},
	)

	// Strict mode MUST reject this bag (high TYPE bit, unknown tags, WRAP=1/0/6, KTYP=1, PBKY, missing KTYP/WPKY).
	if _, err := ParseStrictKeybag(raw); err == nil {
		t.Fatal("ParseStrictKeybag unexpectedly accepted tolerant-only keybag")
	}

	bag, err := ParseKeybag(raw)
	if err != nil {
		t.Fatalf("ParseKeybag failed: %v", err)
	}
	if bag.RawType != 0x40000001 || bag.Type != KeybagTypeBackup {
		t.Fatalf("unexpected TYPE metadata: raw=0x%x masked=%d", bag.RawType, bag.Type)
	}
	if !bag.HasHeaderWrap || bag.HeaderWrap != 0 || !bag.HasDPWT || bag.DPWT != 1 {
		t.Fatalf("header metadata lost: wrap=(%v,%d) dpwt=(%v,%d)", bag.HasHeaderWrap, bag.HeaderWrap, bag.HasDPWT, bag.DPWT)
	}
	if !bag.HasDoubleProtection || bag.DPIC != 4 || !bytes.Equal(bag.DPSL, dpsl) {
		t.Fatalf("double protection metadata mismatch: %+v", bag)
	}
	if len(bag.UnknownTags) != 2 || bag.UnknownTags[0] != "FUTR" || bag.UnknownTags[1] != "XTAG" {
		t.Fatalf("unexpected unknown tags: %v", bag.UnknownTags)
	}

	unlocked, err := UnlockKeybag(context.Background(), bag, []byte("synthetic-passcode"))
	if err != nil {
		t.Fatalf("UnlockKeybag failed: %v", err)
	}

	// Verify exact symmetric ClassKeys membership (ONLY classes 1, 2, 3).
	if len(unlocked.ClassKeys) != 3 {
		t.Fatalf("expected 3 symmetric class keys, got %d: %v", len(unlocked.ClassKeys), unlocked.ClassKeys)
	}
	for class, want := range map[uint32][]byte{1: class1Plain, 2: class2Plain, 3: class3Plain} {
		got, err := unlocked.LookupClassKey(class)
		if err != nil || !bytes.Equal(got[:], want) {
			t.Fatalf("class %d lookup failed: got=%x want=%x err=%v", class, got, want, err)
		}
	}

	// Verify WRAP=1 (4, 5) and WRAP=3 (19) are classified as DeviceOnlyClasses and NEVER in ClassKeys.
	for _, class := range []uint32{4, 5, 19} {
		if _, ok := unlocked.ClassKeys[class]; ok {
			t.Fatalf("device-only class %d leaked into ClassKeys", class)
		}
		if _, ok := unlocked.DeviceOnlyClasses[class]; !ok {
			t.Fatalf("class %d missing from DeviceOnlyClasses", class)
		}
		if _, err := unlocked.LookupClassKey(class); !errors.Is(err, ErrDeviceOnlyClass) {
			t.Fatalf("class %d lookup err=%v, want ErrDeviceOnlyClass", class, err)
		}
	}

	// Verify WRAP=2 && KTYP=1 (11) is in UnsupportedKeyTypeClasses and NEVER in ClassKeys.
	if _, ok := unlocked.ClassKeys[11]; ok {
		t.Fatal("Curve25519 class 11 leaked into ClassKeys")
	}
	if _, ok := unlocked.UnsupportedKeyTypeClasses[11]; !ok {
		t.Fatal("class 11 missing from UnsupportedKeyTypeClasses")
	}
	if _, err := unlocked.LookupClassKey(11); !errors.Is(err, ErrUnsupportedKeyType) {
		t.Fatalf("class 11 lookup err=%v, want ErrUnsupportedKeyType", err)
	}

	// Verify WRAP=0 (6, 7) and WRAP=6 (20) are in UnsupportedClasses.
	for _, class := range []uint32{6, 7, 20} {
		if _, ok := unlocked.UnsupportedClasses[class]; !ok {
			t.Fatalf("class %d missing from UnsupportedClasses", class)
		}
		if _, err := unlocked.LookupClassKey(class); !errors.Is(err, ErrUnsupportedClass) {
			t.Fatalf("class %d lookup err=%v, want ErrUnsupportedClass", class, err)
		}
	}

	// Verified classes: 1, 2, 3, 11, 19, 20 = 6 passcode-wrapped classes.
	if unlocked.VerifiedClassCount != 6 {
		t.Fatalf("VerifiedClassCount=%d, want 6", unlocked.VerifiedClassCount)
	}

	// Wrong password must fail cleanly with ErrIncorrectPassword.
	if _, err := UnlockKeybag(context.Background(), bag, []byte("wrong-passcode")); !errors.Is(err, ErrIncorrectPassword) {
		t.Fatalf("wrong password err=%v, want ErrIncorrectPassword", err)
	}

	// Tampering outer WPKY on WRAP=3 or KTYP=1 class must reject the password even if class 1..3 match.
	for _, targetClass := range []uint32{11, 19} {
		mutBag, err := ParseKeybag(raw)
		if err != nil {
			t.Fatal(err)
		}
		for i := range mutBag.Classes {
			if mutBag.Classes[i].Class == targetClass {
				mutBag.Classes[i].WrappedKey[0] ^= 0xff
			}
		}
		if _, err := UnlockKeybag(context.Background(), mutBag, []byte("synthetic-passcode")); !errors.Is(err, ErrIncorrectPassword) {
			t.Fatalf("tampered class %d err=%v, want ErrIncorrectPassword", targetClass, err)
		}
	}

	// Zeroize clears all key material and metadata maps.
	unlocked.Zeroize()
	if len(unlocked.ClassKeys) != 0 || len(unlocked.DeviceOnlyClasses) != 0 || unlocked.VerifiedClassCount != 0 {
		t.Fatalf("Zeroize did not clear unlocked keybag: %+v", unlocked)
	}
	if unlocked.RawDigest != ([32]byte{}) {
		t.Fatal("Zeroize did not clear RawDigest")
	}
}

func TestParseKeybagRelaxedClassLimitAndSingleStageIOS100(t *testing.T) {
	salt := bytes.Repeat([]byte{0x33}, 20)
	// Test 80 classes (> strict 32 limit, <= tolerant 128 limit) in iOS 10.0-10.1 single-stage mode (no DPIC/DPSL).
	specs := make([]testClassSpec, 80)
	for i := range specs {
		specs[i] = testClassSpec{
			class: uint32(i + 1),
			wrap:  WrapPasscode,
			ktyp:  KeyTypeAES,
		}
	}
	raw, _ := buildSyntheticKeybag(t, 1, "ios10-passcode", salt, nil, 4, 0, nil, specs)

	// Strict mode must reject >32 classes.
	if _, err := ParseStrictKeybag(raw); !errors.Is(err, ErrKeybagTooLarge) {
		t.Fatalf("strict parser err=%v, want ErrKeybagTooLarge", err)
	}

	bag, err := ParseKeybag(raw)
	if err != nil {
		t.Fatalf("ParseKeybag failed on 80-class iOS 10.0 keybag: %v", err)
	}
	if bag.HasDoubleProtection || bag.DPIC != 0 || bag.DPSL != nil {
		t.Fatalf("unexpected double protection on single-stage keybag: %+v", bag)
	}
	unlocked, err := UnlockKeybag(context.Background(), bag, []byte("ios10-passcode"))
	if err != nil {
		t.Fatalf("UnlockKeybag failed on single-stage keybag: %v", err)
	}
	defer unlocked.Zeroize()
	if len(unlocked.ClassKeys) != 80 {
		t.Fatalf("got %d unlocked classes, want 80", len(unlocked.ClassKeys))
	}

	// Exceeding MaxKeybagClasses (129 classes) must still be rejected.
	tooMany := make([]testClassSpec, MaxKeybagClasses+1)
	for i := range tooMany {
		tooMany[i] = testClassSpec{class: uint32(i + 1), wrap: WrapDevice, omitWPKY: true}
	}
	rawTooMany, _ := buildSyntheticKeybag(t, 1, "ios10-passcode", salt, nil, 2, 0, nil, tooMany)
	if _, err := ParseKeybag(rawTooMany); !errors.Is(err, ErrKeybagTooLarge) {
		t.Fatalf("129-class keybag err=%v, want ErrKeybagTooLarge", err)
	}
}

func TestParseKeybagRejectsInvalidStructures(t *testing.T) {
	salt := bytes.Repeat([]byte{0x44}, 20)
	dpsl := bytes.Repeat([]byte{0x55}, 20)

	t.Run("half-paired DPIC without DPSL", func(t *testing.T) {
		var buf []byte
		buf = append(buf, tlv("VERS", u32(5))...)
		buf = append(buf, tlv("TYPE", u32(1))...)
		buf = append(buf, tlv("UUID", bytes.Repeat([]byte{1}, 16))...)
		buf = append(buf, tlv("SALT", salt)...)
		buf = append(buf, tlv("ITER", u32(2))...)
		buf = append(buf, tlv("DPIC", u32(2))...)
		buf = append(buf, tlv("UUID", bytes.Repeat([]byte{2}, 16))...)
		buf = append(buf, tlv("CLAS", u32(1))...)
		buf = append(buf, tlv("WRAP", u32(WrapDevice))...)
		if _, err := ParseKeybag(buf); !errors.Is(err, ErrInvalidKeybag) {
			t.Fatalf("err=%v, want ErrInvalidKeybag", err)
		}
	})

	t.Run("half-paired DPSL without DPIC", func(t *testing.T) {
		raw, _ := buildSyntheticKeybag(t, 1, "pw", salt, dpsl, 2, 0, nil, []testClassSpec{
			{class: 1, wrap: WrapDevice, omitWPKY: true},
		})
		if _, err := ParseKeybag(raw); !errors.Is(err, ErrInvalidKeybag) {
			t.Fatalf("err=%v, want ErrInvalidKeybag", err)
		}
	})

	t.Run("explicit zero ITER", func(t *testing.T) {
		var buf []byte
		buf = append(buf, tlv("VERS", u32(5))...)
		buf = append(buf, tlv("TYPE", u32(1))...)
		buf = append(buf, tlv("UUID", bytes.Repeat([]byte{1}, 16))...)
		buf = append(buf, tlv("SALT", salt)...)
		buf = append(buf, tlv("ITER", u32(0))...)
		buf = append(buf, tlv("UUID", bytes.Repeat([]byte{2}, 16))...)
		buf = append(buf, tlv("CLAS", u32(1))...)
		buf = append(buf, tlv("WRAP", u32(WrapDevice))...)
		if _, err := ParseKeybag(buf); !errors.Is(err, ErrInvalidKeybag) {
			t.Fatalf("err=%v, want ErrInvalidKeybag", err)
		}
	})

	t.Run("explicit zero DPIC with DPSL", func(t *testing.T) {
		var buf []byte
		buf = append(buf, tlv("VERS", u32(5))...)
		buf = append(buf, tlv("TYPE", u32(1))...)
		buf = append(buf, tlv("UUID", bytes.Repeat([]byte{1}, 16))...)
		buf = append(buf, tlv("SALT", salt)...)
		buf = append(buf, tlv("ITER", u32(2))...)
		buf = append(buf, tlv("DPIC", u32(0))...)
		buf = append(buf, tlv("DPSL", dpsl)...)
		buf = append(buf, tlv("UUID", bytes.Repeat([]byte{2}, 16))...)
		buf = append(buf, tlv("CLAS", u32(1))...)
		buf = append(buf, tlv("WRAP", u32(WrapDevice))...)
		if _, err := ParseKeybag(buf); !errors.Is(err, ErrInvalidKeybag) {
			t.Fatalf("err=%v, want ErrInvalidKeybag", err)
		}
	})

	t.Run("WRAP=2 requires 40-byte WPKY", func(t *testing.T) {
		raw, _ := buildSyntheticKeybag(t, 1, "pw", salt, dpsl, 2, 2, nil, []testClassSpec{
			{class: 1, wrap: WrapPasscode, ktyp: KeyTypeAES, wpky: bytes.Repeat([]byte{1}, 32)},
		})
		if _, err := ParseKeybag(raw); !errors.Is(err, ErrInvalidKeybag) {
			t.Fatalf("32B WPKY on WRAP=2 err=%v, want ErrInvalidKeybag", err)
		}
	})

	t.Run("only device-only classes cannot verify password", func(t *testing.T) {
		raw, _ := buildSyntheticKeybag(t, 1, "pw", salt, dpsl, 2, 2, nil, []testClassSpec{
			{class: 4, wrap: WrapDevice, omitWPKY: true},
			{class: 6, wrap: WrapNone, omitWPKY: true},
		})
		bag, err := ParseKeybag(raw)
		if err != nil {
			t.Fatalf("ParseKeybag failed: %v", err)
		}
		if _, err := UnlockKeybag(context.Background(), bag, []byte("pw")); !errors.Is(err, ErrNoPasscodeWrappedClasses) {
			t.Fatalf("UnlockKeybag err=%v, want ErrNoPasscodeWrappedClasses", err)
		}
	})

	t.Run("non-backup TYPE rejected", func(t *testing.T) {
		raw, _ := buildSyntheticKeybag(t, 2, "pw", salt, dpsl, 2, 2, nil, []testClassSpec{
			{class: 1, wrap: WrapPasscode, ktyp: KeyTypeAES},
		})
		if _, err := ParseKeybag(raw); !errors.Is(err, ErrUnsupportedKeybag) {
			t.Fatalf("err=%v, want ErrUnsupportedKeybag", err)
		}
	})

	t.Run("WPKY before WRAP within class still validates", func(t *testing.T) {
		passKey := testDerivePasscodeKey(t, "pw", salt, dpsl, 2, 2)
		var buf []byte
		buf = append(buf, tlv("VERS", u32(5))...)
		buf = append(buf, tlv("TYPE", u32(1))...)
		buf = append(buf, tlv("UUID", bytes.Repeat([]byte{1}, 16))...)
		buf = append(buf, tlv("SALT", salt)...)
		buf = append(buf, tlv("ITER", u32(2))...)
		buf = append(buf, tlv("DPIC", u32(2))...)
		buf = append(buf, tlv("DPSL", dpsl)...)
		buf = append(buf, tlv("UUID", bytes.Repeat([]byte{2}, 16))...)
		buf = append(buf, tlv("WPKY", testRFC3394Wrap(t, passKey, bytes.Repeat([]byte{0x77}, 32)))...)
		buf = append(buf, tlv("CLAS", u32(1))...)
		buf = append(buf, tlv("WRAP", u32(WrapPasscode))...)

		bag, err := ParseKeybag(buf)
		if err != nil {
			t.Fatalf("ParseKeybag failed when WPKY precedes WRAP: %v", err)
		}
		unlocked, err := UnlockKeybag(context.Background(), bag, []byte("pw"))
		if err != nil {
			t.Fatalf("UnlockKeybag failed: %v", err)
		}
		defer unlocked.Zeroize()
		if got := unlocked.ClassKeys[1]; !bytes.Equal(got[:], bytes.Repeat([]byte{0x77}, 32)) {
			t.Fatalf("unexpected key: %x", got)
		}
	})
}

func TestStrictKeybagMatchesLegacyIdentityAndFailClosedSemantics(t *testing.T) {
	salt := bytes.Repeat([]byte{0x66}, 20)
	dpsl := bytes.Repeat([]byte{0x77}, 20)
	specsA := []testClassSpec{
		{class: 1, wrap: WrapPasscode, ktyp: KeyTypeAES, plainKey: bytes.Repeat([]byte{0x11}, 32)},
		{class: 19, wrap: WrapBoth, ktyp: KeyTypeAES, plainKey: bytes.Repeat([]byte{0x19}, 32)},
	}
	specsB := []testClassSpec{specsA[1], specsA[0]}
	// Ensure identical UUIDs per class so reordering classes yields identical structural Identity().
	rawA, _ := buildSyntheticKeybag(t, 1, "pw", salt, dpsl, 2, 2, nil, specsA)
	// Manually build reordered version with same per-class UUIDs.
	bagA, err := ParseStrictKeybag(rawA)
	if err != nil {
		t.Fatalf("ParseStrictKeybag(rawA): %v", err)
	}
	reordered := &StrictKeybag{
		Header: bagA.Header,
		Keys:   []map[string][]byte{bagA.Keys[1], bagA.Keys[0]},
	}
	if bagA.Identity() != reordered.Identity() {
		t.Fatal("reordering classes changed StrictKeybag identity")
	}
	if err := bagA.VerifyPassword(context.Background(), []byte("pw")); err != nil {
		t.Fatalf("VerifyPassword valid: %v", err)
	}
	if err := bagA.VerifyPassword(context.Background(), []byte("wrong")); !errors.Is(err, ErrIncorrectPassword) {
		t.Fatalf("VerifyPassword wrong: %v", err)
	}

	// Single-variable strict failures: valid WPKY with KTYP=1 or WRAP=1 must fail closed.
	rawKtyp, _ := buildSyntheticKeybag(t, 1, "pw", salt, dpsl, 2, 2, nil, []testClassSpec{
		{class: 1, wrap: WrapPasscode, ktyp: KeyTypeCurve25519},
	})
	if err := VerifyStrictKeybagPassword(context.Background(), rawKtyp, []byte("pw")); !errors.Is(err, ErrUnsupportedKeybag) {
		t.Fatalf("strict KTYP=1 with valid WPKY err=%v, want ErrUnsupportedKeybag", err)
	}
	rawWrap1, _ := buildSyntheticKeybag(t, 1, "pw", salt, dpsl, 2, 2, nil, []testClassSpec{
		{class: 1, wrap: WrapDevice, ktyp: KeyTypeAES, wpky: testRFC3394Wrap(t, testDerivePasscodeKey(t, "pw", salt, dpsl, 2, 2), bytes.Repeat([]byte{1}, 32))},
	})
	if err := VerifyStrictKeybagPassword(context.Background(), rawWrap1, []byte("pw")); !errors.Is(err, ErrUnsupportedKeybag) {
		t.Fatalf("strict WRAP=1 with valid 40B WPKY err=%v, want ErrUnsupportedKeybag", err)
	}
	_ = specsB
}

func TestUnlockKeybagNilContextDoesNotPanic(t *testing.T) {
	salt := bytes.Repeat([]byte{0x12}, 20)
	dpsl := bytes.Repeat([]byte{0x34}, 20)
	raw, _ := buildSyntheticKeybag(t, 1, "pw", salt, dpsl, 2, 2, nil, []testClassSpec{
		{class: 1, wrap: WrapPasscode, ktyp: KeyTypeAES, plainKey: bytes.Repeat([]byte{0xaa}, 32)},
	})
	bag, err := ParseKeybag(raw)
	if err != nil {
		t.Fatal(err)
	}
	// Passing nil context must match VerifyPassword/PBKDF2Key/VerifyCBCStream and never panic.
	//nolint:staticcheck // intentionally testing nil context handling
	unlocked, err := UnlockKeybag(nil, bag, []byte("pw"))
	if err != nil {
		t.Fatalf("UnlockKeybag(nil, ...) failed: %v", err)
	}
	defer unlocked.Zeroize()
	if len(unlocked.ClassKeys) != 1 {
		t.Fatalf("expected 1 class key, got %d", len(unlocked.ClassKeys))
	}

	// Empty strict keybag must be classified as ErrInvalidKeybag (not ErrKeybagTooLarge).
	for _, empty := range [][]byte{nil, {}} {
		if _, err := ParseStrictKeybag(empty); !errors.Is(err, ErrInvalidKeybag) || errors.Is(err, ErrKeybagTooLarge) {
			t.Fatalf("ParseStrictKeybag(len=%d) err=%v, want ErrInvalidKeybag", len(empty), err)
		}
	}
}

// TestKeybagIOS2731ClassDistribution validates a fully synthetic keybag matching the observed
// real iOS 27.3.1 class layout (CLAS 1-11, 17-19; WRAP=2 for 1-4, 6-8, 17-18; WRAP=3 for
// 5, 9-11, 19; all KTYP=0 and 40-byte WPKY; zero real device key material).
func TestKeybagIOS2731ClassDistribution(t *testing.T) {
	salt := bytes.Repeat([]byte{0x27}, 20)
	dpsl := bytes.Repeat([]byte{0x31}, 20)
	wrap2Classes := []uint32{1, 2, 3, 4, 6, 7, 8, 17, 18}
	wrap3Classes := []uint32{5, 9, 10, 11, 19}

	specs := make([]testClassSpec, 0, len(wrap2Classes)+len(wrap3Classes))
	wantKeys := make(map[uint32][]byte, len(wrap2Classes))
	for _, c := range wrap2Classes {
		k := bytes.Repeat([]byte{byte(0x40 + c)}, 32)
		wantKeys[c] = k
		specs = append(specs, testClassSpec{class: c, wrap: WrapPasscode, ktyp: KeyTypeAES, plainKey: k})
	}
	for _, c := range wrap3Classes {
		k := bytes.Repeat([]byte{byte(0x80 + c)}, 32)
		specs = append(specs, testClassSpec{class: c, wrap: WrapBoth, ktyp: KeyTypeAES, plainKey: k})
	}

	raw, _ := buildSyntheticKeybag(t, 1, "synthetic-ios27-pw", salt, dpsl, 4, 4, nil, specs)

	// 1. Strict mode (sameHistoryEncryption) accepts and verifies all 14 classes.
	strictBag, err := ParseStrictKeybag(raw)
	if err != nil {
		t.Fatalf("ParseStrictKeybag(iOS 27.3.1 layout) failed: %v", err)
	}
	if err := strictBag.VerifyPassword(context.Background(), []byte("synthetic-ios27-pw")); err != nil {
		t.Fatalf("StrictKeybag.VerifyPassword failed: %v", err)
	}

	// 2. Decrypt-tolerant mode unlocks WRAP=2 classes into ClassKeys and isolates WRAP=3 into DeviceOnlyClasses.
	bag, err := ParseKeybag(raw)
	if err != nil {
		t.Fatalf("ParseKeybag(iOS 27.3.1 layout) failed: %v", err)
	}
	unlocked, err := UnlockKeybag(context.Background(), bag, []byte("synthetic-ios27-pw"))
	if err != nil {
		t.Fatalf("UnlockKeybag(iOS 27.3.1 layout) failed: %v", err)
	}
	defer unlocked.Zeroize()

	if unlocked.VerifiedClassCount != len(wrap2Classes)+len(wrap3Classes) {
		t.Fatalf("VerifiedClassCount=%d, want %d", unlocked.VerifiedClassCount, len(wrap2Classes)+len(wrap3Classes))
	}
	if len(unlocked.ClassKeys) != len(wrap2Classes) {
		t.Fatalf("len(ClassKeys)=%d, want %d", len(unlocked.ClassKeys), len(wrap2Classes))
	}
	for _, c := range wrap2Classes {
		got, err := unlocked.LookupClassKey(c)
		if err != nil || !bytes.Equal(got[:], wantKeys[c]) {
			t.Fatalf("WRAP=2 class %d mismatch: err=%v", c, err)
		}
	}
	for _, c := range wrap3Classes {
		if _, leaked := unlocked.ClassKeys[c]; leaked {
			t.Fatalf("WRAP=3 class %d leaked into offline ClassKeys", c)
		}
		if _, err := unlocked.LookupClassKey(c); !errors.Is(err, ErrDeviceOnlyClass) {
			t.Fatalf("WRAP=3 class %d lookup err=%v, want ErrDeviceOnlyClass", c, err)
		}
	}
}

func TestParseKeybagRejectsMissingWrapAndUnlockFastFailsWithoutPasscodeClasses(t *testing.T) {
	salt := bytes.Repeat([]byte{0x19}, 20)
	dpsl := bytes.Repeat([]byte{0x29}, 20)

	// Truncated second class missing WRAP must be rejected as ErrInvalidKeybag (not treated as WRAP=0).
	rawMissingWrap, _ := buildSyntheticKeybag(t, 1, "pw", salt, dpsl, 2, 2, nil, []testClassSpec{
		{class: 1, wrap: WrapPasscode, ktyp: KeyTypeAES},
		{class: 2, omitWrap: true, omitKTYP: true, omitWPKY: true},
	})
	if _, err := ParseKeybag(rawMissingWrap); !errors.Is(err, ErrInvalidKeybag) {
		t.Fatalf("class missing WRAP err=%v, want ErrInvalidKeybag", err)
	}

	// UnlockKeybag with only WRAP=1/WRAP=0 classes and DPIC=20,000,000 must fail BEFORE PBKDF2.
	bag := &Keybag{
		Version:             5,
		Type:                KeybagTypeBackup,
		Salt:                salt,
		Iterations:          100_000,
		HasDoubleProtection: true,
		DPIC:                MaxDPIC,
		DPSL:                dpsl,
		Classes: []KeybagClass{
			{Class: 4, Wrap: WrapDevice, HasWrap: true},
			{Class: 6, Wrap: WrapNone, HasWrap: true},
		},
	}
	start := time.Now()
	if _, err := UnlockKeybag(context.Background(), bag, []byte("pw")); !errors.Is(err, ErrNoPasscodeWrappedClasses) {
		t.Fatalf("err=%v, want ErrNoPasscodeWrappedClasses", err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("UnlockKeybag ran expensive PBKDF2 despite no passcode-wrapped classes: elapsed=%v", elapsed)
	}
}
