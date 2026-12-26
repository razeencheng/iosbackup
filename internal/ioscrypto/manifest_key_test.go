package ioscrypto

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"testing"
)

// TestUnwrapKey32RFC3394Section46 verifies UnwrapKey32 against the independent
// RFC 3394 §4.6 256-bit KEK / 256-bit Key Data vector.
func TestUnwrapKey32RFC3394Section46(t *testing.T) {
	kek, err := hex.DecodeString("000102030405060708090A0B0C0D0E0F101112131415161718191A1B1C1D1E1F")
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := hex.DecodeString("28C9F404C4B810F4CBCCB35CFB87F8263F5786E2D80ED326CBC7F0E71A99F43BFB988B9B7A02DD21")
	if err != nil {
		t.Fatal(err)
	}
	wantPlain, err := hex.DecodeString("00112233445566778899AABBCCDDEEFF000102030405060708090A0B0C0D0E0F")
	if err != nil {
		t.Fatal(err)
	}

	got, err := UnwrapKey32(kek, wrapped)
	if err != nil {
		t.Fatalf("UnwrapKey32 failed on RFC 3394 §4.6 vector: %v", err)
	}
	if !bytes.Equal(got[:], wantPlain) {
		t.Fatalf("unwrapped key mismatch:\n got=%x\nwant=%x", got, wantPlain)
	}

	// Tampering any byte must fail AIV check and return a zero [32]byte.
	for _, idx := range []int{0, 7, 8, 20, 39} {
		tampered := bytes.Clone(wrapped)
		tampered[idx] ^= 0x01
		zero, err := UnwrapKey32(kek, tampered)
		if !errors.Is(err, ErrKeyUnwrapFailed) {
			t.Fatalf("tampered[%d]: err=%v, want ErrKeyUnwrapFailed", idx, err)
		}
		if zero != ([32]byte{}) {
			t.Fatalf("tampered[%d]: non-zero key returned on unwrap failure", idx)
		}
	}

	// Invalid KEK or wrapped lengths must fail with ErrInvalidWrappedKey and zero output.
	for _, tc := range []struct {
		name string
		k, w []byte
	}{
		{"short-kek", kek[:16], wrapped},
		{"long-kek", append(bytes.Clone(kek), 0), wrapped},
		{"short-wrapped", kek, wrapped[:32]},
		{"long-wrapped", kek, append(bytes.Clone(wrapped), 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			zero, err := UnwrapKey32(tc.k, tc.w)
			if !errors.Is(err, ErrInvalidWrappedKey) || zero != ([32]byte{}) {
				t.Fatalf("got=(%x,%v), want (zero, ErrInvalidWrappedKey)", zero, err)
			}
		})
	}
}

func TestUnwrapManifestKeyAndFileKey(t *testing.T) {
	salt := bytes.Repeat([]byte{0x12}, 20)
	dpsl := bytes.Repeat([]byte{0x34}, 20)
	class3Key := bytes.Repeat([]byte{0x30}, 32)
	class4Key := bytes.Repeat([]byte{0x40}, 32)

	rawBag, _ := buildSyntheticKeybag(t, 1, "pw", salt, dpsl, 2, 2, nil, []testClassSpec{
		{class: 3, wrap: WrapPasscode, ktyp: KeyTypeAES, plainKey: class3Key},
		{class: 4, wrap: WrapPasscode, ktyp: KeyTypeAES, plainKey: class4Key},
		{class: 6, wrap: WrapDevice, omitWPKY: true},
		{class: 11, wrap: WrapPasscode, ktyp: KeyTypeCurve25519, pbky: bytes.Repeat([]byte{0xbb}, 32)},
		{class: 19, wrap: WrapBoth, ktyp: KeyTypeAES},
	})
	bag, err := ParseKeybag(rawBag)
	if err != nil {
		t.Fatal(err)
	}
	unlocked, err := UnlockKeybag(context.Background(), bag, []byte("pw"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlocked.Zeroize()

	makeKey44 := func(class uint32, kek, plain []byte) []byte {
		out := make([]byte, 44)
		binary.LittleEndian.PutUint32(out[:4], class)
		copy(out[4:], testRFC3394Wrap(t, kek, plain))
		return out
	}

	manifestPlain := bytes.Repeat([]byte{0xAA}, 32)
	rawManifestKey := makeKey44(4, class4Key, manifestPlain)

	gotManifest, gotClass, err := UnwrapManifestKey(unlocked, rawManifestKey)
	if err != nil || gotClass != 4 || !bytes.Equal(gotManifest[:], manifestPlain) {
		t.Fatalf("UnwrapManifestKey=(%x,%d,%v), want (%x,4,nil)", gotManifest, gotClass, err, manifestPlain)
	}

	// Strict 44-byte ManifestKey length enforcement.
	for _, bad := range [][]byte{nil, rawManifestKey[:43], append(bytes.Clone(rawManifestKey), 0)} {
		zero, _, err := UnwrapManifestKey(unlocked, bad)
		if !errors.Is(err, ErrInvalidWrappedKey) || zero != ([32]byte{}) {
			t.Fatalf("ManifestKey len=%d err=%v, want ErrInvalidWrappedKey", len(bad), err)
		}
	}

	// Class 0 prefix rejected.
	zeroClassKey := makeKey44(0, class4Key, manifestPlain)
	if zero, _, err := UnwrapManifestKey(unlocked, zeroClassKey); !errors.Is(err, ErrInvalidWrappedKey) || zero != ([32]byte{}) {
		t.Fatalf("ManifestKey class 0 err=%v, want ErrInvalidWrappedKey", err)
	}

	// File key unwrap with matching expectedClass.
	filePlain := bytes.Repeat([]byte{0x55}, 32)
	rawFileKey := makeKey44(3, class3Key, filePlain)
	gotFile, err := UnwrapFileKey(unlocked, 3, rawFileKey)
	if err != nil || !bytes.Equal(gotFile[:], filePlain) {
		t.Fatalf("UnwrapFileKey=(%x,%v), want (%x,nil)", gotFile, err, filePlain)
	}

	// File key unwrap MUST reject mismatched expectedClass and expectedClass == 0.
	if zero, err := UnwrapFileKey(unlocked, 4, rawFileKey); !errors.Is(err, ErrProtectionClassMismatch) || zero != ([32]byte{}) {
		t.Fatalf("mismatched class err=%v, want ErrProtectionClassMismatch", err)
	}
	if zero, err := UnwrapFileKey(unlocked, 0, rawFileKey); !errors.Is(err, ErrProtectionClassMismatch) || zero != ([32]byte{}) {
		t.Fatalf("zero expectedClass err=%v, want ErrProtectionClassMismatch", err)
	}

	// Device-only (6, 19), Curve25519 (11), and absent (99) classes produce specific errors.
	dummyWrapped := make([]byte, 44)
	for _, tc := range []struct {
		class uint32
		want  error
	}{
		{6, ErrDeviceOnlyClass},
		{19, ErrDeviceOnlyClass},
		{11, ErrUnsupportedKeyType},
		{99, ErrClassKeyNotFound},
	} {
		binary.LittleEndian.PutUint32(dummyWrapped[:4], tc.class)
		if zero, _, err := UnwrapManifestKey(unlocked, dummyWrapped); !errors.Is(err, tc.want) || zero != ([32]byte{}) {
			t.Fatalf("ManifestKey class %d: err=%v, want %v", tc.class, err, tc.want)
		}
		if zero, err := UnwrapFileKey(unlocked, tc.class, dummyWrapped); !errors.Is(err, tc.want) || zero != ([32]byte{}) {
			t.Fatalf("FileKey class %d: err=%v, want %v", tc.class, err, tc.want)
		}
	}
}
