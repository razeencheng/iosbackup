package ioscrypto

import (
	"bytes"
	"context"
	"crypto/pbkdf2"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"
)

// TestPBKDF2KeyRFC6070 verifies PBKDF2-HMAC-SHA1 against all RFC 6070 §2 test vectors
// (skipping only the 16,777,216-iteration vector in short mode? No, we run 1..4096 and
// cover high iterations + SHA-256 via differential tests against crypto/pbkdf2).
func TestPBKDF2KeyRFC6070(t *testing.T) {
	vectors := []struct {
		name     string
		password []byte
		salt     []byte
		iter     int
		dkLen    int
		wantHex  string
	}{
		{
			name:     "RFC6070-1",
			password: []byte("password"),
			salt:     []byte("salt"),
			iter:     1,
			dkLen:    20,
			wantHex:  "0c60c80f961f0e71f3a9b524af6012062fe037a6",
		},
		{
			name:     "RFC6070-2",
			password: []byte("password"),
			salt:     []byte("salt"),
			iter:     2,
			dkLen:    20,
			wantHex:  "ea6c014dc72d6f8ccd1ed92ace1d41f0d8de8957",
		},
		{
			name:     "RFC6070-3",
			password: []byte("password"),
			salt:     []byte("salt"),
			iter:     4096,
			dkLen:    20,
			wantHex:  "4b007901b765489abead49d926f721d065a429c1",
		},
		{
			name:     "RFC6070-5-multiblock",
			password: []byte("passwordPASSWORDpassword"),
			salt:     []byte("saltSALTsaltSALTsaltSALTsaltSALTsalt"),
			iter:     4096,
			dkLen:    25,
			wantHex:  "3d2eec4fe41c849b80c8d83662c0e44a8b291a964cf2f07038",
		},
		{
			name:     "RFC6070-6-null-bytes",
			password: []byte("pass\x00word"),
			salt:     []byte("sa\x00lt"),
			iter:     4096,
			dkLen:    16,
			wantHex:  "56fa6aa75548099dcc37d7f03425e0c3",
		},
	}

	for _, tc := range vectors {
		t.Run(tc.name, func(t *testing.T) {
			got, err := PBKDF2Key(context.Background(), sha1.New, tc.password, tc.salt, tc.iter, tc.dkLen)
			if err != nil {
				t.Fatalf("PBKDF2Key failed: %v", err)
			}
			want, err := hex.DecodeString(tc.wantHex)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("got %x, want %x", got, want)
			}
		})
	}
}

// TestPBKDF2KeyDifferentialStdlib verifies byte-for-byte parity with Go stdlib crypto/pbkdf2
// across SHA-1 and SHA-256, single-block and multi-block outputs (including 32B SHA-1 = 2 blocks),
// binary non-UTF-8 passwords (such as stage-1 output), and iteration boundaries around 16,384.
func TestPBKDF2KeyDifferentialStdlib(t *testing.T) {
	cases := []struct {
		name     string
		h        func() hash.Hash
		password []byte
		salt     []byte
		iter     int
		dkLen    int
	}{
		{"sha1-1-block", sha1.New, []byte("pw"), []byte("0123456789abcdef"), 1, 20},
		{"sha1-2-blocks-32B", sha1.New, []byte{0x00, 0xff, 0x80, 0xfe, 0x10}, bytes.Repeat([]byte{0x5a}, 20), 1000, 32},
		{"sha1-boundary-16384", sha1.New, []byte("boundary"), bytes.Repeat([]byte{0xaa}, 20), 16384, 32},
		{"sha1-boundary-16385", sha1.New, []byte("boundary"), bytes.Repeat([]byte{0xab}, 20), 16385, 32},
		{"sha256-32B", sha256.New, []byte("stage1-pass"), bytes.Repeat([]byte{0x12}, 20), 2048, 32},
		{"sha256-64B-2-blocks", sha256.New, []byte("stage1-pass"), bytes.Repeat([]byte{0x34}, 20), 1024, 64},
		{"sha256-boundary-16385", sha256.New, []byte("stage1-boundary"), bytes.Repeat([]byte{0x56}, 20), 16385, 32},
		{"sha256-empty-password-bytes", sha256.New, []byte{}, bytes.Repeat([]byte{0x78}, 20), 10, 32},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := PBKDF2Key(context.Background(), tc.h, tc.password, tc.salt, tc.iter, tc.dkLen)
			if err != nil {
				t.Fatalf("PBKDF2Key failed: %v", err)
			}
			want, err := pbkdf2.Key(tc.h, string(tc.password), tc.salt, tc.iter, tc.dkLen)
			if err != nil {
				t.Fatalf("stdlib pbkdf2.Key failed: %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("mismatch vs stdlib:\n got=%x\nwant=%x", got, want)
			}
		})
	}
}

type cancellingHash struct {
	hash.Hash
	calls   *atomic.Int64
	trigger int64
	cancel  context.CancelFunc
}

func (c *cancellingHash) Sum(b []byte) []byte {
	if c.calls.Add(1) == c.trigger {
		c.cancel()
	}
	return c.Hash.Sum(b)
}

// TestPBKDF2KeyMidFlightCancellation verifies that PBKDF2Key stops at the next 16,384-iteration
// boundary when ctx is cancelled mid-derivation, without completing the remaining iterations.
func TestPBKDF2KeyMidFlightCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var sumCalls atomic.Int64
	// Each HMAC iteration executes 2 hash.Sum calls (inner + outer). Trigger cancellation
	// during iteration ~10,000 so it must abort right at the 16,384 checkpoint.
	const totalIter = 100_000
	const triggerCalls = 20_000
	wrappedHash := func() hash.Hash {
		return &cancellingHash{
			Hash:    sha256.New(),
			calls:   &sumCalls,
			trigger: triggerCalls,
			cancel:  cancel,
		}
	}

	got, err := PBKDF2Key(ctx, wrappedHash, []byte("pw"), bytes.Repeat([]byte{1}, 20), totalIter, 32)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v, want context.Canceled", err)
	}
	if got != nil {
		t.Fatalf("expected nil key on cancel, got %d bytes", len(got))
	}
	// At checkpoint n=16,384, at most ~33,000 Sum calls should have happened (far below 200,000).
	if calls := sumCalls.Load(); calls > 40_000 {
		t.Fatalf("cancellation did not stop at 16,384 checkpoint: sumCalls=%d", calls)
	}
}

// TestDerivePasscodeKeyMidFlightCancelBothStages deterministically cancels DerivePasscodeKey
// mid-flight during Stage 1 (SHA-256 DPIC) and separately during Stage 2 (SHA-1 ITER).
func TestDerivePasscodeKeyMidFlightCancelBothStages(t *testing.T) {
	salt := bytes.Repeat([]byte{0x11}, 20)
	dpsl := bytes.Repeat([]byte{0x22}, 20)

	t.Run("cancel-during-stage1-sha256", func(t *testing.T) {
		origSHA256 := pbkdf2SHA256New
		origSHA1 := pbkdf2SHA1New
		t.Cleanup(func() {
			pbkdf2SHA256New = origSHA256
			pbkdf2SHA1New = origSHA1
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var stage1Calls, stage2Calls atomic.Int64
		pbkdf2SHA256New = func() hash.Hash {
			return &cancellingHash{
				Hash:    sha256.New(),
				calls:   &stage1Calls,
				trigger: 10_000, // mid-flight inside DPIC=100,000
				cancel:  cancel,
			}
		}
		pbkdf2SHA1New = func() hash.Hash {
			stage2Calls.Add(1)
			return sha1.New()
		}

		bag := &Keybag{
			Salt:                salt,
			Iterations:          50_000,
			HasDoubleProtection: true,
			DPIC:                100_000,
			DPSL:                dpsl,
		}
		key, err := DerivePasscodeKey(ctx, bag, []byte("pw"))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("stage1 cancel err=%v, want context.Canceled", err)
		}
		if key != ([32]byte{}) {
			t.Fatal("non-zero key returned on stage1 cancellation")
		}
		if stage2Calls.Load() != 0 {
			t.Fatalf("stage2 ran despite stage1 cancellation: stage2Calls=%d", stage2Calls.Load())
		}
		if stage1Calls.Load() > 40_000 {
			t.Fatalf("stage1 did not abort promptly at checkpoint: calls=%d", stage1Calls.Load())
		}
	})

	t.Run("cancel-during-stage2-sha1", func(t *testing.T) {
		origSHA256 := pbkdf2SHA256New
		origSHA1 := pbkdf2SHA1New
		t.Cleanup(func() {
			pbkdf2SHA256New = origSHA256
			pbkdf2SHA1New = origSHA1
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var stage2Calls atomic.Int64
		pbkdf2SHA256New = sha256.New
		pbkdf2SHA1New = func() hash.Hash {
			return &cancellingHash{
				Hash:    sha1.New(),
				calls:   &stage2Calls,
				trigger: 10_000, // mid-flight inside ITER=100,000 (block 1)
				cancel:  cancel,
			}
		}

		bag := &Keybag{
			Salt:                salt,
			Iterations:          100_000,
			HasDoubleProtection: true,
			DPIC:                2,
			DPSL:                dpsl,
		}
		key, err := DerivePasscodeKey(ctx, bag, []byte("pw"))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("stage2 cancel err=%v, want context.Canceled", err)
		}
		if key != ([32]byte{}) {
			t.Fatal("non-zero key returned on stage2 cancellation")
		}
		if stage2Calls.Load() > 40_000 {
			t.Fatalf("stage2 did not abort promptly at checkpoint: calls=%d", stage2Calls.Load())
		}
	})

	t.Run("real-wallclock-cancel-latency", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		bag := &Keybag{
			Salt:                salt,
			Iterations:          10_000,
			HasDoubleProtection: true,
			DPIC:                10_000_000,
			DPSL:                dpsl,
		}
		start := time.Now()
		_, err := DerivePasscodeKey(ctx, bag, []byte("pw"))
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err=%v, want context.DeadlineExceeded", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("real cancellation took too long: %v", elapsed)
		}
	})
}

func TestDerivePasscodeKeyRejectsInvalidParams(t *testing.T) {
	salt := bytes.Repeat([]byte{0x11}, 20)
	dpsl := bytes.Repeat([]byte{0x22}, 20)

	cases := []struct {
		name string
		bag  *Keybag
		pw   []byte
		want error
	}{
		{"nil-bag", nil, []byte("pw"), ErrInvalidKeybag},
		{"empty-pw", &Keybag{Salt: salt, Iterations: 2}, nil, ErrEmptyPassword},
		{"zero-iter", &Keybag{Salt: salt, Iterations: 0}, []byte("pw"), ErrInvalidKeybag},
		{"iter-too-high", &Keybag{Salt: salt, Iterations: MaxIterations + 1}, []byte("pw"), ErrIterationLimitExceeded},
		{"dpic-too-high", &Keybag{Salt: salt, Iterations: 2, HasDoubleProtection: true, DPIC: MaxDPIC + 1, DPSL: dpsl}, []byte("pw"), ErrIterationLimitExceeded},
		{"half-pair-dpic-only", &Keybag{Salt: salt, Iterations: 2, DPIC: 2}, []byte("pw"), ErrInvalidKeybag},
		{"half-pair-dpsl-only", &Keybag{Salt: salt, Iterations: 2, DPSL: dpsl}, []byte("pw"), ErrInvalidKeybag},
		{"explicit-zero-dpic-with-flag", &Keybag{Salt: salt, Iterations: 2, HasDoubleProtection: true, DPIC: 0, DPSL: dpsl}, []byte("pw"), ErrInvalidKeybag},
		{"short-salt", &Keybag{Salt: []byte("short"), Iterations: 2}, []byte("pw"), ErrInvalidKeybag},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DerivePasscodeKey(context.Background(), tc.bag, tc.pw)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err=%v, want %v", err, tc.want)
			}
			if got != ([32]byte{}) {
				t.Fatal("non-zero key returned on error")
			}
		})
	}
}

func TestPBKDF2KeyFIPSOnlyReturnsErrorInsteadOfPanicking(t *testing.T) {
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
		return
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestPBKDF2KeyFIPSOnlyReturnsErrorInsteadOfPanicking$")
	cmd.Env = append(os.Environ(), "IOSBK_TEST_FIPS_SUBPROCESS=1", "GODEBUG=fips140=only")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("FIPS-only subprocess test failed: %v\n%s", err, out)
	}
}
