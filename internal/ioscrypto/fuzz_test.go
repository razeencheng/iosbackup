package ioscrypto

import (
	"bytes"
	"testing"
)

func FuzzParseStrictKeybag(f *testing.F) {
	salt := bytes.Repeat([]byte{0x11}, 20)
	dpsl := bytes.Repeat([]byte{0x22}, 20)
	raw, _ := buildSyntheticKeybag(f, 1, "pw", salt, dpsl, 2, 2, nil, []testClassSpec{
		{class: 1, wrap: WrapPasscode, ktyp: KeyTypeAES},
		{class: 19, wrap: WrapBoth, ktyp: KeyTypeAES},
	})
	f.Add(raw)
	f.Add([]byte("VERS\x00\x00\x00\x04\x00\x00\x00\x05"))
	f.Add([]byte("UUID\x00\x00\x00\xff"))

	f.Fuzz(func(t *testing.T, data []byte) {
		bag, err := ParseStrictKeybag(data)
		if err == nil {
			_ = bag.Identity()
		}
	})
}

func FuzzParseKeybag(f *testing.F) {
	salt := bytes.Repeat([]byte{0x11}, 20)
	dpsl := bytes.Repeat([]byte{0x22}, 20)
	raw, _ := buildSyntheticKeybag(f, 0x40000001, "pw", salt, dpsl, 2, 2, [][2]any{{"FUTR", []byte{1}}}, []testClassSpec{
		{class: 1, wrap: WrapPasscode, omitKTYP: true},
		{class: 4, wrap: WrapDevice, omitWPKY: true},
		{class: 11, wrap: WrapPasscode, ktyp: KeyTypeCurve25519, pbky: bytes.Repeat([]byte{0xaa}, 32)},
	})
	f.Add(raw)
	f.Add([]byte("TYPE\x00\x00\x00\x04\x40\x00\x00\x01"))
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		bag, err := ParseKeybag(data)
		if err == nil && bag.Type != KeybagTypeBackup {
			t.Fatalf("accepted non-backup keybag type: %d", bag.Type)
		}
	})
}

func FuzzUnwrapKey32(f *testing.F) {
	kek := bytes.Repeat([]byte{0x01}, 32)
	wrapped := testRFC3394Wrap(f, kek, bytes.Repeat([]byte{0x02}, 32))
	f.Add(kek, wrapped)
	f.Add(make([]byte, 32), make([]byte, 40))

	f.Fuzz(func(t *testing.T, k, w []byte) {
		out, err := UnwrapKey32(k, w)
		if err != nil && out != ([32]byte{}) {
			t.Fatal("UnwrapKey32 returned non-zero key on error")
		}
	})
}

func FuzzCBCReaderAt(f *testing.F) {
	var key [32]byte
	key[0] = 0x55
	f.Add(key[:], encryptPKCS7CBC(f, key, []byte("fuzz plaintext sample")), int64(3), 10)
	f.Add(key[:], encryptPKCS7CBC(f, key, nil), int64(0), 16)
	f.Add(key[:], make([]byte, 32), int64(-1), 8)

	f.Fuzz(func(t *testing.T, keyBytes, ct []byte, off int64, readLen int) {
		if len(keyBytes) < 32 {
			return
		}
		var k [32]byte
		copy(k[:], keyBytes[:32])
		cbc, err := NewCBCReaderAt(bytes.NewReader(ct), int64(len(ct)), k)
		if err != nil {
			return
		}
		if readLen < 0 {
			readLen = 0
		}
		if readLen > 4096 {
			readLen = 4096
		}
		buf := make([]byte, readLen)
		n, err := cbc.ReadAt(buf, off)
		if n < 0 || n > readLen {
			t.Fatalf("invalid ReadAt count n=%d readLen=%d", n, readLen)
		}
		if n < readLen && err == nil {
			t.Fatalf("short ReadAt returned nil error: n=%d readLen=%d", n, readLen)
		}
	})
}
