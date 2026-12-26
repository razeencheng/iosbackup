package webhooksig

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
)

const (
	SecretPrefix     = "whsec_"
	VersionPrefix    = "v1,"
	HeaderWebhookID  = "webhook-id"
	HeaderWebhookTS  = "webhook-timestamp"
	HeaderWebhookSig = "webhook-signature"
	MinSecretBytes   = 24
	MaxSecretBytes   = 64
)

var (
	ErrInvalidSecret    = errors.New("webhooksig: invalid whsec secret")
	ErrInvalidMessageID = errors.New("webhooksig: invalid webhook-id")
	ErrInvalidSignature = errors.New("webhooksig: invalid webhook-signature")
)

// ParseSecret decodes a Standard Webhooks "whsec_<StdB64>" secret.
func ParseSecret(encoded string) ([]byte, error) {
	s := strings.TrimSpace(encoded)
	if !strings.HasPrefix(s, SecretPrefix) {
		return nil, ErrInvalidSecret
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(strings.TrimPrefix(s, SecretPrefix))
	if err != nil || len(raw) < MinSecretBytes || len(raw) > MaxSecretBytes {
		return nil, ErrInvalidSecret
	}
	var nonZero byte
	for _, b := range raw {
		nonZero |= b
	}
	if nonZero == 0 {
		return nil, ErrInvalidSecret
	}
	return raw, nil
}

// NewMessageID returns a unique Standard Webhooks message id ("msg_<32-hex>").
func NewMessageID() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return "msg_" + hex.EncodeToString(buf[:]), nil
}

// Sign computes the Standard Webhooks v1.0.0 signature header across one or more secrets.
func Sign(id string, timestamp int64, rawBody []byte, secrets ...[]byte) (string, error) {
	if !validMessageID(id) {
		return "", ErrInvalidMessageID
	}
	if len(secrets) == 0 {
		return "", ErrInvalidSecret
	}
	ts := strconv.FormatInt(timestamp, 10)
	parts := make([]string, 0, len(secrets))
	for _, secret := range secrets {
		if len(secret) < MinSecretBytes {
			return "", ErrInvalidSecret
		}
		mac := hmac.New(sha256.New, secret)
		mac.Write([]byte(id))
		mac.Write([]byte("."))
		mac.Write([]byte(ts))
		mac.Write([]byte("."))
		mac.Write(rawBody)
		parts = append(parts, VersionPrefix+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	}
	return strings.Join(parts, " "), nil
}

// Verify checks whether any v1 signature in sigHeader matches any provided secret.
func Verify(id string, timestamp int64, rawBody []byte, sigHeader string, secrets ...[]byte) error {
	if !validMessageID(id) {
		return ErrInvalidMessageID
	}
	if len(secrets) == 0 {
		return ErrInvalidSecret
	}
	ts := strconv.FormatInt(timestamp, 10)
	expected := make([][]byte, 0, len(secrets))
	for _, secret := range secrets {
		if len(secret) < MinSecretBytes {
			continue
		}
		mac := hmac.New(sha256.New, secret)
		mac.Write([]byte(id))
		mac.Write([]byte("."))
		mac.Write([]byte(ts))
		mac.Write([]byte("."))
		mac.Write(rawBody)
		expected = append(expected, mac.Sum(nil))
	}
	if len(expected) == 0 {
		return ErrInvalidSecret
	}
	for _, tok := range strings.Fields(sigHeader) {
		if !strings.HasPrefix(tok, VersionPrefix) {
			continue
		}
		got, err := base64.StdEncoding.Strict().DecodeString(strings.TrimPrefix(tok, VersionPrefix))
		if err != nil || len(got) != sha256.Size {
			continue
		}
		for _, want := range expected {
			if subtle.ConstantTimeCompare(got, want) == 1 {
				return nil
			}
		}
	}
	return ErrInvalidSignature
}

func validMessageID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c <= 0x20 || c >= 0x7f || c == '.' {
			return false
		}
	}
	return true
}
