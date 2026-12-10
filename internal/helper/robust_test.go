package helper

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/folder"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
)

// TestRobustMissingObjectsKeepView: a cache whose folder has not delivered the
// shared objects yet keeps its last view instead of reporting the cached values
// as non-commits, which would delete the cache's refs.
func TestRobustMissingObjectsKeepView(t *testing.T) {
	root := isolate(t)
	f := folder.Folder(filepath.Join(root, "folder"))
	a, b := newCheckout(t, filepath.Join(root, "a"), string(f)), newCheckout(t, filepath.Join(root, "b"), string(f))
	x := a.commit("x")
	a.mustPush(branch("main"))
	want := map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": x}
	expectRefs(t, b.list(), want)
	y := a.commit("y")
	a.mustPush(branch("main"))
	want["refs/heads/main"] = y
	expectRefs(t, b.list(), want)

	// The folder's objects are gone, as when the sync tool has not delivered
	// them yet.
	aside := filepath.Join(root, "objects-aside")
	if err := os.Rename(f.Path("objects"), aside); err != nil {
		t.Fatal(err)
	}
	defer os.Rename(aside, f.Path("objects"))
	old := stderr
	var buf strings.Builder
	stderr = &buf
	defer func() { stderr = old }()
	expectRefs(t, b.list(), want)
	if !strings.Contains(buf.String(), "objects are missing") {
		t.Fatalf("missing warning: %q", buf.String())
	}
}

// TestRobustStaleTmpRefCleanedUp: a tmp ref left by a killed fetch is gone
// after the next refresh.
func TestRobustStaleTmpRefCleanedUp(t *testing.T) {
	root := isolate(t)
	f := folder.Folder(filepath.Join(root, "folder"))
	a := newCheckout(t, filepath.Join(root, "a"), string(f))
	a.commit("x")
	a.mustPush(branch("main"))
	a.list()

	cache := git.Bare(filepath.Join(a.dir, ".git", "syncfolder", a.id()))
	tip, err := cache.Run("rev-parse", logsPrefix+a.id())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cache.Run("update-ref", "refs/syncfolder/tmp/"+strings.Repeat("f", 32), tip); err != nil {
		t.Fatal(err)
	}
	a.list()
	if out, err := cache.Run("for-each-ref", "--format=%(refname)", "refs/syncfolder/tmp/"); err != nil || out != "" {
		t.Fatalf("stale tmp refs after refresh: %q, %v", out, err)
	}
}

// TestRobustFailedSplitPushKeepsID: a copied checkout picks a new ID for the
// re-push, but stores it only once the push is recorded, so a failed push keeps
// the old ID and the retry detects the split again.
func TestRobustFailedSplitPushKeepsID(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission checks do not apply to root")
	}
	root := isolate(t)
	f1, f2 := folder.Folder(filepath.Join(root, "f1")), folder.Folder(filepath.Join(root, "f2"))
	a := newCheckout(t, filepath.Join(root, "a"), string(f1))
	a.commit("x")
	a.mustPush(branch("main"))
	id := a.id()

	copyTree(t, a.dir, filepath.Join(root, "a2"))
	copyTree(t, string(f1), string(f2))
	a2 := checkout{t, filepath.Join(root, "a2"), string(f2)}
	gitIn(t, a2.dir, "remote", "set-url", "origin", "syncfolder::"+string(f2))
	y := a.commit("y")
	a.mustPush(branch("main"))
	a2.commit("z")
	a2.mustPush(branch("main"))

	// The sync tool lets a's copy of the shared checkout repo win: a2 lost its
	// push and must re-push it under a new ID.
	os.RemoveAll(f2.Path(id + ".git"))
	copyTree(t, f1.Path(id+".git"), f2.Path(id+".git"))
	copyTree(t, f1.Path("objects"), f2.Path("objects"))
	expectRefs(t, a2.list(), map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": y})

	// The store cannot take the new pack, so the re-push fails before it is
	// recorded.
	a2.commit("w")
	pack := f2.Path("objects", "pack")
	if err := os.Chmod(pack, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(pack, 0o755)
	if err := a2.push(branch("main")); err == nil {
		t.Fatal("push into a read-only store succeeded")
	}
	if got := a2.id(); got != id {
		t.Fatalf("failed push changed the checkout ID to %s", got)
	}

	if err := os.Chmod(pack, 0o755); err != nil {
		t.Fatal(err)
	}
	a2.mustPush(branch("main"))
	if got := a2.id(); got == id || !folder.ValidID(got) {
		t.Fatalf("retried push did not take a new checkout ID: %s", got)
	}
}
