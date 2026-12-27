package e2e_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

// cacheLocked reports whether a helper holds the lock of the cache at dir.
func cacheLocked(t *testing.T, dir string) bool {
	t.Helper()
	f, err := os.OpenFile(dir+".lock", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	const exclusive, failImmediately = 2, 1
	var start syscall.Overlapped
	ok, _, _ := syscall.NewLazyDLL("kernel32.dll").NewProc("LockFileEx").
		Call(f.Fd(), exclusive|failImmediately, 0, 1, 0, uintptr(unsafe.Pointer(&start)))
	return ok == 0
}

// TestGitBashURLs: Git Bash rewrites arguments that look like Unix paths, but
// the URLs of the README reach the helper in a form it understands.
func TestGitBashURLs(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	// Git is installed in <root>/<arch>/libexec/git-core.
	bash := filepath.Join(strings.TrimSpace(w.git(w.root, "--exec-path")), "..", "..", "..", "bin", "bash.exe")
	if _, err := os.Stat(bash); errors.Is(err, fs.ErrNotExist) {
		t.Skip("this Git comes without Git Bash")
	}
	a := w.machine("a")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	for _, url := range []string{"syncfolder::~/a/folder", "syncfolder::" + filepath.ToSlash(a.folder)} {
		out, err := w.run(w.root, bash, "-c", "git ls-remote '"+url+"'")
		if err != nil {
			t.Errorf("%s: %v", url, err)
		} else if got := parseRefs(out)["refs/heads/main"]; got != x {
			t.Errorf("%s: main = %q, want %s", url, got, x)
		}
	}
}
