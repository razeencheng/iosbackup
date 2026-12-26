package ioscrypto

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"math"
	"strings"
)

const (
	// MaxIterations caps the stage-2 (HMAC-SHA-1) PBKDF2 iteration count to bound CPU work.
	MaxIterations uint32 = 100_000

	// MaxDPIC caps the stage-1 (HMAC-SHA-256) PBKDF2 iteration count (iOS 10.2+ uses 10,000,000).
	MaxDPIC uint32 = 20_000_000

	// pbkdf2CancelCheckInterval controls how often PBKDF2Key checks ctx.Err().
	// 16,384 iterations keeps cancellation latency below ~100ms even on low-power NAS CPUs
	// without adding measurable overhead (single power-of-two bitmask check).
	pbkdf2CancelCheckInterval = 1 << 14 // 16,384
)

// Test-only factory seams so unit tests can deterministically trigger cancellation mid-stage
// without relying on wall-clock timing. Production code always uses sha256.New / sha1.New.
var (
	pbkdf2SHA256New = sha256.New
	pbkdf2SHA1New   = sha1.New
)

// PBKDF2Key derives a key of length keyLen bytes from password and salt using HMAC with hash h
// over iter iterations (RFC 8018 §5.2).
//
// Unlike crypto/pbkdf2.Key, password is kept strictly as []byte to avoid creating immutable
// Go string copies on the heap, and ctx.Err() is polled every 16,384 iterations so long
// derivations (such as iOS 10.2+ DPIC=10,000,000) cancel promptly.
//
// Memory-clearing note: intermediate scratch buffers (U, T) and failed output buffers are
// zeroed via clear(), but Go's standard library crypto/hmac retains internal key pad state
// until GC collects the hash.Hash instance; this function does not claim physical memory
// erasure of runtime-managed HMAC structures.
func PBKDF2Key(ctx context.Context, h func() hash.Hash, password, salt []byte, iter, keyLen int) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if h == nil {
		return nil, errors.New("ioscrypto: nil hash constructor")
	}
	if iter < 1 {
		return nil, errors.New("ioscrypto: PBKDF2 iteration count must be positive")
	}
	if keyLen < 1 {
		return nil, errors.New("ioscrypto: PBKDF2 key length must be positive")
	}

	if fips140OnlyEnforced() {
		if keyLen < 112/8 {
			return nil, errors.New("ioscrypto: PBKDF2 key length shorter than 112 bits is not allowed in FIPS 140-only mode")
		}
		if len(salt) < 128/8 {
			return nil, errors.New("ioscrypto: PBKDF2 salt shorter than 128 bits is not allowed in FIPS 140-only mode")
		}
	}

	prf, err := newHMACSafe(h, password)
	if err != nil {
		return nil, err
	}
	hashLen := prf.Size()
	if hashLen <= 0 {
		return nil, errors.New("ioscrypto: invalid hash output size")
	}
	numBlocks := (int64(keyLen) + int64(hashLen) - 1) / int64(hashLen)
	if numBlocks <= 0 || numBlocks > math.MaxUint32 {
		return nil, errors.New("ioscrypto: PBKDF2 key length exceeds RFC 8018 limit")
	}
	totalLen := numBlocks * int64(hashLen)
	if totalLen > int64(math.MaxInt) {
		return nil, errors.New("ioscrypto: PBKDF2 key length overflows int")
	}

	dk := make([]byte, 0, int(totalLen))
	u := make([]byte, hashLen)
	t := make([]byte, hashLen)
	defer func() {
		clear(u)
		clear(t)
		prf.Reset()
	}()

	var beBlock [4]byte
	for block := int64(1); block <= numBlocks; block++ {
		if err := ctx.Err(); err != nil {
			clear(dk)
			return nil, err
		}
		prf.Reset()
		_, _ = prf.Write(salt)
		binary.BigEndian.PutUint32(beBlock[:], uint32(block))
		_, _ = prf.Write(beBlock[:])
		u = prf.Sum(u[:0])
		copy(t, u)

		for n := 2; n <= iter; n++ {
			if (n & (pbkdf2CancelCheckInterval - 1)) == 0 {
				if err := ctx.Err(); err != nil {
					clear(dk)
					return nil, err
				}
			}
			prf.Reset()
			_, _ = prf.Write(u)
			u = prf.Sum(u[:0])
			for i := range u {
				t[i] ^= u[i]
			}
		}
		dk = append(dk, t...)
	}

	if err := ctx.Err(); err != nil {
		clear(dk)
		return nil, err
	}
	// Clear any trailing bytes beyond keyLen before returning the sliced prefix.
	clear(dk[keyLen:])
	return dk[:keyLen], nil
}

// newHMACSafe constructs an HMAC instance and converts Go's FIPS 140-only mode panics
// (such as SHA-1 or keys shorter than 112 bits under GODEBUG=fips140=only) into an explicit
// error, matching crypto/pbkdf2.Key's error semantics without panicking.
func newHMACSafe(h func() hash.Hash, key []byte) (prf hash.Hash, err error) {
	defer func() {
		if r := recover(); r != nil {
			if msg, ok := r.(string); ok && strings.HasPrefix(msg, "crypto/hmac:") {
				err = fmt.Errorf("ioscrypto: %s", msg)
				return
			}
			panic(r)
		}
	}()
	return hmac.New(h, key), nil
}

// DerivePasscodeKey derives the 32-byte keybag passcode key for bag from password.
//
// Derivation modes:
//   - iOS 10.2+ (double protection: HasDoubleProtection == true, both DPIC and DPSL present):
//     stage 1 runs PBKDF2-HMAC-SHA256(password, DPSL, DPIC, 32), then
//     stage 2 runs PBKDF2-HMAC-SHA1(stage1, SALT, ITER, 32) (requiring 2 SHA-1 blocks).
//   - iOS 10.0–10.1 (single stage: HasDoubleProtection == false, neither DPIC nor DPSL present):
//     runs PBKDF2-HMAC-SHA1(password, SALT, ITER, 32) directly. Note that on iOS 10.0–10.1
//     backups, Manifest.db itself is stored unencrypted without a ManifestKey in Manifest.plist,
//     while individual backup files remain encrypted via class keys.
//
// Half-paired DPIC/DPSL fields and explicit zero iteration counts are strictly rejected.
func DerivePasscodeKey(ctx context.Context, bag *Keybag, password []byte) ([32]byte, error) {
	var zero [32]byte
	if bag == nil {
		return zero, ErrInvalidKeybag
	}
	if len(password) == 0 {
		return zero, ErrEmptyPassword
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if len(bag.Salt) < minSaltBytes || len(bag.Salt) > maxSaltBytes {
		return zero, fmt.Errorf("%w: invalid SALT length %d", ErrInvalidKeybag, len(bag.Salt))
	}
	if bag.Iterations == 0 {
		return zero, fmt.Errorf("%w: ITER must be positive", ErrInvalidKeybag)
	}
	if bag.Iterations > MaxIterations {
		return zero, fmt.Errorf("%w: ITER=%d > %d", ErrIterationLimitExceeded, bag.Iterations, MaxIterations)
	}

	hasDPIC := bag.DPIC != 0
	hasDPSL := len(bag.DPSL) != 0
	if bag.HasDoubleProtection {
		if !hasDPIC || !hasDPSL {
			return zero, fmt.Errorf("%w: incomplete DPIC/DPSL pair", ErrInvalidKeybag)
		}
	} else if hasDPIC != hasDPSL {
		return zero, fmt.Errorf("%w: half-paired DPIC/DPSL", ErrInvalidKeybag)
	}
	useDoubleProtection := bag.HasDoubleProtection || (hasDPIC && hasDPSL)

	stage2Input := password
	var stage1 []byte
	if useDoubleProtection {
		if len(bag.DPSL) < minSaltBytes || len(bag.DPSL) > maxSaltBytes {
			return zero, fmt.Errorf("%w: invalid DPSL length %d", ErrInvalidKeybag, len(bag.DPSL))
		}
		if bag.DPIC > MaxDPIC {
			return zero, fmt.Errorf("%w: DPIC=%d > %d", ErrIterationLimitExceeded, bag.DPIC, MaxDPIC)
		}
		var err error
		stage1, err = PBKDF2Key(ctx, pbkdf2SHA256New, password, bag.DPSL, int(bag.DPIC), 32)
		if err != nil {
			return zero, err
		}
		defer clear(stage1)
		stage2Input = stage1
	}

	stage2, err := PBKDF2Key(ctx, pbkdf2SHA1New, stage2Input, bag.Salt, int(bag.Iterations), 32)
	if err != nil {
		return zero, err
	}
	defer clear(stage2)

	var out [32]byte
	copy(out[:], stage2)
	return out, nil
}
