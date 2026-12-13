//go:build !windows

package config

import "os"

func restrictTempFile(f *os.File) error {
	return f.Chmod(0o600)
}

func restrictFilePath(path string) error {
	return os.Chmod(path, 0o600)
}
