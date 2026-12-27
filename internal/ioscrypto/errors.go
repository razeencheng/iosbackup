package ioscrypto

import "errors"

var (
	// ErrInvalidKeybag reports a structurally malformed or inconsistent keybag TLV stream.
	ErrInvalidKeybag = errors.New("ioscrypto: invalid keybag")

	// ErrKeybagTooLarge reports a keybag exceeding its bounded byte or class limit.
	ErrKeybagTooLarge = errors.New("ioscrypto: keybag exceeds size limit")

	// ErrUnsupportedKeybag reports a syntactically valid keybag whose version, type, or
	// class set cannot be verified or used in the requested mode.
	ErrUnsupportedKeybag = errors.New("ioscrypto: unsupported keybag")

	// ErrEmptyPassword reports an empty backup password.
	ErrEmptyPassword = errors.New("ioscrypto: empty password")

	// ErrIncorrectPassword reports that RFC 3394 key unwrapping failed AIV verification.
	ErrIncorrectPassword = errors.New("ioscrypto: incorrect password")

	// ErrIterationLimitExceeded reports PBKDF2 iteration counts above the safety bound.
	ErrIterationLimitExceeded = errors.New("ioscrypto: key derivation iteration count exceeds limit")

	// ErrNoPasscodeWrappedClasses reports a keybag containing no passcode-wrapped classes
	// against which a password can be verified.
	ErrNoPasscodeWrappedClasses = errors.New("ioscrypto: keybag has no passcode-wrapped classes")

	// ErrInvalidWrappedKey reports a wrapped key or key-encryption key with an invalid length.
	ErrInvalidWrappedKey = errors.New("ioscrypto: invalid wrapped key length")

	// ErrKeyUnwrapFailed reports an RFC 3394 AIV mismatch during key unwrapping.
	ErrKeyUnwrapFailed = errors.New("ioscrypto: key unwrap integrity check failed")

	// ErrDeviceOnlyClass reports a protection class bound to device hardware keys (WRAP=1 or WRAP=3)
	// that cannot be unwrapped offline.
	ErrDeviceOnlyClass = errors.New("ioscrypto: protection class is device-only")

	// ErrUnsupportedKeyType reports a protection class using an asymmetric or unknown key type
	// (e.g. KTYP=1 Curve25519) rather than an AES symmetric class key.
	ErrUnsupportedKeyType = errors.New("ioscrypto: protection class uses unsupported key type")

	// ErrUnsupportedClass reports a protection class using an unsupported wrapping scheme
	// (e.g. WRAP=0 or unknown wrap bits).
	ErrUnsupportedClass = errors.New("ioscrypto: protection class uses unsupported wrapping")

	// ErrClassKeyNotFound reports that the requested protection class is absent from the keybag.
	ErrClassKeyNotFound = errors.New("ioscrypto: protection class key not found")

	// ErrProtectionClassMismatch reports that the 4-byte little-endian class prefix in an
	// encrypted file key disagrees with the expected MBFile protection class.
	ErrProtectionClassMismatch = errors.New("ioscrypto: file key protection class mismatch")

	// ErrNilReader reports a nil io.Reader or io.ReaderAt argument.
	ErrNilReader = errors.New("ioscrypto: nil reader")

	// ErrInvalidCiphertextSize reports a negative or non-block-aligned AES-CBC ciphertext length.
	ErrInvalidCiphertextSize = errors.New("ioscrypto: invalid ciphertext size")

	// ErrInvalidPadding reports an invalid PKCS#7 padding block on AES-CBC decryption.
	// Note that valid PKCS#7 padding proves only syntactic decryptability, not ciphertext authenticity.
	ErrInvalidPadding = errors.New("ioscrypto: invalid PKCS#7 padding")

	// ErrNegativeOffset reports a negative ReadAt offset.
	ErrNegativeOffset = errors.New("ioscrypto: negative offset")

	// ErrMissingEncryptionKey reports a non-empty regular file in an encrypted backup source
	// that lacks an EncryptionKey; plaintext fallback is strictly forbidden.
	ErrMissingEncryptionKey = errors.New("ioscrypto: encrypted backup file missing encryption key")

	// ErrTruncatedCiphertext reports a ciphertext stream shorter than its declared or expected size.
	ErrTruncatedCiphertext = errors.New("ioscrypto: truncated ciphertext")
)
