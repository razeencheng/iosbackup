package autoauth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

const (
	ShareSize      = 32
	SaltSize       = 32
	NonceSize      = 12
	GCMTagSize     = 16
	DEKSize        = 32
	PlaintextSize  = 64
	MinPasscodeLen = 4
	MaxPasscodeLen = 63
)

var (
	ErrInvalidDeviceHash = errors.New("autoauth: invalid device_id_hash")
	ErrInvalidKeyID      = errors.New("autoauth: invalid key_id")
	ErrInvalidMode       = errors.New("autoauth: invalid passcode_mode")
	ErrInvalidPasscode   = errors.New("autoauth: invalid passcode")
	ErrInvalidShare      = errors.New("autoauth: invalid 32-byte share")
	ErrDecryptFailed     = errors.New("autoauth: passcode decryption failed")

	deviceHashRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	keyIDRE      = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
)

// DeviceIDHash computes the canonical RFC-17 device_id_hash ("sha256:<64-hex>").
func DeviceIDHash(udid string) string {
	sum := sha256.Sum256([]byte(udid))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func ValidateDeviceIDHash(hash string) error {
	if !deviceHashRE.MatchString(hash) {
		return ErrInvalidDeviceHash
	}
	return nil
}

func ValidateKeyID(keyID string) error {
	if !keyIDRE.MatchString(keyID) {
		return ErrInvalidKeyID
	}
	return nil
}

func ValidatePasscodeMode(mode string) error {
	switch mode {
	case PasscodeModeNumeric4, PasscodeModeNumeric6, PasscodeModeNumericCustom, PasscodeModeAlphanumeric:
		return nil
	default:
		return ErrInvalidMode
	}
}

func ValidatePasscode(passcode, mode string) error {
	if err := ValidatePasscodeMode(mode); err != nil {
		return err
	}
	n := len(passcode)
	if n < MinPasscodeLen || n > MaxPasscodeLen {
		return ErrInvalidPasscode
	}
	switch mode {
	case PasscodeModeNumeric4:
		if n != 4 {
			return ErrInvalidPasscode
		}
	case PasscodeModeNumeric6:
		if n != 6 {
			return ErrInvalidPasscode
		}
	}
	for i := 0; i < n; i++ {
		c := passcode[i]
		if mode == PasscodeModeAlphanumeric {
			if c < 0x20 || c > 0x7e {
				return ErrInvalidPasscode
			}
		} else if c < '0' || c > '9' {
			return ErrInvalidPasscode
		}
	}
	return nil
}

// ParseShareB decodes a strict Standard Base64 32-byte key share.
func ParseShareB(b64 string) ([]byte, error) {
	raw, err := base64.StdEncoding.Strict().DecodeString(strings.TrimSpace(b64))
	if err != nil || len(raw) != ShareSize {
		return nil, ErrInvalidShare
	}
	var nonZero byte
	for _, b := range raw {
		nonZero |= b
	}
	if nonZero == 0 {
		return nil, ErrInvalidShare
	}
	return raw, nil
}

func FormatAuthShareHeader(shareB []byte) (string, error) {
	if len(shareB) != ShareSize {
		return "", ErrInvalidShare
	}
	return AuthSharePrefix + base64.StdEncoding.EncodeToString(shareB), nil
}

func BuildHKDFInfo(deviceIDHash, keyID string) string {
	return "iosbackup-autoauth-v1:dek:" + deviceIDHash + ":" + keyID
}

func BuildAAD(deviceIDHash, passcodeMode, keyID string) []byte {
	return []byte("iosbackup-autoauth-v1|aad|" + deviceIDHash + "|" + passcodeMode + "|" + keyID)
}

// DeriveDEK derives the 32-byte AES-256-GCM key via HKDF-SHA256(Share_A || Share_B, salt, info).
func DeriveDEK(shareA, shareB, salt []byte, deviceIDHash, keyID string) ([]byte, error) {
	if len(shareA) != ShareSize || len(shareB) != ShareSize || len(salt) != SaltSize {
		return nil, ErrInvalidShare
	}
	if err := ValidateDeviceIDHash(deviceIDHash); err != nil {
		return nil, err
	}
	if err := ValidateKeyID(keyID); err != nil {
		return nil, err
	}
	ikm := make([]byte, ShareSize*2)
	copy(ikm[:ShareSize], shareA)
	copy(ikm[ShareSize:], shareB)
	defer clear(ikm)
	return hkdf.Key(sha256.New, ikm, salt, BuildHKDFInfo(deviceIDHash, keyID), DEKSize)
}

// SealPasscode64 encrypts passcode into the RFC-17 fixed 64-byte padded block.
func SealPasscode64(dek, nonce []byte, passcode, deviceIDHash, passcodeMode, keyID string) (ciphertext, tag []byte, err error) {
	if len(dek) != DEKSize || len(nonce) != NonceSize {
		return nil, nil, ErrInvalidShare
	}
	if err := ValidateDeviceIDHash(deviceIDHash); err != nil {
		return nil, nil, err
	}
	if err := ValidateKeyID(keyID); err != nil {
		return nil, nil, err
	}
	if err := ValidatePasscode(passcode, passcodeMode); err != nil {
		return nil, nil, err
	}
	var pt [PlaintextSize]byte
	pt[0] = byte(len(passcode))
	copy(pt[1:], passcode)
	defer clear(pt[:])

	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, err
	}
	sealed := gcm.Seal(nil, nonce, pt[:], BuildAAD(deviceIDHash, passcodeMode, keyID))
	return append([]byte(nil), sealed[:PlaintextSize]...), append([]byte(nil), sealed[PlaintextSize:]...), nil
}

// OpenPasscode64 decrypts and validates the RFC-17 fixed 64-byte padded block.
func OpenPasscode64(dek, nonce, ciphertext, tag []byte, deviceIDHash, passcodeMode, keyID string) (string, error) {
	if len(dek) != DEKSize || len(nonce) != NonceSize || len(ciphertext) != PlaintextSize || len(tag) != GCMTagSize {
		return "", ErrDecryptFailed
	}
	block, err := aes.NewCipher(dek)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	sealed := make([]byte, PlaintextSize+GCMTagSize)
	copy(sealed[:PlaintextSize], ciphertext)
	copy(sealed[PlaintextSize:], tag)
	pt, err := gcm.Open(nil, nonce, sealed, BuildAAD(deviceIDHash, passcodeMode, keyID))
	if err != nil || len(pt) != PlaintextSize {
		return "", fmt.Errorf("%w", ErrDecryptFailed)
	}
	defer clear(pt)

	n := int(pt[0])
	if n < MinPasscodeLen || n > MaxPasscodeLen {
		return "", ErrDecryptFailed
	}
	var padOr byte
	for i := n + 1; i < PlaintextSize; i++ {
		padOr |= pt[i]
	}
	if padOr != 0 {
		return "", ErrDecryptFailed
	}
	passcode := string(pt[1 : 1+n])
	if err := ValidatePasscode(passcode, passcodeMode); err != nil {
		return "", ErrDecryptFailed
	}
	return passcode, nil
}
