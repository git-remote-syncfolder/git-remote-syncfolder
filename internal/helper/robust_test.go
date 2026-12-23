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

// TestRobustMissingObjectsKeepView: a cache whose folder has not delivered the
// shared objects yet keeps its last view and refs. Fetch and push fail early
// with one message per affected ref.
func TestRobustMissingObjectsKeepView(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := folder.Folder(filepath.Join(root, "folder"))
	a, b := newCheckout(t, filepath.Join(root, "a"), string(f)), newCheckout(t, filepath.Join(root, "b"), string(f))
	x := a.commit("x")
	a.mustPush(branch("main"))
	gitIn(t, a.dir, "branch", "feature")
	a.mustPush(branch("feature"))
	gitIn(t, a.dir, "tag", "-a", "v1", "-m", "v1")
	v1 := gitIn(t, a.dir, "rev-parse", "refs/tags/v1")
	a.mustPush(pushSpec{"refs/tags/v1", "refs/tags/v1"})
	want := map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": x, "refs/heads/feature": x, "refs/tags/v1": v1}
	expectRefs(t, b.list(), want)
	y := a.commit("y")
	a.mustPush(branch("main"))
	want["refs/heads/main"] = y
	expectRefs(t, b.list(), want)

	// The folder's objects are gone, as when the sync tool has not delivered
	// them yet.
	aside := filepath.Join(root, "objects-aside")
	if err := os.Rename(dataFolder(t, string(f)).Path("objects"), aside); err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	b.stderr = &buf

	// Both a fetch and a push fail before advertising anything.
	h := b.session()
	defer h.close()
	missing := map[string]string{
		"feature": "feature: the objects of " + x[:7] + " have not synced yet; try again later",
		"main":    "main: the objects of " + y[:7] + " have not synced yet; try again later",
		"v1":      "refs/tags/v1: the objects of " + v1[:7] + " have not synced yet; try again later",
	}
	for _, arg := range []string{"", "for-push"} {
		var out strings.Builder
		err := h.list(arg, &out)
		if out.Len() != 0 {
			t.Fatalf("list %q advertised %q", arg, out.String())
		}
		if err == nil || strings.Count(err.Error(), lostHint) != 1 || !strings.HasSuffix(err.Error(), lostHint) {
			t.Fatalf("list %q: %v, want the hint once, last", arg, err)
		}
		for ref, line := range missing {
			if err == nil || !strings.Contains(err.Error(), line) {
				t.Fatalf("list %q: %v, want %q", arg, err, line)
			}
			if strings.Count(err.Error(), line) != 1 {
				t.Fatalf("list %q names %s twice: %v", arg, ref, err)
			}
		}
	}
	if buf.Len() != 0 {
		t.Fatalf("list warned besides failing: %q", buf.String())
	}

	// --status shows the state and warns the same lines.
	if _, err := readView(filepath.Join(b.dir, ".git", "syncfolder", b.id()), &buf); err != nil {
		t.Fatal(err)
	}
	for _, line := range missing {
		if strings.Count(buf.String(), line) != 1 {
			t.Fatalf("readView warnings %q lack %q once", buf.String(), line)
		}
	}
	if !strings.HasSuffix(buf.String(), lostHint+"\n") || strings.Count(buf.String(), lostHint) != 1 {
		t.Fatalf("readView warnings %q lack the hint once, last", buf.String())
	}

	// The view keeps its refs, even though their objects are absent.
	cache := git.Bare(filepath.Join(b.dir, ".git", "syncfolder", b.id()))
	if out, err := cache.Run("for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/"); err != nil ||
		!strings.Contains(out, "refs/heads/main "+y) || !strings.Contains(out, "refs/heads/feature "+x) {
		t.Fatalf("cache refs shrank: %q, %v", out, err)
	}

	// Once the objects arrive, listing works again.
	h.close()
	if err := os.Rename(aside, dataFolder(t, string(f)).Path("objects")); err != nil {
		t.Fatal(err)
	}
	expectRefs(t, b.list(), want)
}

// TestRobustUnreadableRefsKeepState: Git reads no ref of a repo with a
// half-synced packed-refs. A peer's keeps its accepted log; the own one blocks
// pushes, not fetches. Both recover once the file is whole.
func TestRobustUnreadableRefsKeepState(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a, b := newCheckout(t, filepath.Join(root, "a"), f), newCheckout(t, filepath.Join(root, "b"), f)
	x := a.commit("x")
	a.mustPush(branch("main"))
	b.list()
	y := b.commit("y")
	gitIn(t, b.dir, "branch", "feature")
	b.mustPush(branch("feature"))
	want := map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": x, "refs/heads/feature": y}
	expectRefs(t, b.list(), want)
	z := a.commit("z")
	a.mustPush(branch("main"))

	damage := func(c checkout) string {
		name := dataFolder(t, f).Path(c.id()+".git", "packed-refs")
		if err := os.WriteFile(name, []byte("deadb"), 0o666); err != nil {
			t.Fatal(err)
		}
		return name
	}
	var buf strings.Builder
	b.stderr = &buf
	peer := damage(a)
	expectRefs(t, b.list(), want)
	if !strings.Contains(buf.String(), "keeping the earlier state of checkout "+eventlog.ShortID(a.id())) {
		t.Fatalf("no warning about the unreadable peer: %q", buf.String())
	}
	if err := os.Remove(peer); err != nil {
		t.Fatal(err)
	}
	want["refs/heads/main"] = z
	expectRefs(t, b.list(), want)

	own := damage(b)
	expectRefs(t, b.list(), want)
	gitIn(t, b.dir, "branch", "other")
	if err := b.push(branch("other")); err == nil || !strings.Contains(err.Error(), "cannot read this checkout's log") {
		t.Fatalf("push with an unreadable own log: %v", err)
	}
	if err := os.Remove(own); err != nil {
		t.Fatal(err)
	}
	expectRefs(t, b.list(), want)
	b.mustPush(branch("other"))
	want["refs/heads/other"] = y
	expectRefs(t, a.list(), want)
}

// TestRobustInterruptedInitRecovers: a first push that died while creating the
// checkout repo does not block the next one.
func TestRobustInterruptedInitRecovers(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a, b := newCheckout(t, filepath.Join(root, "a"), f), newCheckout(t, filepath.Join(root, "b"), f)
	x := a.commit("x")
	a.mustPush(branch("main"))
	b.list()
	if err := os.Mkdir(dataFolder(t, f).Path(b.id()+".git"), 0o777); err != nil {
		t.Fatal(err)
	}
	gitIn(t, b.dir, "fetch", "-q", a.dir, "main")
	gitIn(t, b.dir, "branch", "feature", x)
	b.mustPush(branch("feature"))
	expectRefs(t, a.list(), map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": x, "refs/heads/feature": x})
}

// TestFirstPushHeadReplacesOwnHead: the HEAD a push sets replaces the
// checkout's earlier HEAD entries like any pushed ref, so a same-second tie
// cannot let the old HEAD win.
func TestFirstPushHeadReplacesOwnHead(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	a := newCheckout(t, filepath.Join(root, "a"), filepath.Join(root, "folder"))
	a.commit("x")
	a.mustPush(branch("main"))
	a.mustPush(pushSpec{"", "refs/heads/main"})
	gitIn(t, a.dir, "checkout", "-q", "-b", "zzz")
	a.mustPush(branch("main"), branch("zzz"))

	h := a.session()
	defer h.close()
	if err := h.refresh(); err != nil {
		t.Fatal(err)
	}
	// The first push set HEAD; the last one, which also pushed zzz, sets it again.
	var first, last *eventlog.Change
	firstID := ""
	for _, ev := range h.st.events {
		i := slices.IndexFunc(ev.Changes, func(c eventlog.Change) bool { return c.Ref.IsHEAD() })
		if i < 0 {
			continue
		}
		if slices.ContainsFunc(ev.Changes, func(c eventlog.Change) bool { return c.Ref.String() == "refs/heads/zzz" }) {
			last = &ev.Changes[i]
		} else {
			first, firstID = &ev.Changes[i], ev.ID
		}
	}
	if first == nil || last == nil {
		t.Fatalf("events = %+v, want two that set HEAD", h.st.events)
	}
	if !slices.Contains(last.Replaces, firstID) {
		t.Fatalf("new HEAD %+v does not replace %s", *last, firstID)
	}
}

// TestRobustStaleTmpRefCleanedUp: a tmp ref left by a killed fetch is gone
// after the next refresh.
func TestRobustStaleTmpRefCleanedUp(t *testing.T) {
	t.Parallel()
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

// TestRobustFailedSplitPushKeepsID: a copy at the same location picks a new ID
// for the re-push, but stores it only once the push is recorded, so a failed
// push keeps the old ID and the retry detects the split again.
func TestRobustFailedSplitPushKeepsID(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("permission checks do not apply to root")
	}
	root := isolate(t)
	f1, f2 := folder.Folder(filepath.Join(root, "f1")), folder.Folder(filepath.Join(root, "f2"))
	dir := filepath.Join(root, "a")
	a := newCheckout(t, dir, string(f1))
	a.commit("x")
	a.mustPush(branch("main"))
	id := a.id()

	held := filepath.Join(root, "held")
	copyTree(t, dir, held)
	copyTree(t, string(f1), string(f2))
	gitIn(t, held, "remote", "set-url", "origin", "syncfolder::"+string(f2))
	y := a.commit("y")
	a.mustPush(branch("main"))

	// Put the copy at dir, as the other machine of a cloned pair has it.
	orig := filepath.Join(root, "orig")
	if err := os.Rename(dir, orig); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(held, dir); err != nil {
		t.Fatal(err)
	}
	a2 := checkout{t: t, dir: dir, folder: string(f2)}
	a2.commit("z")
	a2.mustPush(branch("main"))

	// The sync tool lets the original's copy of the shared checkout repo win:
	// a2 lost its push and must re-push it under a new ID.
	os.RemoveAll(dataFolder(t, string(f2)).Path(id + ".git"))
	copyTree(t, dataFolder(t, string(f1)).Path(id+".git"), dataFolder(t, string(f2)).Path(id+".git"))
	copyTree(t, dataFolder(t, string(f1)).Path("objects"), dataFolder(t, string(f2)).Path("objects"))
	expectRefs(t, a2.list(), map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": y})

	// The store cannot take the new pack, so the re-push fails before it is
	// recorded.
	a2.commit("w")
	pack := dataFolder(t, string(f2)).Path("objects", "pack")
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

// TestIncompleteOnlyNeededRefs: a fetch fails only for missing objects of refs
// it advertises; a push also for dropped names, which Git checks pushes against.
func TestIncompleteOnlyNeededRefs(t *testing.T) {
	t.Parallel()
	idA, idB := strings.Repeat("a", 32), strings.Repeat("b", 32)
	c1, c2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	ch := func(ref, value string) []eventlog.Change {
		return []eventlog.Change{{Ref: testRef(t, ref), Value: testValue(t, value)}}
	}
	// b/b clashes with b and its conflict ref clashes too, so it is dropped.
	st := &state{view: eventlog.Combine([]eventlog.Event{
		{ID: "e1", Checkout: idA, Date: 100, Changes: ch("refs/heads/b/b", c1)},
		{ID: "e2", Checkout: idB, Date: 200, Changes: ch("refs/heads/b", c2)},
		{ID: "e3", Checkout: idB, Date: 300, Changes: ch("refs/heads/sync-conflict/aaaaaaaa/b/b", c2)},
	}, noAncestry{})}
	if d := st.view.Dropped; len(d) != 1 || d[0].Ref != testRef(t, "refs/heads/b/b") {
		t.Fatalf("dropped = %v, want b/b", d)
	}
	st.missing = map[eventlog.RefName]string{testRef(t, "refs/heads/b/b"): "b/b: missing"}
	if err := st.incomplete(false); err != nil {
		t.Fatalf("fetch blocked by a dropped ref: %v", err)
	}
	if err := st.incomplete(true); err == nil || err.Error() != "b/b: missing\n"+lostHint {
		t.Fatalf("push = %v, want b/b: missing and the hint", err)
	}
}

// TestSessionWarnsOnce: a session prints each warning once, even when its
// helper and its cache, or two refreshes, repeat it.
func TestSessionWarnsOnce(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	a := newCheckout(t, filepath.Join(root, "a"), filepath.Join(root, "folder"))
	var buf strings.Builder
	a.stderr = &buf
	h := a.session()
	defer h.close()
	if err := h.refresh(); err != nil {
		t.Fatal(err)
	}
	h.warn("same %s", "warning")
	h.c.warn("same %s", "warning")
	h.warn("other")
	if got, want := buf.String(), "git-remote-syncfolder: same warning\ngit-remote-syncfolder: other\n"; !strings.Contains(got, want) || strings.Count(got, "same warning") != 1 {
		t.Fatalf("warnings:\n%s", got)
	}
}
