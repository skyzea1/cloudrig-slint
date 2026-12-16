//go:build !windows

package config

import (
	"os"
	"testing"
)

func makeLoosePermissions(t *testing.T, path string) {
	t.Helper()
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("chmod loose %s: %v", path, err)
	}
}

func assertOwnerOnlyPermissions(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected %s mode 0600, got %04o", path, perm)
	}
}

func createPredictableTmpTarget(t *testing.T, envPath, decoyPath string) string {
	t.Helper()
	tmpLink := envPath + ".tmp"
	if err := os.Symlink(decoyPath, tmpLink); err != nil {
		t.Fatalf("create symlink %s: %v", tmpLink, err)
	}
	return decoyPath
}
