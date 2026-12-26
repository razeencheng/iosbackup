//go:build !go1.26

package ioscrypto

import (
	"crypto/fips140"
	"os"
	"strings"
)

func fips140OnlyEnforced() bool {
	if !fips140.Enabled() {
		return false
	}
	for _, item := range strings.Split(os.Getenv("GODEBUG"), ",") {
		if strings.TrimSpace(item) == "fips140=only" {
			return true
		}
	}
	return false
}
