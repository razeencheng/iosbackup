//go:build !unix

package backupstore

func probeDirWritable(string) error {
	return nil
}
