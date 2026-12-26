//go:build !go1.26

package ioscrypto

import (
	"crypto/fips140"
	"crypto/pbkdf2"
	"crypto/sha1"
	"sync"
)

var (
	fipsOnlyProbeOnce sync.Once
	fipsOnlyDetected  bool
)

// fips140OnlyEnforced probes Go 1.25's runtime-determined fips140only state via
// crypto/pbkdf2.Key(sha1.New, ...) so both //go:debug fips140=only and GODEBUG
// last-value-wins precedence match the Go standard library exactly.
func fips140OnlyEnforced() bool {
	if !fips140.Enabled() {
		return false
	}
	fipsOnlyProbeOnce.Do(func() {
		var salt [16]byte
		_, err := pbkdf2.Key(sha1.New, "fips-only-probe", salt[:], 1, 16)
		fipsOnlyDetected = err != nil
	})
	return fipsOnlyDetected
}
