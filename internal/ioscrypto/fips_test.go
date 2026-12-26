//go:build !purego && !asan && !boringcrypto

package ioscrypto

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"os"
	"os/exec"
	"testing"
)

func TestFIPSOnlyReturnsErrorsInsteadOfPanicking(t *testing.T) {
	if os.Getenv("IOSBK_TEST_FIPS_SUBPROCESS") == "1" {
		salt := bytes.Repeat([]byte{0x11}, 20)
		if _, err := PBKDF2Key(context.Background(), sha1.New, bytes.Repeat([]byte{'a'}, 16), salt, 2, 32); err == nil {
			t.Fatal("expected error for SHA-1 PBKDF2 under GODEBUG=fips140=only")
		}
		if _, err := PBKDF2Key(context.Background(), sha256.New, []byte("short"), salt, 2, 32); err == nil {
			t.Fatal("expected error for <14-byte password PBKDF2 under GODEBUG=fips140=only")
		}
		if _, err := PBKDF2Key(context.Background(), sha256.New, bytes.Repeat([]byte{'a'}, 16), []byte("short"), 2, 32); err == nil {
			t.Fatal("expected error for <16-byte salt PBKDF2 under GODEBUG=fips140=only")
		}
		if _, err := PBKDF2Key(context.Background(), sha256.New, bytes.Repeat([]byte{'a'}, 16), salt, 2, 32); err != nil {
			t.Fatalf("FIPS-approved SHA-256 PBKDF2 failed: %v", err)
		}

		// VerifyCBCStream with SHA-1 hashing enabled MUST fail upfront before writing plaintext,
		// rather than panicking inside sha1.Sum.
		var key [32]byte
		key[0] = 0x42
		ct := encryptPKCS7CBC(t, key, []byte("hello"))
		for _, opts := range []StreamVerifyOptions{
			{HashCiphertextSHA1: true},
			{HashPlaintextSHA1: true},
		} {
			var sink bytes.Buffer
			opts.PlaintextSink = &sink
			if _, err := VerifyCBCStream(context.Background(), bytes.NewReader(ct), int64(len(ct)), key, opts); err == nil {
				t.Fatalf("VerifyCBCStream with SHA-1 succeeded under fips140=only: %+v", opts)
			}
			if sink.Len() != 0 {
				t.Fatalf("VerifyCBCStream wrote %d bytes to PlaintextSink before rejecting SHA-1 in FIPS-only mode", sink.Len())
			}
		}
		// Without SHA-1 hashing, AES-256-CBC stream verification works cleanly under fips140=only.
		if res, err := VerifyCBCStream(context.Background(), bytes.NewReader(ct), int64(len(ct)), key, StreamVerifyOptions{}); err != nil || res.PlaintextBytes != 5 {
			t.Fatalf("VerifyCBCStream without SHA-1 failed under fips140=only: res=%+v err=%v", res, err)
		}
		return
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestFIPSOnlyReturnsErrorsInsteadOfPanicking$")
	cmd.Env = append(os.Environ(), "IOSBK_TEST_FIPS_SUBPROCESS=1", "GODEBUG=fips140=only")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("FIPS-only subprocess test failed: %v\n%s", err, out)
	}
}
