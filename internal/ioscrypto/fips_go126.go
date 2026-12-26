//go:build go1.26

package ioscrypto

import "crypto/fips140"

func fips140OnlyEnforced() bool {
	return fips140.Enforced()
}
