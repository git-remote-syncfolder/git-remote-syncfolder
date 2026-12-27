package folder

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeOnline simulates online-only files: each path in pending reads as
// online-only until materialize downloads it, unless it is in stuck.
type fakeOnline struct {
	pending, stuck map[string]bool
	mu             sync.Mutex // held by materialize, which runs in parallel
	events         []string   // "seen <path>" or "get <path>", in order
}

// install makes the folder package use f until the test ends.
func (f *fakeOnline) install(t *testing.T) {
	saved, savedGet := onlineOnly, materialize
	t.Cleanup(func() { onlineOnly, materialize = saved, savedGet })
	onlineOnly = func(path string, _ fs.FileInfo) bool {
		f.events = append(f.events, "seen "+path)
		return f.pending[path]
	}
	materialize = func(path string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.events = append(f.events, "get "+path)
		if !f.stuck[path] {
			delete(f.pending, path)
		}
	}
}

// onlineRoot makes a folder root with a version folder holding files, each
// with its content; a name ending in / is a directory.
func onlineRoot(t *testing.T, files map[string]string) (root, version string) {
	t.Helper()
	root = t.TempDir()
	version = filepath.Join(root, "v1-sha1")
	for name, content := range files {
		path := filepath.Join(version, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(name, "/") {
			if err := os.MkdirAll(path, 0o777); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(path, []byte(content), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	return root, version
}

// TestResolveDownloadsOnlineOnlyFiles: Resolve announces the online-only files,
// not counting directories, once before downloading them, and lists an
// online-only directory only after announcing it.
func TestResolveDownloadsOnlineOnlyFiles(t *testing.T) {
	root, v := onlineRoot(t, map[string]string{
		"objects/pack/a.pack":   "0123456789",
		"x.git/HEAD":            "ref: ",
		"x.git/refs/heads/main": "c",
		"x.git/config":          "local",
	})
	pack, head, refs, main := filepath.Join(v, "objects/pack/a.pack"), filepath.Join(v, "x.git/HEAD"),
		filepath.Join(v, "x.git/refs"), filepath.Join(v, "x.git/refs/heads/main")
	fake := &fakeOnline{pending: map[string]bool{pack: true, head: true, refs: true, main: true}}
	fake.install(t)

	var calls [][2]int64
	f, err := Resolve(root, func(files int, size int64) {
		calls = append(calls, [2]int64{int64(files), size})
		fake.events = append(fake.events, "waiting")
	})
	if err != nil || string(f) != v {
		t.Fatalf("Resolve = %q, %v", f, err)
	}
	if len(calls) != 1 || calls[0] != [2]int64{2, 15} {
		t.Fatalf("waiting calls = %v, want one with 2 files of 15 bytes", calls)
	}
	isGet := func(e string) bool { return strings.HasPrefix(e, "get ") }
	if slices.IndexFunc(fake.events, isGet) < slices.Index(fake.events, "waiting") {
		t.Fatalf("downloaded before announcing: %v", fake.events)
	}
	if len(fake.pending) != 0 {
		t.Fatalf("still online-only: %v", fake.pending)
	}
	if seen, got := slices.Index(fake.events, "seen "+main), slices.Index(fake.events, "get "+refs); seen < got {
		t.Fatalf("looked into the online-only %s before downloading it: %v", refs, fake.events)
	}
}

// TestResolveDownloadsInParallel: Resolve downloads parallelDownloads files at
// once, not more.
func TestResolveDownloadsInParallel(t *testing.T) {
	files := map[string]string{}
	for i := range 3 * parallelDownloads {
		files[fmt.Sprintf("objects/pack/%d.pack", i)] = "x"
	}
	root, v := onlineRoot(t, files)
	fake := &fakeOnline{pending: map[string]bool{}}
	for name := range files {
		fake.pending[filepath.Join(v, name)] = true
	}
	fake.install(t)
	get := materialize
	var running atomic.Int32
	full := make(chan struct{})
	reached := sync.OnceFunc(func() { close(full) })
	materialize = func(path string) {
		switch n := running.Add(1); {
		case n == parallelDownloads:
			reached()
		case n > parallelDownloads:
			t.Errorf("%d downloads at once", n)
		}
		select {
		case <-full:
		case <-time.After(5 * time.Second):
			t.Errorf("only %d download(s) at once", running.Load())
			reached()
		}
		get(path)
		running.Add(-1)
	}
	if _, err := Resolve(root, nil); err != nil {
		t.Fatal(err)
	}
	if len(fake.pending) != 0 {
		t.Fatalf("still online-only: %v", fake.pending)
	}
}

// TestResolveDownloadsOnlineOnlyParents: an online-only directory on the way to
// the root, or the root itself, is downloaded before Resolve looks inside it,
// with one announcement for the whole run.
func TestResolveDownloadsOnlineOnlyParents(t *testing.T) {
	parent, _ := onlineRoot(t, map[string]string{})
	root := filepath.Join(parent, "project")
	head := filepath.Join(root, "v1-sha1", "x.git", "HEAD")
	if err := os.MkdirAll(filepath.Dir(head), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(head, []byte("ref: "), 0o666); err != nil {
		t.Fatal(err)
	}
	fake := &fakeOnline{pending: map[string]bool{parent: true, root: true, head: true}}
	fake.install(t)
	var calls int
	f, err := Resolve(root, func(int, int64) {
		calls++
		fake.events = append(fake.events, "waiting")
	})
	if err != nil || string(f) != filepath.Join(root, "v1-sha1") {
		t.Fatalf("Resolve = %q, %v", f, err)
	}
	if calls != 1 {
		t.Fatalf("announced %d times: %v", calls, fake.events)
	}
	want := []string{"waiting", "get " + parent, "get " + root}
	if got := slices.DeleteFunc(slices.Clone(fake.events), func(e string) bool { return strings.HasPrefix(e, "seen ") }); len(got) < 3 || !slices.Equal(got[:3], want) {
		t.Fatalf("events = %v, want them to start with %v", fake.events, want)
	}
	if seen := slices.Index(fake.events, "seen "+root); seen < slices.Index(fake.events, "get "+parent) {
		t.Fatalf("looked into %s before downloading it: %v", parent, fake.events)
	}
	if len(fake.pending) != 0 {
		t.Fatalf("still online-only: %v", fake.pending)
	}
}

// TestResolveFailsOnParentItCannotDownload: an online-only directory on the way
// to the root that stays online-only stops Resolve, named by its full path.
func TestResolveFailsOnParentItCannotDownload(t *testing.T) {
	parent, _ := onlineRoot(t, map[string]string{})
	root := filepath.Join(parent, "project")
	if err := os.MkdirAll(filepath.Join(root, "v1-sha1"), 0o777); err != nil {
		t.Fatal(err)
	}
	fake := &fakeOnline{pending: map[string]bool{parent: true}, stuck: map[string]bool{parent: true}}
	fake.install(t)
	_, err := Resolve(root, nil)
	if want := "cannot download 1 online-only folder (listed by the sync tool, but not on this machine) in " + root + ", e.g. " + parent + ";"; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Resolve = %v, want %q", err, want)
	}
	if slices.Contains(fake.events, "seen "+root) {
		t.Fatalf("looked into %s: %v", parent, fake.events)
	}
}

// TestResolveFailsOnDirectoryItCannotDownload: an online-only directory in the
// version folder that stays online-only is not looked into, and stops Resolve.
func TestResolveFailsOnDirectoryItCannotDownload(t *testing.T) {
	root, v := onlineRoot(t, map[string]string{"x.git/refs/heads/main": "c"})
	refs, main := filepath.Join(v, "x.git/refs"), filepath.Join(v, "x.git/refs/heads/main")
	fake := &fakeOnline{pending: map[string]bool{refs: true}, stuck: map[string]bool{refs: true}}
	fake.install(t)
	_, err := Resolve(root, nil)
	if want := "cannot download 1 online-only folder (listed by the sync tool, but not on this machine) in " + root + ", e.g. " + filepath.Join("v1-sha1", "x.git", "refs") + ";"; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Resolve = %v, want %q", err, want)
	}
	if slices.Contains(fake.events, "seen "+main) {
		t.Fatalf("looked into %s: %v", refs, fake.events)
	}
}

// TestResolveFailsOnRootItCannotDownload: a root that stays online-only is
// named by its full path.
func TestResolveFailsOnRootItCannotDownload(t *testing.T) {
	root, _ := onlineRoot(t, map[string]string{"x.git/HEAD": "ref: "})
	fake := &fakeOnline{pending: map[string]bool{root: true}, stuck: map[string]bool{root: true}}
	fake.install(t)
	if _, err := Resolve(root, nil); err == nil || !strings.Contains(err.Error(), "e.g. "+root+";") {
		t.Fatalf("Resolve = %v, want the root named", err)
	}
}

// TestResolveFailsOnFileItCannotCheck: a downloaded file whose state cannot be
// checked afterwards counts as not downloaded.
func TestResolveFailsOnFileItCannotCheck(t *testing.T) {
	root, v := onlineRoot(t, map[string]string{"x.git/HEAD": "ref: "})
	head := filepath.Join(v, "x.git", "HEAD")
	fake := &fakeOnline{pending: map[string]bool{head: true}}
	fake.install(t)
	get := materialize
	materialize = func(path string) {
		get(path)
		// A link to itself: Stat fails, but not with "does not exist".
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("HEAD", path); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Resolve(root, nil); err == nil || !strings.Contains(err.Error(), "cannot download 1 online-only file") {
		t.Fatalf("Resolve = %v, want the file reported", err)
	}
}

// TestResolveDownloadsSymlinkedParent: a symlink on the way to the root, like
// ~/Dropbox to ~/Library/CloudStorage/Dropbox, is checked as the directory it
// points to.
func TestResolveDownloadsSymlinkedParent(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.MkdirAll(filepath.Join(dir, "target", "project", "v1-sha1"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target", link); err != nil {
		t.Fatal(err)
	}
	fake := &fakeOnline{pending: map[string]bool{link: true}}
	fake.install(t)
	if _, err := Resolve(filepath.Join(link, "project"), nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(fake.events, "get "+link) {
		t.Fatalf("did not download %s: %v", link, fake.events)
	}
}

// TestResolveWithoutOnlineOnlyFilesIsSilent: nothing online-only, nothing announced.
func TestResolveWithoutOnlineOnlyFilesIsSilent(t *testing.T) {
	root, _ := onlineRoot(t, map[string]string{"objects/pack/a.pack": "x", "x.git/HEAD": "ref: "})
	fake := &fakeOnline{}
	fake.install(t)
	if _, err := Resolve(root, func(int, int64) { t.Fatal("announced a download") }); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(fake.events, func(e string) bool { return strings.HasPrefix(e, "get ") }) {
		t.Fatalf("downloaded: %v", fake.events)
	}
}

// TestResolveFailsOnFilesItCannotDownload: a file still online-only after its
// download, as when iCloud reports "operation timed out" offline or before the
// other machine uploaded it, is not downloaded again and does not stop the
// others; then Resolve fails and names it, since Git cannot read such a pack.
func TestResolveFailsOnFilesItCannotDownload(t *testing.T) {
	root, v := onlineRoot(t, map[string]string{"x.git/HEAD": "ref: ", "x.git/config": "c", "x.git/refs/heads/main": "c"})
	head, config, main := filepath.Join(v, "x.git/HEAD"), filepath.Join(v, "x.git/config"), filepath.Join(v, "x.git/refs/heads/main")
	fake := &fakeOnline{pending: map[string]bool{head: true, config: true, main: true}, stuck: map[string]bool{head: true, main: true}}
	fake.install(t)
	_, err := Resolve(root, nil)
	for _, want := range []string{"cannot download 2 online-only files (listed by the sync tool, but not on this machine) in " + root,
		"e.g. " + filepath.Join("v1-sha1", "x.git", "HEAD") + ";", "try again later, or make the folder available offline"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("Resolve = %v, want %q", err, want)
		}
	}
	if fake.pending[config] {
		t.Fatalf("%s not downloaded: %v", config, fake.events)
	}
	if n := slices.Index(fake.events, "get "+head); n < 0 || slices.Index(fake.events[n+1:], "get "+head) >= 0 {
		t.Fatalf("downloads of %s: %v", head, fake.events)
	}
}

// TestCreateDoesNotDownload: Create, which a session runs after Resolve, finds
// the version folder again without downloading.
func TestCreateDoesNotDownload(t *testing.T) {
	root, v := onlineRoot(t, map[string]string{"objects/pack/": "", "x.git/HEAD": "ref: "})
	fake := &fakeOnline{pending: map[string]bool{filepath.Join(v, "x.git/HEAD"): true}}
	fake.install(t)
	if f, err := Create(root, "sha1"); err != nil || string(f) != v {
		t.Fatalf("Create = %q, %v", f, err)
	}
	if len(fake.events) != 0 {
		t.Fatalf("Create looked for online-only files: %v", fake.events)
	}
}

// TestLocalFileIsNotOnlineOnly: a plain local file is not online-only, and
// materialize reads it, its directory, and a missing file without failing.
func TestLocalFileIsNotOnlineOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte("x"), 0o666); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if onlineOnly(path, info) {
		t.Fatal("local file reads as online-only")
	}
	materialize(path)
	materialize(filepath.Dir(path))
	materialize(filepath.Join(filepath.Dir(path), "missing"))
}
