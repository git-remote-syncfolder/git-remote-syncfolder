package helper

import (
	"os"
	"syscall"
	"unsafe"
)

// lockFileEx is missing in package syscall.
var lockFileEx = syscall.NewLazyDLL("kernel32.dll").NewProc("LockFileEx")

const lockfileExclusiveLock = 2

// lock creates dir and takes an exclusive lock on the file dir.lock beside it,
// as Windows cannot lock a directory. The OS releases it when the returned file
// is closed or the process dies.
func lock(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(dir+".lock", os.O_RDWR|os.O_CREATE, 0o666)
	if err != nil {
		return nil, err
	}
	var start syscall.Overlapped
	if ok, _, err := lockFileEx.Call(f.Fd(), lockfileExclusiveLock, 0, 1, 0, uintptr(unsafe.Pointer(&start))); ok == 0 {
		f.Close()
		return nil, &os.PathError{Op: "lock", Path: f.Name(), Err: err}
	}
	return f, nil
}
