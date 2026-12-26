//go:build !unix

package connector

import (
	"os"
	"path/filepath"
)

func prepareBridgeSocketPath(socketPath string) error {
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o700); err != nil {
		return err
	}
	_ = os.Remove(socketPath)
	return nil
}

func secureBridgeSocketFile(socketPath string) error {
	return os.Chmod(socketPath, 0o600)
}
