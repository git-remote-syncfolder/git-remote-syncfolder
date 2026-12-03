//go:build unix

package helper

import (
	"os"
	"syscall"
)

// lock creates dir and takes an exclusive flock on it, which the OS releases
// when the returned file is closed or the process dies.
func lock(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return nil, err
	}
	f, err := os.Open(dir)
	if err == nil {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	}
	if err != nil && f != nil {
		f.Close()
		return nil, err
	}
	return f, err
}
