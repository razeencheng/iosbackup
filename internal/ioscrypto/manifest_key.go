package ioscrypto

import (
	"crypto/aes"
	"crypto/subtle"
	"encoding/binary"
	"fmt"
)

var rfc3394DefaultAIV = [8]byte{0xa6, 0xa6, 0xa6, 0xa6, 0xa6, 0xa6, 0xa6, 0xa6}

// UnwrapKey32 unwraps a 40-byte RFC 3394 wrapped key using a 32-byte AES-256 key-encryption
// key (KEK), returning the exact 32-byte unwrapped key. On AIV mismatch or invalid length,
// a zero [32]byte and an error are returned.
//
// Reference: RFC 3394 §2.2.2 / §2.2.3.1 (n = 4 64-bit blocks).
func UnwrapKey32(kek []byte, wrapped []byte) ([32]byte, error) {
	var zero [32]byte
	if len(kek) != 32 || len(wrapped) != 40 {
		return zero, ErrInvalidWrappedKey
	}
	blockCipher, err := aes.NewCipher(kek)
	if err != nil {
		return zero, ErrInvalidWrappedKey
	}

	var r [40]byte
	defer clear(r[:])
	copy(r[:], wrapped)

	var block [16]byte
	defer clear(block[:])

	for j := 5; j >= 0; j-- {
		for i := 4; i >= 1; i-- {
			binary.BigEndian.PutUint64(block[:8], binary.BigEndian.Uint64(r[:8])^uint64(4*j+i))
			copy(block[8:], r[i*8:(i+1)*8])
			blockCipher.Decrypt(block[:], block[:])
			copy(r[:8], block[:8])
			copy(r[i*8:(i+1)*8], block[8:])
		}
	}

	if subtle.ConstantTimeCompare(r[:8], rfc3394DefaultAIV[:]) != 1 {
		return zero, ErrKeyUnwrapFailed
	}

	var out [32]byte
	copy(out[:], r[8:40])
	return out, nil
}

// UnwrapManifestKey unwraps a 44-byte ManifestKey from Manifest.plist
// (4-byte little-endian uint32 protection class + 40-byte RFC 3394 wrapped AES-256 key).
// On error, a zero key is always returned.
func UnwrapManifestKey(unlocked *UnlockedKeybag, rawManifestKey []byte) ([32]byte, uint32, error) {
	var zero [32]byte
	if unlocked == nil {
		return zero, 0, ErrInvalidKeybag
	}
	if len(rawManifestKey) != 44 {
		return zero, 0, fmt.Errorf("%w: ManifestKey length %d != 44", ErrInvalidWrappedKey, len(rawManifestKey))
	}
	class := binary.LittleEndian.Uint32(rawManifestKey[:4])
	if class == 0 {
		return zero, 0, fmt.Errorf("%w: ManifestKey class is 0", ErrInvalidWrappedKey)
	}
	classKey, err := unlocked.LookupClassKey(class)
	defer clear(classKey[:])
	if err != nil {
		return zero, class, err
	}
	key, err := UnwrapKey32(classKey[:], rawManifestKey[4:44])
	if err != nil {
		return zero, class, err
	}
	return key, class, nil
}

// UnwrapFileKey unwraps a 44-byte per-file EncryptionKey from MBFile metadata
// (4-byte little-endian uint32 protection class + 40-byte RFC 3394 wrapped AES-256 key)
// and cross-checks its 4-byte class prefix against expectedClass.
// Both expectedClass == 0 and any mismatch with the prefix return an error and a zero key.
func UnwrapFileKey(unlocked *UnlockedKeybag, expectedClass uint32, rawEncryptionKey []byte) ([32]byte, error) {
	var zero [32]byte
	if unlocked == nil {
		return zero, ErrInvalidKeybag
	}
	if expectedClass == 0 {
		return zero, fmt.Errorf("%w: expected protection class must be non-zero", ErrProtectionClassMismatch)
	}
	if len(rawEncryptionKey) != 44 {
		return zero, fmt.Errorf("%w: EncryptionKey length %d != 44", ErrInvalidWrappedKey, len(rawEncryptionKey))
	}
	prefixClass := binary.LittleEndian.Uint32(rawEncryptionKey[:4])
	if prefixClass != expectedClass {
		return zero, fmt.Errorf("%w: key prefix class %d != expected class %d", ErrProtectionClassMismatch, prefixClass, expectedClass)
	}
	classKey, err := unlocked.LookupClassKey(prefixClass)
	defer clear(classKey[:])
	if err != nil {
		return zero, err
	}
	key, err := UnwrapKey32(classKey[:], rawEncryptionKey[4:44])
	if err != nil {
		return zero, err
	}
	return key, nil
}
