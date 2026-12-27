//go:build unix

package e2e_test

import (
	"os"
	"syscall"
	"testing"
)

// cacheLocked reports whether a helper holds the lock of the cache at dir.
func cacheLocked(t *testing.T, dir string) bool {
	t.Helper()
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil
}
