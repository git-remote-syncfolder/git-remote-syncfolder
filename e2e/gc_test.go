package e2e_test

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// pushBigAway commits a big blob to main, pushes it, then force-pushes x back
// and returns the blob's ID.
func (w *world) pushBigAway(m *machine, x string) string {
	w.t.Helper()
	w.write(filepath.Join(m.work, "big.bin"), strings.Repeat("x", 1<<20))
	w.git(m.work, "add", ".")
	w.git(m.work, "commit", "-q", "-m", "big")
	blob := w.revParse(m.work, "HEAD:big.bin")
	w.git(m.work, "push", "origin", "main")
	w.git(m.work, "reset", "--hard", x)
	w.git(m.work, "push", "-f", "origin", "main")
	return blob
}

// gc runs the helper's garbage collection in m's checkout.
func (w *world) gc(m *machine, args ...string) (string, error) {
	return w.run(m.work, "git-remote-syncfolder", append([]string{"--gc"}, args...)...)
}

// mustGC runs garbage collection and fails the test on error.
func (w *world) mustGC(m *machine, args ...string) string {
	w.t.Helper()
	out, err := w.gc(m, args...)
	if err != nil {
		w.t.Fatalf("gc %v: %v\n%s", args, err, out)
	}
	return out
}

// mustCleanup runs the cleanup without its one-day wait in m's checkout.
func (w *world) mustCleanup(m *machine, args ...string) string {
	w.t.Helper()
	return w.direct(m, append([]string{"--cleanup-assume-uploads-done"}, args...)...)
}

// orphanCommit replaces a's history with a root commit holding files.
func (w *world) orphanCommit(m *machine, branch string, files map[string]string) string {
	w.t.Helper()
	w.git(m.work, "checkout", "-q", "--orphan", branch)
	w.git(m.work, "rm", "-q", "-rf", ".")
	for name, content := range files {
		w.write(filepath.Join(m.work, name), content)
	}
	w.git(m.work, "add", ".")
	w.git(m.work, "commit", "-q", "-m", branch)
	return w.revParse(m.work, "HEAD")
}

// TestGCThenPush: --gc copies what is needed into a new pack and marks the old
// one; the cleanup after a push a day later deletes that, with the blob.
func TestGCThenPush(t *testing.T) {
	for _, format := range []objFormat{sha1, sha256} {
		t.Run(string(format), func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			a, b := w.machine("a"), w.machine("b")
			a.init(w, format)
			b.init(w, format)
			x := w.pushCommit(a, "x")
			// b gets x without accepting a's log, so its first pack also holds x and
			// the big blob.
			w.git(b.work, "fetch", "-q", a.work, "main")
			w.git(b.work, "reset", "--hard", "FETCH_HEAD")
			blob := w.pushBigAway(b, x)
			w.git(b.work, "branch", "feature", x)
			w.git(b.work, "push", "origin", "feature")
			time.Sleep(1100 * time.Millisecond)

			out := w.mustGC(b, "--expire=now")
			for _, want := range []string{"dropped ", `main  "big"`, "rewrote  1 pack, ", "marked   1 pack, "} {
				if !strings.Contains(out, want) {
					t.Fatalf("first gc output missing %q:\n%s", want, out)
				}
			}
			if !w.storeHas(b, b.folder, blob) {
				t.Fatal("first run deleted the blob")
			}
			if out = w.mustGC(b, "--expire=now"); out != "nothing to do\n" {
				t.Fatalf("second gc output:\n%s", out)
			}

			ageStore(t, b.folder)
			if out := w.git(b.work, "push", "-v", "origin", x+":refs/heads/later"); !strings.Contains(out, "deleted  1 pack, ") {
				t.Fatalf("push -v output:\n%s", out)
			}
			if w.storeHas(b, b.folder, blob) {
				t.Fatal("the blob survived the push")
			}
			if !w.storeHas(b, b.folder, x) {
				t.Fatal("the kept commit was deleted")
			}
			if out := w.mustGC(b, "--expire=now"); out != "nothing to do\n" {
				t.Fatalf("gc after the cleanup:\n%s", out)
			}

			c := w.machine("c")
			w.sync(b.folder, c.folder)
			c.clone(w)
			if got := w.revParse(c.work, "HEAD"); got != x {
				t.Fatalf("clone HEAD = %s, want %s", got, x)
			}
			refs := w.lsRemote("", "syncfolder::"+c.folder)
			if refs["refs/heads/main"] != x || refs["refs/heads/feature"] != x {
				t.Fatalf("refs = %v, want main and feature at %s", refs, x)
			}
		})
	}
}

// TestGCDefaultExpiryKeepsRecentGarbage: the default cutoff leaves garbage that
// was replaced just now alone.
func TestGCDefaultExpiryKeepsRecentGarbage(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	blob := w.pushBigAway(a, x)

	for _, args := range [][]string{{}, {"--expire=1.hour.ago"}} {
		out := w.mustGC(a, args...)
		if !strings.Contains(out, "nothing to do") {
			t.Fatalf("gc %v:\n%s", args, out)
		}
		if !w.storeHas(a, a.folder, blob) {
			t.Fatalf("gc %v deleted recent garbage", args)
		}
	}
}

// TestGCRefusesIncompleteKeptObjects: when the store lacks objects of accepted
// entries, GC names the ref and the hint instead of treating what lies below as
// garbage.
func TestGCRefusesIncompleteKeptObjects(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.init(w, sha1)
	w.git(b.work, "ls-remote", "origin") // accept the log without the objects
	removeStorePacks(t, b.folder, storePacks(t, b.folder))

	out, err := w.gc(b, "--expire=now")
	if err == nil {
		t.Fatalf("gc with missing kept objects succeeded:\n%s", out)
	}
	if !strings.Contains(out, "main: the objects of "+x[:7]+" have not synced yet") ||
		!strings.Contains(out, lostHint) {
		t.Fatalf("gc error does not name the ref and the hint:\n%s", out)
	}
}

// TestGCRefusesUnreadablePeer: a peer's log that Git cannot read may restore
// what its accepted state deleted, so GC deletes nothing until it can.
func TestGCRefusesUnreadablePeer(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	b.folder = a.folder
	a.init(w, sha1)
	b.init(w, sha1)
	x := w.pushCommit(a, "x")
	blob := w.pushBigAway(a, x)
	big := w.revParse(a.work, "HEAD@{1}")
	w.git(b.work, "fetch", "origin")
	w.git(a.work, "push", "origin", big+":refs/heads/restored")
	time.Sleep(1100 * time.Millisecond)

	packed := dataPath(t, a.folder, w.id(a)+".git", "packed-refs")
	// Git fails on the first when reading the log's tip, on the second only when
	// fetching the log.
	line := x + " refs/heads/"
	for _, content := range []string{"deadb", "# pack-refs with: peeled fully-peeled sorted \n" + line + "a\ndeadb\n" + line + "c\n"} {
		w.write(packed, content)
		out, err := w.gc(b, "--expire=now")
		if err == nil || !strings.Contains(out, "cannot read the log of checkout "+shortID(w.id(a))) {
			t.Fatalf("gc with a peer's packed-refs %q: %v\n%s", content, err, out)
		}
	}
	if err := os.Remove(packed); err != nil {
		t.Fatal(err)
	}
	w.mustGC(b, "--expire=now")
	w.mustCleanup(b)
	if !w.storeHas(b, b.folder, blob) {
		t.Fatal("gc deleted a restored blob")
	}
}

// TestGCAcceptReplacedLogs: after GC deletes replaced commits, a fresh cache
// still accepts both logs, whatever order it reads them in.
func TestGCAcceptReplacedLogs(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	a0 := w.pushCommit(a, "a0")
	w.sync(a.folder, b.folder)
	b.clone(w)
	b0 := w.orphanCommit(b, "b0", map[string]string{"b0.txt": "b0\n"})
	w.git(b.work, "push", "-f", "origin", "b0:main")
	w.sync(b.folder, a.folder)
	w.git(a.work, "fetch", "-q", "origin")
	a1 := w.orphanCommit(a, "a1", map[string]string{"a1.txt": "a1\n"})
	w.git(a.work, "push", "-f", "origin", "a1:main")
	w.syncBoth(a.folder, b.folder)
	time.Sleep(1100 * time.Millisecond)

	w.mustGC(a, "--expire=now")
	for _, oid := range []string{a0, b0} {
		if w.storeHas(a, a.folder, oid) {
			t.Fatalf("replaced commit %s survived GC", oid[:7])
		}
	}
	if !w.storeHas(a, a.folder, a1) {
		t.Fatal("kept commit was deleted")
	}

	c := w.machine("c")
	w.sync(a.folder, c.folder)
	c.clone(w)
	if got := w.revParse(c.work, "HEAD"); got != a1 {
		t.Fatalf("clone HEAD = %s, want %s", got, a1)
	}
	if got := w.lsRemote("", "syncfolder::"+c.folder)["refs/heads/main"]; got != a1 {
		t.Fatalf("main = %s, want %s", got, a1)
	}

	// b's snapshot still names b0; its later fetch and push must still work.
	copyDeletions(t, a.folder, b.folder)
	if _, stderr, err := w.gitSplit(b.work, "fetch", "origin"); err != nil {
		t.Fatalf("fetch after GC: %v\n%s", err, stderr)
	}
	w.git(b.work, "checkout", "-q", "-B", "main", a1)
	w.commit(b, "later")
	if out, err := w.run(b.work, "git", "push", "origin", "main"); err != nil {
		t.Fatalf("push after GC: %v\n%s", err, out)
	}
}

// copyDeletions removes from dst the store packs src lacks, like a sync tool.
func copyDeletions(t *testing.T, src, dst string) {
	t.Helper()
	have := storePacks(t, src)
	var gone []string
	for _, name := range storePacks(t, dst) {
		if !slices.Contains(have, name) {
			gone = append(gone, name)
		}
	}
	removeStorePacks(t, dst, gone)
}

// TestGCKeepsReaddedBlob: a blob removed and added again is reachable from the
// live entry, so GC keeps it even though an old entry also held it.
func TestGCKeepsReaddedBlob(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	w.pushCommit(a, "base")
	big := strings.Repeat("again", 1<<18)
	w.orphanCommit(a, "with-big", map[string]string{"big.bin": big})
	blob := w.revParse(a.work, "HEAD:big.bin")
	w.git(a.work, "push", "-f", "origin", "with-big:main")
	w.orphanCommit(a, "without-big", map[string]string{"small.txt": "small\n"})
	w.git(a.work, "push", "-f", "origin", "without-big:main")
	w.orphanCommit(a, "with-big-again", map[string]string{"big.bin": big})
	w.git(a.work, "push", "-f", "origin", "with-big-again:main")
	time.Sleep(1100 * time.Millisecond)

	w.mustGC(a, "--expire=now")
	ageStore(t, a.folder)
	w.mustGC(a, "--expire=now")
	if !w.storeHas(a, a.folder, blob) {
		t.Fatal("the re-added blob was deleted")
	}
	c := w.machine("c")
	w.sync(a.folder, c.folder)
	c.clone(w)
	if got, err := os.ReadFile(filepath.Join(c.work, "big.bin")); err != nil || string(got) != big {
		t.Fatalf("clone cannot read the re-added blob: %v", err)
	}
}

// TestGCFetchOnlyCheckout: GC from a checkout that never pushed creates its
// checkout repo and stages the new pack there.
func TestGCFetchOnlyCheckout(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	b.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.git(b.work, "fetch", "-q", a.work, "main")
	w.git(b.work, "reset", "--hard", "FETCH_HEAD")
	blob := w.pushBigAway(b, x)

	c := w.machine("c")
	c.init(w, sha1)
	w.sync(b.folder, c.folder)
	ageStore(t, c.folder)                // the sync wrote the packs with fresh times
	w.git(c.work, "ls-remote", "origin") // accepts logs without an own repo
	id := w.id(c)
	if _, err := os.Stat(dataPath(t, c.folder, id+".git")); !os.IsNotExist(err) {
		t.Fatalf("checkout repo exists before GC: %v", err)
	}
	time.Sleep(1100 * time.Millisecond)
	out := w.mustGC(c, "--expire=now")
	if !strings.Contains(out, "rewrote ") {
		t.Fatalf("gc from a fetch-only checkout:\n%s", out)
	}
	repo := dataPath(t, c.folder, id+".git")
	if out, err := w.run("", "git", "--git-dir="+repo, "rev-parse", "--is-bare-repository"); err != nil || strings.TrimSpace(out) != "true" {
		t.Fatalf("checkout repo after GC: %q, %v", out, err)
	}
	if !w.storeHas(c, c.folder, blob) {
		t.Fatal("the new pack was not stored")
	}
}

// TestGCInvalidExpire: a bad --expire changes nothing; now still works.
func TestGCInvalidExpire(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.pushBigAway(a, x)

	before := folderSnapshot(t, a.folder)
	out, err := w.gc(a, "--expire=foo")
	if err == nil || !strings.Contains(out, "--expire") {
		t.Fatalf("gc with a bad expire: %v\n%s", err, out)
	}
	if after := folderSnapshot(t, a.folder); !maps.Equal(before, after) {
		t.Fatal("invalid --expire changed the folder")
	}
	if out, err := w.gc(a, "--bogus"); err == nil || !strings.Contains(out, "git-remote-syncfolder --gc [") {
		t.Fatalf("gc with an unknown flag: %v\n%s", err, out)
	}
	if out, err := w.gc(a, "--expire=now"); err != nil {
		t.Fatalf("gc --expire=now: %v\n%s", err, out)
	}
}

// TestGCKeepsRecentSharedObjects: a commit that two checkouts pushed is
// replaced before the cutoff by one and at it by the other. Its objects
// exist only in the first pack, so group 2 must keep them.
func TestGCKeepsRecentSharedObjects(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	v := w.pushCommit(a, "v")
	w.sync(a.folder, b.folder)
	b.clone(w)
	w.git(b.work, "push", "origin", v+":refs/heads/shared")
	time.Sleep(1100 * time.Millisecond)
	w.orphanCommit(a, "a1", map[string]string{"a1.txt": "a1\n"})
	w.git(a.work, "push", "-f", "origin", "a1:main")
	time.Sleep(1100 * time.Millisecond)
	w.orphanCommit(b, "b1", map[string]string{"b1.txt": "b1\n"})
	w.git(b.work, "push", "-f", "origin", "b1:shared")
	w.syncBoth(a.folder, b.folder)

	repo := dataPath(t, b.folder, w.id(b)+".git")
	dates := strings.Fields(w.git("", "--git-dir="+repo, "log", "--format=%ct", "refs/syncfolder/log"))
	if len(dates) < 2 {
		t.Fatalf("log dates = %v", dates)
	}
	// The newest event replaced the shared entry; the older checkout replaced
	// its entry before it.
	ageStore(t, a.folder)
	w.mustGC(a, "--expire=@"+dates[0])
	if !w.storeHas(a, a.folder, v) {
		t.Fatal("the object kept only by the recently replaced entry was deleted")
	}
}

// TestGCRepairFailureStops: a repair that cannot write its pack stops GC before
// it deletes or writes anything.
func TestGCRepairFailureStops(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	w.git(a.work, "fetch", "origin")
	removeStorePacks(t, a.folder, storePacks(t, a.folder))
	stage := dataPath(t, a.folder, w.id(a)+".git", "syncfolder")
	if err := os.RemoveAll(stage); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stage, []byte("blocked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := folderSnapshot(t, a.folder)
	out, err := w.gc(a, "--expire=now")
	if err == nil || !strings.Contains(out, "restoring lost objects failed") {
		t.Fatalf("gc with a failing repair: %v\n%s", err, out)
	}
	if after := folderSnapshot(t, a.folder); !maps.Equal(before, after) {
		t.Fatal("a failed repair changed the folder")
	}
}

// TestCleanupAssumeUploadsDone: after --gc, the cleanup without the wait deletes
// the old pack at once and names the files it needs. Dry runs change nothing.
func TestCleanupAssumeUploadsDone(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	b.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.git(b.work, "fetch", "-q", a.work, "main")
	w.git(b.work, "reset", "--hard", "FETCH_HEAD")
	blob := w.pushBigAway(b, x)
	time.Sleep(1100 * time.Millisecond)

	// dry runs the command dry, then for real, and returns the real output.
	dry := func(run func(*machine, ...string) string, args ...string) string {
		t.Helper()
		before := folderSnapshot(t, b.folder)
		plan := run(b, append(args, "--dry-run")...)
		if after := folderSnapshot(t, b.folder); !maps.Equal(before, after) {
			t.Fatalf("the dry run changed the folder:\n%s", plan)
		}
		out := run(b, args...)
		for _, verb := range [][2]string{{"dropped ", "would drop   "}, {"deleted ", "would delete "}, {"rewrote ", "would rewrite"}, {"marked  ", "would mark   "}} {
			plan = strings.ReplaceAll(plan, verb[1], verb[0])
		}
		// The time in "marked" may differ.
		cut := func(s string) string { s, _, _ = strings.Cut(s, "for deletion after"); return s }
		if cut(plan) != cut(out) {
			t.Fatalf("dry run:\n%s\nrun:\n%s", plan, out)
		}
		return out
	}
	out := dry(w.mustGC, "--expire=now")
	if !strings.Contains(out, "rewrote  1 pack, ") || !strings.Contains(out, "(or immediately with manual --cleanup-assume-uploads-done)") {
		t.Fatalf("gc output:\n%s", out)
	}
	out = dry(w.mustCleanup)
	if !strings.Contains(out, "deleted  1 pack, ") || !strings.Contains(out, "these files must have uploaded:\n  v1-sha1/objects/pack/pack-") {
		t.Fatalf("cleanup output:\n%s", out)
	}
	if w.storeHas(b, b.folder, blob) {
		t.Fatal("the blob survived the cleanup")
	}
	if !w.storeHas(b, b.folder, x) {
		t.Fatal("the kept commit was deleted")
	}
	if out := w.mustCleanup(b); out != "nothing to do\n" {
		t.Fatalf("second cleanup output:\n%s", out)
	}
}
