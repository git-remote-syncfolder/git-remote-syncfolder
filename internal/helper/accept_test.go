package helper

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/eventlog"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/folder"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
)

// TestAcceptReplacedLogsTogether: two logs replace each other's entries, and
// only the newest value's objects are left. A cache must accept both, whatever
// order it reads the logs in.
func TestAcceptReplacedLogsTogether(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f, err := folder.Create(filepath.Join(root, "folder"), "sha1")
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(root, "src")
	g := git.Bare(src)
	if _, err := g.Run("init", "-q", "--bare", "--object-format=sha1", src); err != nil {
		t.Fatal(err)
	}
	tree, err := g.Run("mktree")
	if err != nil {
		t.Fatal(err)
	}
	commit := func(msg string, parent string) string {
		t.Helper()
		args := []string{"commit-tree", tree}
		if parent != "" {
			args = append(args, "-p", parent)
		}
		c, err := g.With("GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=T",
			"GIT_COMMITTER_EMAIL=t@e", "GIT_COMMITTER_DATE=1000000000 +0000").Pipe(msg+"\n", args...)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	a0 := commit("a0", "")
	b0 := commit("b0", "")
	a1 := commit("a1", "")
	// Only the live value's objects reach the store.
	if err := f.WritePack(g, filepath.Join(root, "stage"), a1); err != nil {
		t.Fatal(err)
	}

	idA, idB := strings.Repeat("1", 32), strings.Repeat("2", 32)
	if err := f.InitCheckout(idA); err != nil {
		t.Fatal(err)
	}
	if err := f.InitCheckout(idB); err != nil {
		t.Fatal(err)
	}
	change := func(ref, value string, replaces ...string) eventlog.Change {
		return eventlog.Change{Ref: testRef(t, ref), Value: testValue(t, value), Replaces: replaces}
	}
	event := func(id, parent, value string, replaces ...string) string {
		t.Helper()
		g := f.Repo(id).With("GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=T",
			"GIT_COMMITTER_EMAIL=t@e", "GIT_COMMITTER_DATE=1000000000 +0000")
		tree, err := g.Run("mktree")
		if err != nil {
			t.Fatal(err)
		}
		args := []string{"commit-tree", tree}
		if parent != "" {
			args = append(args, "-p", parent)
		}
		msg := eventlog.Format([]eventlog.Change{change("refs/heads/main", value, replaces...)})
		c, err := g.Pipe(msg, args...)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	ea0 := event(idA, "", a0)
	eb0 := event(idB, "", b0, ea0)
	ea1 := event(idA, ea0, a1, eb0, ea0)
	for id, tip := range map[string]string{idA: ea1, idB: eb0} {
		if _, err := f.Repo(id).Run("update-ref", "refs/syncfolder/log", tip); err != nil {
			t.Fatal(err)
		}
	}

	// A sorts before B, so the old rule tried A first, failed on a0, and never
	// retried it once B's log replaced a0.
	c, err := openCache(filepath.Join(root, "cache"), f, strings.Repeat("3", 32), "sha1")
	if err != nil {
		t.Fatal(err)
	}
	defer c.lock.Close()
	c.stderr = &strings.Builder{}
	st, err := c.refresh()
	if err != nil {
		t.Fatal(err)
	}
	if len(st.events) != 3 {
		t.Fatalf("accepted %d events, want both logs", len(st.events))
	}
	if got := st.view.Values()[testRef(t, "refs/heads/main")].String(); got != a1 {
		t.Fatalf("main = %s, want %s", got, a1)
	}
}

// TestAcceptCompleteLogs: of several changed logs, the ones that miss objects
// keep their earlier state, and only those.
func TestAcceptCompleteLogs(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a, b, c := newCheckout(t, filepath.Join(root, "a"), f), newCheckout(t, filepath.Join(root, "b"), f), newCheckout(t, filepath.Join(root, "c"), f)
	x := a.commit("x")
	a.mustPush(branch("main"))
	b.commit("b")
	b.mustPush(pushSpec{"refs/heads/main", "refs/heads/b"})
	c.list()

	packs := func() []string {
		files, err := filepath.Glob(dataFolder(t, f).Path("objects", "pack", "*"))
		if err != nil {
			t.Fatal(err)
		}
		return files
	}
	before := packs()
	y := a.commit("y")
	a.mustPush(branch("main"))
	held := slices.DeleteFunc(packs(), func(file string) bool { return slices.Contains(before, file) })
	z := b.commit("z")
	b.mustPush(pushSpec{"refs/heads/main", "refs/heads/b"})
	for _, file := range held {
		if err := os.Rename(file, filepath.Join(root, filepath.Base(file))); err != nil {
			t.Fatal(err)
		}
	}

	var buf strings.Builder
	c.stderr = &buf
	expectRefs(t, c.list(), map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": x, "refs/heads/b": z})
	if n := strings.Count(buf.String(), "objects not (yet) complete"); n != 1 || !strings.Contains(buf.String(), eventlog.ShortID(a.id())) {
		t.Fatalf("warnings %q", buf.String())
	}
	for _, file := range held {
		if err := os.Rename(filepath.Join(root, filepath.Base(file)), file); err != nil {
			t.Fatal(err)
		}
	}
	expectRefs(t, c.list(), map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": y, "refs/heads/b": z})
}

// TestRefreshFailureKeepsState: a failed refresh keeps the last state instead of
// leaving the helper without one.
func TestRefreshFailureKeepsState(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	rootFolder := filepath.Join(root, "folder")
	if _, err := folder.Create(rootFolder, "sha1"); err != nil {
		t.Fatal(err)
	}
	a := newCheckout(t, filepath.Join(root, "a"), rootFolder)
	a.commit("x")
	h := a.session()
	defer h.close()
	if err := h.refresh(); err != nil {
		t.Fatal(err)
	}
	before := h.st
	if before == nil {
		t.Fatal("first refresh left no state")
	}
	h.c.f = folder.Folder("invalid\x00")
	if err := h.refresh(); err == nil {
		t.Fatal("refresh with an unreadable folder succeeded")
	}
	if h.st != before {
		t.Fatal("failed refresh replaced the state")
	}
}
