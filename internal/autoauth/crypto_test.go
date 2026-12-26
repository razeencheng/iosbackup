package autoauth

import (
	"encoding/base64"
	"encoding/hex"
	"testing"
)

func TestRFC17CryptoVector1Exact(t *testing.T) {
	devHash := DeviceIDHash("demo-iphone-rfc17-vector-01")
	wantHash := "sha256:c4f95092cdbff9b7535d3842db929eb711cf6d0f79643acca42dd91c56c75c72"
	if devHash != wantHash {
		t.Fatalf("DeviceIDHash = %q, want %q", devHash, wantHash)
	}

	shareA, _ := hex.DecodeString("000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f")
	shareB, _ := hex.DecodeString("202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f")
	salt, _ := hex.DecodeString("a0a1a2a3a4a5a6a7a8a9aaabacadaeafb0b1b2b3b4b5b6b7b8b9babbbcbdbebf")
	nonce, _ := hex.DecodeString("c0c1c2c3c4c5c6c7c8c9cacb")

	dek, err := DeriveDEK(shareA, shareB, salt, devHash, "k1")
	if err != nil {
		t.Fatal(err)
	}
	wantDEK := "dc0b3dec40d4114b302ff973ef1f5eb57400682a58ff418a0b865f8dfc6ea217"
	if got := hex.EncodeToString(dek); got != wantDEK {
		t.Fatalf("DEK = %s, want %s", got, wantDEK)
	}

	ct, tag, err := SealPasscode64(dek, nonce, "246810", devHash, PasscodeModeNumeric6, "k1")
	if err != nil {
		t.Fatal(err)
	}
	wantCT := "5BMCnPMzjprucU/oNlSa87GwEOm4ZQ9OMmTumI59Y67pd96+cA8PM5d33/JZSKkjEpWGkjzBzJPRveOt+ywlbQ=="
	wantTag := "+6HVOUuhmqcMixbMUZu5SQ=="
	if got := base64.StdEncoding.EncodeToString(ct); got != wantCT {
		t.Fatalf("ciphertext = %s, want %s", got, wantCT)
	}
	if got := base64.StdEncoding.EncodeToString(tag); got != wantTag {
		t.Fatalf("tag = %s, want %s", got, wantTag)
	}

	gotPass, err := OpenPasscode64(dek, nonce, ct, tag, devHash, PasscodeModeNumeric6, "k1")
	if err != nil || gotPass != "246810" {
		t.Fatalf("OpenPasscode64 = (%q, %v), want (246810, nil)", gotPass, err)
	}

	// Wrong AAD (key_id mismatch) must fail decryption.
	if _, err := OpenPasscode64(dek, nonce, ct, tag, devHash, PasscodeModeNumeric6, "k2"); err == nil {
		t.Fatal("expected decryption failure for mismatched key_id AAD")
	}

	// 4-char, 6-char, and 16-char passcodes all produce identical 64-byte ciphertext.
	for _, tc := range []struct{ pass, mode string }{
		{"1234", PasscodeModeNumeric4},
		{"246810", PasscodeModeNumeric6},
		{"P@ssw0rd-16chars", PasscodeModeAlphanumeric},
	} {
		c, tg, err := SealPasscode64(dek, nonce, tc.pass, devHash, tc.mode, "k1")
		if err != nil || len(c) != PlaintextSize || len(tg) != GCMTagSize {
			t.Fatalf("mode %s seal failed: len(ct)=%d len(tag)=%d err=%v", tc.mode, len(c), len(tg), err)
		}
		opened, err := OpenPasscode64(dek, nonce, c, tg, devHash, tc.mode, "k1")
		if err != nil || opened != tc.pass {
			t.Fatalf("mode %s roundtrip = (%q, %v)", tc.mode, opened, err)
		}
	}
}
