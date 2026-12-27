package folder

import (
	"errors"
	"os"
	"syscall"
	"time"
)

// rename is os.Rename, also onto a read-only file, as Git's packs are.
func rename(src, dst string) error {
	return whileOpen(func() error {
		_ = os.Chmod(dst, 0o666)
		return os.Rename(src, dst)
	})
}

// remove is os.Remove.
func remove(path string) error {
	return whileOpen(func() error { return os.Remove(path) })
}

// whileOpen repeats op for about two seconds while it fails because another
// process, such as the sync tool or a virus scanner, has the file open.
func whileOpen(op func() error) error {
	const sharingViolation = syscall.Errno(32)
	for wait := time.Millisecond; ; wait *= 2 {
		err := op()
		if !errors.Is(err, sharingViolation) && !errors.Is(err, syscall.ERROR_ACCESS_DENIED) || wait > 2*time.Second {
			return err
		}
		time.Sleep(wait)
	}
}
