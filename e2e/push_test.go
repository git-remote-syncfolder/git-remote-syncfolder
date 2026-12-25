package e2e_test

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/bits"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// logTip returns the tip of a checkout's push log in its folder replica, or ""
// if it has not pushed yet.
func (w *world) logTip(m *machine) string {
	id := w.id(m)
	if id == "" {
		return ""
	}
	repo := dataPath(w.t, m.folder, id+".git")
	if _, err := os.Stat(repo); err != nil {
		return ""
	}
	return strings.TrimSpace(w.git("", "--git-dir="+repo, "rev-parse", "refs/syncfolder/log"))
}

// logMessage returns a checkout's newest push record.
func (w *world) logMessage(m *machine) string {
	repo := dataPath(w.t, m.folder, w.id(m)+".git")
	return w.git("", "--git-dir="+repo, "log", "-1", "--format=%B", "refs/syncfolder/log")
}

// replaceLog replaces a checkout's push log with one event, for seeding old
// states. It drops the cache, as the checkout would count as copied.
func (w *world) replaceLog(m *machine, msg string) {
	repo := dataPath(w.t, m.folder, w.id(m)+".git")
	tree := strings.TrimSpace(w.git("", "--git-dir="+repo, "mktree"))
	commit := strings.TrimSpace(w.git("", "--git-dir="+repo, "commit-tree", tree, "-m", msg))
	w.git("", "--git-dir="+repo, "update-ref", "refs/syncfolder/log", commit)
	if err := os.RemoveAll(filepath.Join(m.work, ".git", "syncfolder")); err != nil {
		w.t.Fatal(err)
	}
}

// folderHEAD returns the HEAD of a checkout's repo in a folder replica.
func (w *world) folderHEAD(m *machine) string {
	repo := dataPath(w.t, m.folder, w.id(m)+".git")
	b, err := os.ReadFile(filepath.Join(repo, "HEAD"))
	if err != nil {
		w.t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

// setupBehind returns b, which has a clone and a diverged commit z, while the
// remote shows a's later commit y. b has not fetched.
func setupBehind(t *testing.T) (w *world, a, b *machine, y, z string) {
	t.Helper()
	w = newWorld(t)
	a, b = w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)
	y = w.pushCommit(a, "y")
	w.sync(a.folder, b.folder)
	z = w.commit(b, "z")
	return w, a, b, y, z
}

// TestNonFastForwardPushRejected: a plain push whose tip is behind the shown
// one is rejected by Git, records nothing and leaves refs and FETCH_HEAD alone.
func TestNonFastForwardPushRejected(t *testing.T) {
	t.Parallel()
	w, _, b, y, _ := setupBehind(t)
	before := w.logTip(b)
	refsBefore := w.git(b.work, "for-each-ref", "--format=%(refname) %(objectname)")
	fetchHead := filepath.Join(b.work, ".git", "FETCH_HEAD")
	fhBefore, fhErr := os.ReadFile(fetchHead)

	out, err := w.run(b.work, "git", "push", "origin", "main")
	if err == nil {
		t.Fatalf("non-fast-forward push succeeded: %s", out)
	}
	if !strings.Contains(out, "non-fast-forward") || !strings.Contains(out, "git pull") {
		t.Fatalf("push did not report a non-fast-forward with the hint:\n%s", out)
	}
	if after := w.logTip(b); after != before {
		t.Fatalf("rejected push recorded an event: %s -> %s", before, after)
	}
	if refs := w.git(b.work, "for-each-ref", "--format=%(refname) %(objectname)"); refs != refsBefore {
		t.Fatalf("rejected push changed refs:\n%s\nwant:\n%s", refs, refsBefore)
	}
	if fhAfter, err := os.ReadFile(fetchHead); (fhErr == nil) != (err == nil) || !bytes.Equal(fhBefore, fhAfter) {
		t.Fatalf("rejected push changed FETCH_HEAD: %v %q -> %v %q", fhErr, fhBefore, err, fhAfter)
	}
	if out, err := w.run(b.work, "git", "cat-file", "-e", y+"^{commit}"); err != nil {
		t.Fatalf("advertised object not imported: %s", out)
	}
	if refs := w.lsRemote("", "syncfolder::"+b.folder); refs["refs/heads/main"] != y {
		t.Fatalf("main = %s, want the shown %s", refs["refs/heads/main"], y)
	}
	assertNoConflict(t, w.lsRemote("", "syncfolder::"+b.folder))

	// After pulling, the same branch is a fast-forward.
	w.git(b.work, "pull", "--no-rebase", "origin", "main")
	merged := w.revParse(b.work, "HEAD")
	w.git(b.work, "push", "origin", "main")
	if got := w.lsRemote("", "syncfolder::"+b.folder)["refs/heads/main"]; got != merged {
		t.Fatalf("main = %s, want merged %s", got, merged)
	}
}

// TestForcePushRecordsOnlyRewrites: a forced rewind is recorded as force, a
// forced fast-forward is not. It passes on f705bef; it guards the new rewrite rule.
func TestForcePushRecordsOnlyRewrites(t *testing.T) {
	t.Parallel()
	t.Run("rewind", func(t *testing.T) {
		t.Parallel()
		w, _, b, _, z := setupBehind(t)
		w.git(b.work, "push", "--force", "origin", "main")
		if got := w.lsRemote("", "syncfolder::"+b.folder)["refs/heads/main"]; got != z {
			t.Fatalf("main = %s, want %s", got, z)
		}
		if !strings.Contains(w.logMessage(b), "refs/heads/main updated to "+z+", force") {
			t.Fatalf("push not recorded as force:\n%s", w.logMessage(b))
		}
	})
	t.Run("fast-forward", func(t *testing.T) {
		t.Parallel()
		w, _, b, _, _ := setupBehind(t)
		w.git(b.work, "fetch", "origin")
		w.git(b.work, "reset", "--hard", "origin/main")
		z := w.commit(b, "z2")
		w.git(b.work, "push", "--force", "origin", "main")
		if got := w.lsRemote("", "syncfolder::"+b.folder)["refs/heads/main"]; got != z {
			t.Fatalf("main = %s, want %s", got, z)
		}
		if log := w.logMessage(b); !strings.Contains(log, "updated to "+z) || strings.Contains(log, ", force") {
			t.Fatalf("forced fast-forward recorded as a rewrite:\n%s", log)
		}
	})
}

// TestForceWithLease: leases are checked like on a Git server; only the helper
// option force-if-includes needs support. The lease subtests pass on f705bef
// because Git decides leases client-side.
func TestForceWithLease(t *testing.T) {
	t.Parallel()
	t.Run("implicit matching", func(t *testing.T) {
		t.Parallel()
		w, _, b, _, z := setupBehind(t)
		w.git(b.work, "fetch", "origin")
		w.git(b.work, "push", "--force-with-lease", "origin", "main")
		if got := w.lsRemote("", "syncfolder::"+b.folder)["refs/heads/main"]; got != z {
			t.Fatalf("main = %s, want %s", got, z)
		}
		if !strings.Contains(w.logMessage(b), ", force") {
			t.Fatalf("push not recorded as force:\n%s", w.logMessage(b))
		}
	})
	t.Run("implicit stale", func(t *testing.T) {
		t.Parallel()
		w, _, b, y, _ := setupBehind(t)
		before := w.logTip(b)
		// Git decides the stale lease client-side; this checks it does not reach us.
		out, err := w.run(b.work, "git", "push", "--force-with-lease", "origin", "main")
		if err == nil {
			t.Fatalf("stale lease push succeeded: %s", out)
		}
		if !strings.Contains(out, "stale info") {
			t.Fatalf("push did not report stale info:\n%s", out)
		}
		if w.logTip(b) != before {
			t.Fatal("stale lease recorded an event")
		}
		if got := w.lsRemote("", "syncfolder::"+b.folder)["refs/heads/main"]; got != y {
			t.Fatalf("main = %s, want %s", got, y)
		}
	})
	t.Run("explicit matching", func(t *testing.T) {
		t.Parallel()
		w, _, b, y, z := setupBehind(t)
		w.git(b.work, "fetch", "origin")
		w.git(b.work, "push", "--force-with-lease=main:"+y, "origin", "main")
		if got := w.lsRemote("", "syncfolder::"+b.folder)["refs/heads/main"]; got != z {
			t.Fatalf("main = %s, want %s", got, z)
		}
	})
	t.Run("explicit stale", func(t *testing.T) {
		t.Parallel()
		w, _, b, y, _ := setupBehind(t)
		w.git(b.work, "fetch", "origin")
		x := w.revParse(b.work, "HEAD~1")
		before := w.logTip(b)
		// Git decides the stale lease client-side; this checks it does not reach us.
		out, err := w.run(b.work, "git", "push", "--force-with-lease=main:"+x, "origin", "main")
		if err == nil {
			t.Fatalf("stale lease push succeeded: %s", out)
		}
		if !strings.Contains(out, "stale info") {
			t.Fatalf("push did not report stale info:\n%s", out)
		}
		if w.logTip(b) != before {
			t.Fatal("stale lease recorded an event")
		}
		if got := w.lsRemote("", "syncfolder::"+b.folder)["refs/heads/main"]; got != y {
			t.Fatalf("main = %s, want %s", got, y)
		}
	})
	t.Run("expect absent", func(t *testing.T) {
		t.Parallel()
		w, _, b, _, z := setupBehind(t)
		w.git(b.work, "branch", "topic", z)
		w.git(b.work, "push", "--force-with-lease=refs/heads/topic:", "origin", "refs/heads/topic")
		if got := w.lsRemote("", "syncfolder::"+b.folder)["refs/heads/topic"]; got != z {
			t.Fatalf("topic = %s, want %s", got, z)
		}
		if strings.Contains(w.logMessage(b), ", force") {
			t.Fatalf("new branch recorded as force:\n%s", w.logMessage(b))
		}
	})
	t.Run("IntelliJ", func(t *testing.T) {
		t.Parallel()
		w, _, b, y, z := setupBehind(t)
		w.git(b.work, "fetch", "origin")
		w.git(b.work, "push", "--progress", "--porcelain", "origin", "main", "--force-with-lease=main:"+y)
		if got := w.lsRemote("", "syncfolder::"+b.folder)["refs/heads/main"]; got != z {
			t.Fatalf("main = %s, want %s", got, z)
		}
		if !strings.Contains(w.logMessage(b), ", force") {
			t.Fatalf("push not recorded as force:\n%s", w.logMessage(b))
		}
	})
	t.Run("force-if-includes", func(t *testing.T) {
		t.Parallel()
		w, _, b, _, z := setupBehind(t)
		w.git(b.work, "fetch", "origin")
		w.git(b.work, "merge", "-q", "-m", "merge", "origin/main")
		w.git(b.work, "reset", "--hard", z)
		w.git(b.work, "push", "--force-with-lease", "--force-if-includes", "origin", "main")
		if got := w.lsRemote("", "syncfolder::"+b.folder)["refs/heads/main"]; got != z {
			t.Fatalf("main = %s, want %s", got, z)
		}
		if !strings.Contains(w.logMessage(b), ", force") {
			t.Fatalf("push not recorded as force:\n%s", w.logMessage(b))
		}
	})
}

// TestAtomicNonFastForward: --atomic rejects the whole push client-side when
// one ref does not fast-forward.
func TestAtomicNonFastForward(t *testing.T) {
	t.Parallel()
	w, _, b, y, z := setupBehind(t)
	w.git(b.work, "branch", "feature", z)
	before := w.logTip(b)
	out, err := w.run(b.work, "git", "push", "--atomic", "origin", "main", "feature")
	if err == nil {
		t.Fatalf("atomic non-fast-forward push succeeded: %s", out)
	}
	for _, want := range []string{"non-fast-forward", "atomic push failed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("push output missing %q:\n%s", want, out)
		}
	}
	if w.logTip(b) != before {
		t.Fatal("rejected atomic push recorded an event")
	}
	refs := w.lsRemote("", "syncfolder::"+b.folder)
	if refs["refs/heads/main"] != y {
		t.Fatalf("main = %s, want %s", refs["refs/heads/main"], y)
	}
	if _, ok := refs["refs/heads/feature"]; ok {
		t.Fatalf("rejected atomic push created feature: %v", refs)
	}
}

// TestDryRunRejectedPush: a dry run of a rejected push writes nothing.
func TestDryRunRejectedPush(t *testing.T) {
	t.Parallel()
	w, _, b, y, _ := setupBehind(t)
	before := w.logTip(b)
	out, err := w.run(b.work, "git", "push", "--dry-run", "origin", "main")
	if err == nil {
		t.Fatalf("dry-run non-fast-forward push succeeded: %s", out)
	}
	if !strings.Contains(out, "non-fast-forward") {
		t.Fatalf("push did not report a non-fast-forward:\n%s", out)
	}
	if w.logTip(b) != before {
		t.Fatal("dry run recorded an event")
	}
	if got := w.lsRemote("", "syncfolder::"+b.folder)["refs/heads/main"]; got != y {
		t.Fatalf("main = %s, want %s", got, y)
	}
}

// TestTagUpdateNeedsForce: an existing tag accepts only a forced update.
// Git decides the tag clobber client-side; this checks it does not reach us.
func TestTagUpdateNeedsForce(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.git(a.work, "tag", "v1", x)
	w.git(a.work, "push", "origin", "v1")
	y := w.commit(a, "y")
	w.git(a.work, "tag", "-f", "v1", y)
	before := w.logTip(a)

	out, err := w.run(a.work, "git", "push", "origin", "v1")
	if err == nil {
		t.Fatalf("tag update succeeded: %s", out)
	}
	if !strings.Contains(out, "already exists") {
		t.Fatalf("tag update did not report already exists:\n%s", out)
	}
	if w.logTip(a) != before {
		t.Fatal("rejected tag update recorded an event")
	}
	w.git(a.work, "push", "--force", "origin", "v1")
	if got := w.lsRemote("", "syncfolder::"+a.folder)["refs/tags/v1"]; got != y {
		t.Fatalf("v1 = %s, want %s", got, y)
	}
}

// TestNonCommitBranchRejected: a tree, blob or annotated tag pushed to a branch
// is rejected, also in a batch with a good ref; nothing is written.
func TestNonCommitBranchRejected(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.commit(a, "good") // main is ahead, so the batch also has a good ref.
	tree := w.revParse(a.work, "HEAD^{tree}")
	w.write(filepath.Join(a.work, "blob.txt"), "blob\n")
	blob := strings.TrimSpace(w.git(a.work, "hash-object", "-w", "blob.txt"))
	w.git(a.work, "tag", "-a", "-m", "tag object", "obj-tag", x)
	tag := w.revParse(a.work, "obj-tag")
	before := w.logTip(a)

	for _, obj := range []struct{ name, oid string }{{"tree", tree}, {"blob", blob}, {"tag", tag}} {
		for _, atomic := range []bool{false, true} {
			for _, withGood := range []bool{false, true} {
				args := []string{"push"}
				if atomic {
					args = append(args, "--atomic")
				}
				args = append(args, "origin", obj.oid+":refs/heads/bad")
				if withGood {
					args = append(args, "main")
				}
				out, err := w.run(a.work, "git", args...)
				if err == nil {
					t.Fatalf("%s push (atomic %v, good %v) succeeded: %s", obj.name, atomic, withGood, out)
				}
				want := []string{"invalid new value provided"}
				if withGood {
					want = append(want, "another ref in this push was rejected")
				}
				for _, s := range want {
					if !strings.Contains(out, s) {
						t.Fatalf("%s push (atomic %v, good %v) missing %q:\n%s", obj.name, atomic, withGood, s, out)
					}
				}
				refs := w.lsRemote("", "syncfolder::"+a.folder)
				if refs["refs/heads/main"] != x {
					t.Fatalf("main = %s, want %s", refs["refs/heads/main"], x)
				}
				if _, ok := refs["refs/heads/bad"]; ok {
					t.Fatalf("%s push created refs/heads/bad: %v", obj.name, refs)
				}
				if got := w.logTip(a); got != before {
					t.Fatalf("%s push recorded an event: %s -> %s", obj.name, before, got)
				}
			}
		}
	}

	// Non-branch refs may hold any object.
	w.git(a.work, "push", "origin", tree+":refs/other/tree")
	refs := w.lsRemote("", "syncfolder::"+a.folder)
	if refs["refs/other/tree"] != tree {
		t.Fatalf("refs/other/tree = %q, want %s", refs["refs/other/tree"], tree)
	}
	if _, stderr, err := w.gitSplit(a.work, "fetch", "origin"); err != nil {
		t.Fatal(err)
	} else if strings.Contains(stderr, "cannot store ref") {
		t.Fatalf("fetch warned about a rejected ref:\n%s", stderr)
	}
}

// TestOneLevelRefRejected: receive-pack accepts only deletes of one-level refs
// such as refs/stash.
func TestOneLevelRefRejected(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")

	for _, dst := range []string{"refs/stash", "refs/x"} {
		out, err := w.run(a.work, "git", "push", "origin", x+":"+dst)
		if err == nil {
			t.Fatalf("push to %s succeeded: %s", dst, out)
		}
		if !strings.Contains(out, "funny refname") {
			t.Fatalf("push to %s did not report funny refname:\n%s", dst, out)
		}
	}

	// A legacy one-level ref can still be deleted.
	w.replaceLog(a, "refs/stash updated to "+x+"\nrefs/heads/main updated to "+x)
	w.git(a.work, "fetch", "origin")
	if got := w.lsRemote("", "syncfolder::"+a.folder)["refs/stash"]; got != x {
		t.Fatalf("refs/stash = %q, want %s", got, x)
	}
	w.git(a.work, "push", "origin", ":refs/stash")
	if _, ok := w.lsRemote("", "syncfolder::"+a.folder)["refs/stash"]; ok {
		t.Fatal("legacy refs/stash was not deleted")
	}
}

// TestHeadPush: HEAD is not advertised for push, explicit pushes to it fail,
// and a legacy refs/heads/HEAD can still be deleted.
func TestHeadPush(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	if out := w.git(a.work, "ls-remote", "--symref", "origin"); !strings.Contains(out, "ref: refs/heads/main\tHEAD") {
		t.Fatalf("HEAD not advertised as a symref:\n%s", out)
	}

	// Git decides that HEAD is not advertised, so --mirror sends no :HEAD.
	if out := w.git(a.work, "push", "--mirror", "origin"); strings.Contains(out, "HEAD") {
		t.Fatalf("mirror push touched HEAD:\n%s", out)
	}
	if log := w.logMessage(a); strings.Contains(log, "HEAD deleted") {
		t.Fatalf("mirror push recorded HEAD as deleted:\n%s", log)
	}

	for _, spec := range []string{"main:HEAD", "HEAD:HEAD"} {
		if out, err := w.run(a.work, "git", "push", "origin", spec); err == nil {
			t.Fatalf("push %s succeeded: %s", spec, out)
		}
	}
	// Git rejects :HEAD client-side since HEAD is not advertised.
	if out, err := w.run(a.work, "git", "push", "origin", ":HEAD"); err == nil {
		t.Fatalf("push :HEAD succeeded: %s", out)
	}
	refs := w.lsRemote("", "syncfolder::"+a.folder)
	if refs["refs/heads/main"] != x {
		t.Fatalf("main = %s, want %s", refs["refs/heads/main"], x)
	}
	if _, ok := refs["refs/heads/HEAD"]; ok {
		t.Fatalf("explicit HEAD push created a branch: %v", refs)
	}
	if out := w.git(a.work, "ls-remote", "--symref", "origin"); !strings.Contains(out, "ref: refs/heads/main\tHEAD") {
		t.Fatalf("HEAD symref lost:\n%s", out)
	}

	// A legacy refs/heads/HEAD can still be deleted.
	w.replaceLog(a, "HEAD updated to refs/heads/main\nrefs/heads/HEAD updated to "+x+"\nrefs/heads/main updated to "+x)
	w.git(a.work, "fetch", "origin")
	if got := w.lsRemote("", "syncfolder::"+a.folder)["refs/heads/HEAD"]; got != x {
		t.Fatalf("legacy refs/heads/HEAD = %q, want %s", got, x)
	}
	w.git(a.work, "push", "origin", ":refs/heads/HEAD")
	refs = w.lsRemote("", "syncfolder::"+a.folder)
	if _, ok := refs["refs/heads/HEAD"]; ok {
		t.Fatalf("legacy refs/heads/HEAD was not deleted: %v", refs)
	}
	if refs["refs/heads/main"] != x {
		t.Fatalf("main = %s, want %s", refs["refs/heads/main"], x)
	}

	b := w.machine("b")
	w.sync(a.folder, b.folder)
	b.clone(w)
	if got := w.revParse(b.work, "HEAD"); got != x {
		t.Fatalf("clone HEAD = %s, want %s", got, x)
	}
}

// TestFirstPushHeadRule: HEAD is set deterministically on the first push.
func TestFirstPushHeadRule(t *testing.T) {
	t.Parallel()
	t.Run("local head branch", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		a := w.machine("a")
		a.init(w, sha1)
		w.pushCommit(a, "x")
		if got := w.folderHEAD(a); got != "ref: refs/heads/main" {
			t.Fatalf("HEAD = %q, want ref: refs/heads/main", got)
		}
	})
	t.Run("only branch", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		a := w.machine("a")
		if err := os.MkdirAll(a.work, 0o755); err != nil {
			t.Fatal(err)
		}
		w.git(a.work, "init", "-b", "feature", "--object-format=sha1")
		w.git(a.work, "remote", "add", "origin", "syncfolder::"+a.folder)
		w.commit(a, "x")
		w.git(a.work, "push", "origin", "feature:main")
		if got := w.folderHEAD(a); got != "ref: refs/heads/main" {
			t.Fatalf("HEAD = %q, want ref: refs/heads/main", got)
		}
	})
	t.Run("HEAD destination fallback", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		a := w.machine("a")
		a.init(w, sha1)
		w.commit(a, "x")
		w.git(a.work, "push", "origin", "HEAD:topic")
		// The push event does not choose the HEAD: destination, but the view
		// fallback still makes the only branch the remote HEAD.
		if log := w.logMessage(a); strings.Contains(log, "HEAD updated") {
			t.Fatalf("push event chose the HEAD push destination:\n%s", log)
		}
		if got := w.folderHEAD(a); got != "ref: refs/heads/topic" {
			t.Fatalf("HEAD = %q, want ref: refs/heads/topic", got)
		}
	})
	t.Run("deterministic", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		a := w.machine("a")
		a.init(w, sha1)
		w.commit(a, "x")
		w.git(a.work, "push", "origin", "main:main", "HEAD:topic")
		if got := w.folderHEAD(a); got != "ref: refs/heads/main" {
			t.Fatalf("HEAD = %q, want ref: refs/heads/main", got)
		}
	})
	t.Run("HEAD push with another branch", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		a := w.machine("a")
		a.init(w, sha1)
		w.commit(a, "x")
		w.git(a.work, "branch", "zeta")
		w.git(a.work, "push", "origin", "HEAD", "zeta")
		if got := w.folderHEAD(a); got != "ref: refs/heads/main" {
			t.Fatalf("HEAD = %q, want ref: refs/heads/main", got)
		}
	})
	t.Run("object HEAD repaired", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		a := w.machine("a")
		a.init(w, sha1)
		x := w.pushCommit(a, "x")
		w.replaceLog(a, "HEAD updated to "+x+"\nrefs/heads/main updated to "+x)

		_, stderr, err := w.gitSplit(a.work, "fetch", "origin")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(stderr, "HEAD holds an object, not a branch") {
			t.Fatalf("missing warning for an object HEAD:\n%s", stderr)
		}

		y := w.pushCommit(a, "y")
		if got := w.folderHEAD(a); got != "ref: refs/heads/main" {
			t.Fatalf("HEAD = %q, want ref: refs/heads/main", got)
		}
		c := w.machine("c")
		w.sync(a.folder, c.folder)
		c.clone(w)
		if got := w.revParse(c.work, "HEAD"); got != y {
			t.Fatalf("clone HEAD = %s, want %s", got, y)
		}
	})
}

// TestImportIgnoresInsteadOf: the import runs without URLs, so a user's
// url.*.insteadOf cannot redirect it.
func TestImportIgnoresInsteadOf(t *testing.T) {
	t.Parallel()
	w, _, b, y, _ := setupBehind(t)
	w.git(b.work, "config", "url."+filepath.Join(w.root, "bogus")+".insteadOf", w.root+"/")
	out, err := w.run(b.work, "git", "push", "origin", "main")
	if err == nil {
		t.Fatalf("non-fast-forward push succeeded: %s", out)
	}
	if !strings.Contains(out, "non-fast-forward") {
		t.Fatalf("insteadOf affected the import:\n%s", out)
	}
	if out, err := w.run(b.work, "git", "cat-file", "-e", y+"^{commit}"); err != nil {
		t.Fatalf("advertised object not imported: %s", out)
	}
}

// TestPartialClonePush: a blobless partial clone imports advertised objects
// during push without lazy-fetching or deadlocking.
func TestPartialClonePush(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	if err := os.MkdirAll(filepath.Dir(b.work), 0o755); err != nil {
		t.Fatal(err)
	}
	w.git(w.root, "clone", "--filter=blob:none", "syncfolder::"+b.folder, b.work)

	y := w.pushCommit(a, "y")
	w.sync(a.folder, b.folder)
	z := w.commit(b, "z")
	out, err := w.run(b.work, "git", "push", "origin", "main")
	if err == nil {
		t.Fatalf("non-fast-forward push succeeded: %s", out)
	}
	if !strings.Contains(out, "non-fast-forward") {
		t.Fatalf("push did not report a non-fast-forward:\n%s", out)
	}
	if got := w.revParse(b.work, "HEAD"); got != z {
		t.Fatalf("HEAD = %s, want %s", got, z)
	}
	if out, err := w.run(b.work, "git", "cat-file", "-e", y+"^{commit}"); err != nil {
		t.Fatalf("advertised object not imported: %s", out)
	}
	if got := w.lsRemote("", "syncfolder::"+b.folder)["refs/heads/main"]; got != y {
		t.Fatalf("main = %s, want %s", got, y)
	}
}

// TestMissingObjectAbortsPush: when an advertised object is missing from the
// folder, the push fails before importing, instead of going unchecked.
func TestMissingObjectAbortsPush(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.git(a.work, "tag", "-a", "-m", "tag", "v1", x)
	w.git(a.work, "push", "origin", "v1")
	w.sync(a.folder, b.folder)
	b.init(w, sha1)

	// Let b's cache accept the tag without downloading it into b.
	w.git(b.work, "ls-remote", "origin")
	packs, err := filepath.Glob(filepath.Join(dataDir(t, b.folder), "objects", "pack", "*"))
	if err != nil || len(packs) == 0 {
		t.Fatalf("no packs to remove: %v", err)
	}
	for _, p := range packs {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	w.commit(b, "y")
	before := w.logTip(b)
	out, err := w.run(b.work, "git", "push", "origin", "main")
	if err == nil {
		t.Fatalf("push with a missing object succeeded: %s", out)
	}
	if !strings.Contains(out, "main: the objects of "+x[:7]+" have not synced yet") {
		t.Fatalf("push error does not name the unsynced ref:\n%s", out)
	}
	if strings.Count(out, lostHint) != 1 {
		t.Fatalf("push error lacks the hint for lost objects once:\n%s", out)
	}
	if w.logTip(b) != before {
		t.Fatal("failed push recorded an event")
	}
}

// folderSnapshot maps every file below dir to its content.
func folderSnapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	m := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, err := os.ReadFile(p)
			m[p] = string(b)
			return err
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// setupConflictRef returns c, which has a clone of a folder where a's older
// lost to b's concurrent newer and is shown as sync-conflict/<short idA>/<older>.
func setupConflictRef(t *testing.T, older, newer string) (w *world, c *machine, x, idA string) {
	t.Helper()
	w = newWorld(t)
	a, b, c := w.machine("a"), w.machine("b"), w.machine("c")
	a.init(w, sha1)
	w.pushCommit(a, "base")
	x = w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)
	w.git(a.work, "branch", older, x)
	w.git(a.work, "push", "origin", older)
	time.Sleep(1100 * time.Millisecond)
	w.git(b.work, "push", "origin", x+":refs/heads/"+newer)
	w.syncBoth(a.folder, b.folder)
	idA = w.id(a)
	w.sync(a.folder, c.folder)
	c.clone(w)
	refs := w.lsRemote("", "syncfolder::"+c.folder)
	if refs["refs/heads/"+newer] != x || refs[conflictRef(older, idA)] != x {
		t.Fatalf("unexpected clash view: %v", refs)
	}
	return w, c, x, idA
}

// TestVisibleClashRejected: like a server, a push is rejected when its name
// clashes with a shown ref; deleting the other ref in the same push is fine.
func TestVisibleClashRejected(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ old, clash string }{
		{"tmp/a", "tmp"},
		{"tmp", "tmp/a"},
		{"Topic", "topic"},
	} {
		t.Run(tc.old+" then "+tc.clash, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			a := w.machine("a")
			a.init(w, sha1)
			x := w.pushCommit(a, "x")
			w.git(a.work, "push", "origin", x+":refs/heads/"+tc.old)
			before, refs := w.logTip(a), w.lsRemote("", "syncfolder::"+a.folder)
			out, err := w.run(a.work, "git", "push", "--porcelain", "origin", x+":refs/heads/"+tc.clash)
			if err == nil {
				t.Fatalf("clashing push succeeded:\n%s", out)
			}
			if !strings.Contains(out, "'refs/heads/"+tc.old+"' exists") {
				t.Fatalf("push did not name the clash:\n%s", out)
			}
			if w.logTip(a) != before {
				t.Fatal("rejected push recorded an event")
			}
			if got := w.lsRemote("", "syncfolder::"+a.folder); !maps.Equal(got, refs) {
				t.Fatalf("refs = %v, want %v", got, refs)
			}
			w.git(a.work, "push", "origin", ":refs/heads/"+tc.old, x+":refs/heads/"+tc.clash)
			got := w.lsRemote("", "syncfolder::"+a.folder)
			if _, ok := got["refs/heads/"+tc.old]; ok || got["refs/heads/"+tc.clash] != x {
				t.Fatalf("delete and create in one push: %v", got)
			}
		})
	}
}

// TestPushToConflictOriginal: a push to the original name of a shown conflict
// ref still gets Git's non-fast-forward check, is rejected where it would
// hide the ref it clashes with, and can delete it.
func TestPushToConflictOriginal(t *testing.T) {
	t.Parallel()
	t.Run("D/F non-fast-forward", func(t *testing.T) {
		t.Parallel()
		w, c, x, idA := setupConflictRef(t, "feature", "feature/x")
		w.git(c.work, "checkout", "-q", "-b", "feature", x+"~1")
		w.commit(c, "w")
		before := w.logTip(c)
		out, err := w.run(c.work, "git", "push", "origin", "feature")
		if err == nil {
			t.Fatalf("non-fast-forward push to the original name succeeded: %s", out)
		}
		if !strings.Contains(out, "non-fast-forward") {
			t.Fatalf("push did not report a non-fast-forward:\n%s", out)
		}
		if w.logTip(c) != before {
			t.Fatal("rejected push recorded an event")
		}
		refs := w.lsRemote("", "syncfolder::"+c.folder)
		if refs["refs/heads/feature/x"] != x || refs[conflictRef("feature", idA)] != x {
			t.Fatalf("rejected push discarded an entry: %v", refs)
		}
	})
	for _, pair := range [][2]string{{"feature", "feature/x"}, {"Topic", "topic"}} {
		older, newer := pair[0], pair[1]
		t.Run(older+" fast-forward rejected", func(t *testing.T) {
			t.Parallel()
			w, c, x, idA := setupConflictRef(t, older, newer)
			w.git(c.work, "checkout", "-q", "-b", older, x)
			z := w.commit(c, "z")
			before, refs := w.logTip(c), w.lsRemote("", "syncfolder::"+c.folder)
			out, err := w.run(c.work, "git", "push", "origin", older)
			if err == nil || !strings.Contains(out, "'refs/heads/"+newer+"' exists") {
				t.Fatalf("push hiding %s was not rejected: %v\n%s", newer, err, out)
			}
			conflict := conflictRef(older, idA)
			out, err = w.run(c.work, "git", "push", "origin", z+":"+conflict)
			if err == nil || !strings.Contains(out, conflict+" has a sync-conflict part and accepts only deletes") {
				t.Fatalf("push to the conflict ref was not rejected: %v\n%s", err, out)
			}
			if w.logTip(c) != before {
				t.Fatal("rejected push recorded an event")
			}
			if got := w.lsRemote("", "syncfolder::"+c.folder); !maps.Equal(got, refs) {
				t.Fatalf("refs = %v, want %v", got, refs)
			}
			w.git(c.work, "push", "origin", ":refs/heads/"+older)
			refs = w.lsRemote("", "syncfolder::"+c.folder)
			if _, ok := refs[conflict]; ok || refs["refs/heads/"+newer] != x {
				t.Fatalf("deleting %s: %v", older, refs)
			}
		})
	}
	t.Run("case non-fast-forward", func(t *testing.T) {
		t.Parallel()
		w, c, x, idA := setupConflictRef(t, "Topic", "topic")
		w.git(c.work, "checkout", "-q", "-b", "Topic", x+"~1")
		w.commit(c, "w")
		before := w.logTip(c)
		out, err := w.run(c.work, "git", "push", "origin", "Topic")
		if err == nil {
			t.Fatalf("non-fast-forward push to the original name succeeded: %s", out)
		}
		if !strings.Contains(out, "non-fast-forward") {
			t.Fatalf("push did not report a non-fast-forward:\n%s", out)
		}
		if w.logTip(c) != before {
			t.Fatal("rejected push recorded an event")
		}
		refs := w.lsRemote("", "syncfolder::"+c.folder)
		if refs["refs/heads/topic"] != x || refs[conflictRef("Topic", idA)] != x {
			t.Fatalf("rejected push discarded an entry: %v", refs)
		}
	})
}

// TestHeadFallbackClone: when the view has no usable HEAD, a clone still
// checks out a shown branch.
func TestHeadFallbackClone(t *testing.T) {
	t.Parallel()
	clone := func(t *testing.T, w *world, a *machine) (stdout, stderr string, err error) {
		b := w.machine("b")
		w.sync(a.folder, b.folder)
		return w.runSplit(w.root, "git", "clone", "syncfolder::"+b.folder, b.work)
	}
	t.Run("object HEAD", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		a := w.machine("a")
		a.init(w, sha1)
		x := w.pushCommit(a, "x")
		w.replaceLog(a, "HEAD updated to "+x+"\nrefs/heads/main updated to "+x)
		_, stderr, err := clone(t, w, a)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(stderr, "nonexistent ref") {
			t.Fatalf("clone warns about a dangling HEAD:\n%s", stderr)
		}
		if got := w.revParse(filepath.Join(w.root, "b", "work"), "HEAD"); got != x {
			t.Fatalf("clone HEAD = %s, want %s", got, x)
		}
	})
	t.Run("deleted target", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		a := w.machine("a")
		a.init(w, sha1)
		x := w.pushCommit(a, "x")
		w.replaceLog(a, "HEAD updated to refs/heads/gone\nrefs/heads/main updated to "+x)
		_, stderr, err := clone(t, w, a)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(stderr, "nonexistent ref") {
			t.Fatalf("clone warns about a dangling HEAD:\n%s", stderr)
		}
		work := filepath.Join(w.root, "b", "work")
		if got := w.revParse(work, "HEAD"); got != x {
			t.Fatalf("clone HEAD = %s, want %s", got, x)
		}
		if got := strings.TrimSpace(w.git(work, "symbolic-ref", "HEAD")); got != "refs/heads/main" {
			t.Fatalf("clone HEAD symref = %q, want refs/heads/main", got)
		}
	})
	t.Run("no main", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		a := w.machine("a")
		a.init(w, sha1)
		x := w.commit(a, "x")
		w.git(a.work, "branch", "feature")
		w.git(a.work, "push", "origin", "feature")
		w.replaceLog(a, "refs/heads/feature updated to "+x)
		_, stderr, err := clone(t, w, a)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(stderr, "nonexistent ref") {
			t.Fatalf("clone warns about a dangling HEAD:\n%s", stderr)
		}
		work := filepath.Join(w.root, "b", "work")
		if got := w.revParse(work, "HEAD"); got != x {
			t.Fatalf("clone HEAD = %s, want %s", got, x)
		}
		if got := strings.TrimSpace(w.git(work, "symbolic-ref", "HEAD")); got != "refs/heads/feature" {
			t.Fatalf("clone HEAD symref = %q, want refs/heads/feature", got)
		}
	})
}

// TestPushFromSubdirectoryAndWorktree: the helper works from both locations.
// It passes on f705bef; it guards the new import path.
func TestPushFromSubdirectoryAndWorktree(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)

	sub := filepath.Join(b.work, "sub", "dir")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	y := w.commit(b, "y")
	w.git(sub, "push", "origin", "main")
	if got := w.lsRemote("", "syncfolder::"+b.folder)["refs/heads/main"]; got != y {
		t.Fatalf("main = %s, want %s", got, y)
	}

	wt := filepath.Join(w.root, "b", "wt")
	w.git(b.work, "worktree", "add", "-q", "-b", "wtbranch", wt)
	z := w.commit(&machine{name: "wt", work: wt, folder: b.folder}, "z")
	w.git(wt, "push", "origin", "wtbranch")
	if got := w.lsRemote("", "syncfolder::"+b.folder)["refs/heads/wtbranch"]; got != z {
		t.Fatalf("wtbranch = %s, want %s", got, z)
	}
}

// TestTreeFilterClonePush: a tree:0 partial clone can push.
// It passes on f705bef; it guards the new import path.
func TestTreeFilterClonePush(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	if err := os.MkdirAll(filepath.Dir(b.work), 0o755); err != nil {
		t.Fatal(err)
	}
	w.git(w.root, "clone", "--filter=tree:0", "syncfolder::"+b.folder, b.work)
	y := w.commit(b, "y")
	w.git(b.work, "push", "origin", "main")
	if got := w.lsRemote("", "syncfolder::"+b.folder)["refs/heads/main"]; got != y {
		t.Fatalf("main = %s, want %s", got, y)
	}
}

// TestImportIndexPackFailure: a failing index-pack aborts the push clearly and
// records nothing.
func TestImportIndexPackFailure(t *testing.T) {
	t.Parallel()
	w, _, b, _, _ := setupBehind(t)
	packDir := filepath.Join(b.work, ".git", "objects", "pack")
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(packDir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(packDir, 0o755)
	before := w.logTip(b)
	out, err := w.run(b.work, "git", "push", "origin", "main")
	if err == nil {
		t.Fatalf("push with a failing index-pack succeeded: %s", out)
	}
	for _, want := range []string{"importing objects for push", "index-pack"} {
		if !strings.Contains(out, want) {
			t.Fatalf("push error missing %q:\n%s", want, out)
		}
	}
	if w.logTip(b) != before {
		t.Fatal("failed import recorded an event")
	}
}

// lostHint follows the refs whose objects have not synced yet.
const lostHint = "if this persists once the sync tool is up to date, the objects are gone from the folder: " +
	"push from a checkout that has them, or restore their packs from the sync tool's version history"

// storePacks lists the pack file names in a folder replica's store.
func storePacks(t *testing.T, folder string) []string {
	t.Helper()
	dir := dataDirMaybe(folder)
	if dir == "" {
		return nil
	}
	names, err := filepath.Glob(filepath.Join(dir, "objects", "pack", "*.pack"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range names {
		names[i] = filepath.Base(names[i])
	}
	slices.Sort(names)
	return names
}

// storePackTiers returns the number of store packs per size tier.
func storePackTiers(t *testing.T, folder string) map[int]int {
	t.Helper()
	tiers := map[int]int{}
	dir := dataDirMaybe(folder)
	if dir == "" {
		return tiers
	}
	for _, name := range storePacks(t, folder) {
		info, err := os.Stat(filepath.Join(dir, "objects", "pack", name))
		if err != nil {
			t.Fatal(err)
		}
		tiers[(bits.Len64(uint64(info.Size()))-1)/3]++
	}
	return tiers
}

func storePackCount(t *testing.T, folder string) int { return len(storePacks(t, folder)) }

// ageStore backdates a folder replica's packs a year, well past the grace
// after which a pack may cover a deletion.
func ageStore(t *testing.T, folder string) {
	t.Helper()
	dir := dataDirMaybe(folder)
	if dir == "" {
		return
	}
	old := time.Now().AddDate(-1, 0, 0)
	for _, name := range storePacks(t, folder) {
		if err := os.Chtimes(filepath.Join(dir, "objects", "pack", name), old, old); err != nil {
			t.Fatal(err)
		}
	}
}

// checkStore fails unless the store has about eight packs per size tier and
// stays below Git's auto-pack limit; with the store aged before each push, a
// merge's inputs linger until the next run.
func checkStore(t *testing.T, folder, when string) {
	t.Helper()
	for tier, n := range storePackTiers(t, folder) {
		if n > 10 {
			t.Fatalf("%s: tier %d has %d packs", when, tier, n)
		}
	}
	if n := storePackCount(t, folder); n > 50 {
		t.Fatalf("%s: %d packs", when, n)
	}
}

// TestManyPushesKeepPacksSmall: each push combines packs, so many pushes leave
// few packs while a fresh clone still gets the whole history.
func TestManyPushesKeepPacksSmall(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	const pushes = 40
	var last string
	merged, deleted := false, false
	for i := range pushes {
		before := storePacks(t, a.folder)
		ageStore(t, a.folder)
		last = w.pushCommit(a, fmt.Sprintf("c%d", i))
		after := storePacks(t, a.folder)
		added := 0
		for _, name := range after {
			if !slices.Contains(before, name) {
				added++
			}
		}
		if added > 1 {
			merged = true
		}
		for _, name := range before {
			if !slices.Contains(after, name) {
				deleted = true
			}
		}
		checkStore(t, a.folder, fmt.Sprintf("after push %d", i+1))
	}
	if !merged || !deleted {
		t.Fatalf("pushes merged = %v, deleted = %v, want both", merged, deleted)
	}

	b := w.machine("b")
	w.sync(a.folder, b.folder)
	b.clone(w)
	if got := w.revParse(b.work, "HEAD"); got != last {
		t.Fatalf("clone HEAD = %s, want %s", got, last)
	}
	if got := strings.TrimSpace(w.git(b.work, "rev-list", "--count", "HEAD")); got != fmt.Sprint(pushes) {
		t.Fatalf("clone has %s commits, want %d", got, pushes)
	}

	// A later push still fetches into the existing checkout.
	ageStore(t, a.folder)
	next := w.pushCommit(a, "later")
	w.sync(a.folder, b.folder)
	w.git(b.work, "fetch", "origin")
	if got := w.revParse(b.work, "origin/main"); got != next {
		t.Fatalf("origin/main = %s, want %s", got, next)
	}
	checkStore(t, a.folder, "after a later push")
}

// TestAlternatingPushesKeepPacksSmall: two checkouts pushing in turn keep their
// stores small and still agree on the full history.
func TestAlternatingPushesKeepPacksSmall(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "base")
	w.sync(a.folder, b.folder)
	b.clone(w)

	const rounds = 10
	for i := range rounds {
		ageStore(t, a.folder)
		w.pushCommit(a, fmt.Sprintf("a%d", i))
		checkStore(t, a.folder, fmt.Sprintf("after a's push %d", i+1))
		w.sync(a.folder, b.folder)
		w.git(b.work, "fetch", "origin")
		w.git(b.work, "merge", "--ff-only", "origin/main")

		ageStore(t, b.folder)
		w.pushCommit(b, fmt.Sprintf("b%d", i))
		checkStore(t, b.folder, fmt.Sprintf("after b's push %d", i+1))
		w.sync(b.folder, a.folder)
		w.git(a.work, "fetch", "origin")
		w.git(a.work, "merge", "--ff-only", "origin/main")
	}

	mainA, mainB := w.revParse(a.work, "origin/main"), w.revParse(b.work, "origin/main")
	if mainA != mainB {
		t.Fatalf("checkouts disagree on main: %s vs %s", mainA, mainB)
	}
	c := w.machine("c")
	w.sync(a.folder, c.folder)
	c.clone(w)
	if got := w.revParse(c.work, "HEAD"); got != mainA {
		t.Fatalf("clone HEAD = %s, want %s", got, mainA)
	}
	if got := strings.TrimSpace(w.git(c.work, "rev-list", "--count", "HEAD")); got != fmt.Sprint(1+2*rounds) {
		t.Fatalf("clone has %s commits, want %d", got, 1+2*rounds)
	}
}

// TestCheckoutPackDeletionBeforeMergedPack: a checkout combines its record
// packs too, so a peer may see their deletions before the merged pack; it keeps
// its cached state until the pack arrives.
func TestCheckoutPackDeletionBeforeMergedPack(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	b.init(w, sha1)
	w.pushCommit(a, "base")
	id := w.id(a)
	w.sync(a.folder, b.folder)
	w.git(b.work, "fetch", "origin")

	var last string
	const pushes = 24
	for i := range pushes {
		last = w.pushCommit(a, fmt.Sprintf("c%d", i))
		if i == 7 {
			w.sync(a.folder, b.folder)
			w.git(b.work, "fetch", "origin")
		}
	}
	beforeMain := w.revParse(b.work, "origin/main")

	packs := func(folder string) []string {
		names, err := filepath.Glob(filepath.Join(dataPath(t, folder, id+".git"), "objects", "pack", "*.pack"))
		if err != nil {
			t.Fatal(err)
		}
		for i := range names {
			names[i] = filepath.Base(names[i])
		}
		return names
	}
	aPacks := packs(a.folder)
	var deleted []string
	for _, name := range packs(b.folder) {
		if !slices.Contains(aPacks, name) {
			deleted = append(deleted, name)
		}
	}
	if len(deleted) == 0 {
		t.Fatal("A deleted no record pack that B still has")
	}

	// Deliver the deletions and A's logs, but no objects at all.
	syncDeletions(t, a.folder, b.folder)
	syncTree(t, a.folder, b.folder, func(rel string) bool {
		return !strings.Contains(rel, "/objects/")
	}, nil)
	_, stderr, err := w.gitSplit(b.work, "fetch", "origin")
	if err != nil {
		if !strings.Contains(stderr, "have not synced yet") {
			t.Fatalf("fetch after record deletions: %v\n%s", err, stderr)
		}
	} else {
		switch got := w.revParse(b.work, "origin/main"); got {
		case beforeMain:
		case last:
			for line := range strings.Lines(w.git(b.work, "rev-list", "--objects", "--missing=print", last)) {
				if strings.HasPrefix(line, "?") {
					t.Fatalf("fetch succeeded with a missing object: %s", line)
				}
			}
		default:
			t.Fatalf("origin/main = %s, want %s or %s", got, beforeMain, last)
		}
	}

	// The full sync repairs the record and the history.
	w.sync(a.folder, b.folder)
	w.git(b.work, "fetch", "origin")
	if got := w.revParse(b.work, "origin/main"); got != last {
		t.Fatalf("origin/main = %s, want %s", got, last)
	}
	if got := strings.TrimSpace(w.git(b.work, "rev-list", "--count", "origin/main")); got != fmt.Sprint(pushes+1) {
		t.Fatalf("origin/main has %s commits, want %d", got, pushes+1)
	}
}

// TestPushRestoresLostPacks: packs lost after the cache accepted their push
// records, as when merge inputs are deleted and the merged pack never uploads,
// come back with the next push of any checkout that has their objects.
func TestPushRestoresLostPacks(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	var lost []string
	var tip string
	for i := range 3 {
		before := storePacks(t, a.folder)
		tip = w.pushCommit(a, fmt.Sprintf("c%d", i))
		for _, name := range storePacks(t, a.folder) {
			if i > 0 && !slices.Contains(before, name) {
				lost = append(lost, name)
			}
		}
	}
	if len(lost) != 2 {
		t.Fatalf("new packs of the last two pushes = %v, want two", lost)
	}
	w.sync(a.folder, b.folder)
	b.clone(w)
	// Everywhere, the tip and the history below it are gone; the first commit stays.
	removeStorePacks(t, a.folder, lost)
	removeStorePacks(t, b.folder, lost)

	// B, which fetched everything, repairs the folder with a push of nothing new.
	_, stderr, err := w.gitSplit(b.work, "push", "origin", "main")
	if err != nil {
		t.Fatalf("push after losing packs: %v\n%s", err, stderr)
	}
	if !strings.Contains(stderr, "restored") {
		t.Fatalf("push did not report the repair:\n%s", stderr)
	}
	w.sync(b.folder, a.folder)
	repo := dataPath(w.t, a.folder, w.id(a)+".git")
	if out := w.git("", "--git-dir="+repo, "rev-list", "--objects", "--missing=print", tip); strings.Contains(out, "?") {
		t.Fatalf("store still lacks objects:\n%s", out)
	}
	c := w.machine("c")
	w.sync(a.folder, c.folder)
	c.clone(w)
	if got := strings.TrimSpace(w.git(c.work, "rev-list", "--count", "HEAD")); got != "3" {
		t.Fatalf("clone has %s commits, want 3", got)
	}
}

// removeStorePacks deletes the named packs from a folder replica's store.
func removeStorePacks(t *testing.T, folder string, names []string) {
	t.Helper()
	dir := dataDirMaybe(folder)
	if dir == "" {
		return
	}
	for _, name := range names {
		base := filepath.Join(dir, "objects", "pack", strings.TrimSuffix(name, ".pack"))
		for _, ext := range []string{".idx", ".rev", ".pack"} {
			if err := os.Remove(base + ext); err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
		}
	}
}

// storeHas reports whether a folder replica's store holds the object.
func (w *world) storeHas(m *machine, folder, oid string) bool {
	dir := dataDirMaybe(folder)
	if dir == "" {
		return false
	}
	_, err := w.run("", "git", "--git-dir="+filepath.Join(dir, w.id(m)+".git"), "cat-file", "-e", oid)
	return err == nil
}

// TestPushDoesNotUploadUnsyncedObjects: objects of a push record the cache
// has not accepted yet are still syncing, not lost, so a push does not upload
// them even when its repo has them, nor while it repairs a real loss.
func TestPushDoesNotUploadUnsyncedObjects(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)
	accepted := storePacks(t, b.folder)
	y := w.pushCommit(a, "y")
	// B gets A's record but not its pack, and y from A directly.
	syncTree(t, a.folder, b.folder, func(rel string) bool { return !strings.Contains(rel, "/objects/") }, nil)
	w.git(b.work, "fetch", "-q", a.work, "main")

	w.git(b.work, "checkout", "-q", "-b", "other")
	w.commit(b, "z")
	_, stderr, err := w.gitSplit(b.work, "push", "origin", "other")
	if err != nil {
		t.Fatalf("push: %v\n%s", err, stderr)
	}
	if strings.Contains(stderr, "restored") || w.storeHas(b, b.folder, y) {
		t.Fatalf("push uploaded %s, which was only syncing:\n%s", y[:7], stderr)
	}

	// A real loss of x is repaired without y.
	removeStorePacks(t, b.folder, accepted)
	w.commit(b, "z2")
	_, stderr, err = w.gitSplit(b.work, "push", "origin", "other")
	if err != nil {
		t.Fatalf("push: %v\n%s", err, stderr)
	}
	if !strings.Contains(stderr, "restored") || !w.storeHas(b, b.folder, x) {
		t.Fatalf("push did not restore %s:\n%s", x[:7], stderr)
	}
	if w.storeHas(b, b.folder, y) {
		t.Fatalf("the repair uploaded %s, which was only syncing", y[:7])
	}
}

// TestFetchOfLostHistoryFails: a fetch that fails on history lost below a
// present tip fails in the transfer; only missing kept values warn, so fetches
// stay cheap.
func TestFetchOfLostHistoryFails(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)
	before := storePacks(t, a.folder)
	w.pushCommit(a, "y")
	var lost []string
	for _, name := range storePacks(t, a.folder) {
		if !slices.Contains(before, name) {
			lost = append(lost, name)
		}
	}
	w.pushCommit(a, "z")
	w.sync(a.folder, b.folder)
	w.git(b.work, "ls-remote", "origin") // B accepts y and z without fetching them.
	removeStorePacks(t, b.folder, lost)

	_, stderr, err := w.gitSplit(b.work, "fetch", "origin")
	if err == nil {
		t.Fatalf("fetch succeeded with y lost:\n%s", stderr)
	}
	if !strings.Contains(stderr, "upload-pack") || strings.Contains(stderr, ": the objects of ") {
		t.Fatalf("fetch did not fail in the transfer:\n%s", stderr)
	}
	if strings.Contains(stderr, "objects of earlier pushes have not synced yet") || strings.Contains(stderr, lostHint) {
		t.Fatalf("fetch walked below the present tip to warn:\n%s", stderr)
	}
}

// TestPushRestoresCommitBelowValues: a lost commit that is no pushed value,
// below values still present, is found by the history walk and restored.
func TestPushRestoresCommitBelowValues(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	y1 := w.commit(a, "y1")
	y2 := w.pushCommit(a, "y2")
	w.sync(a.folder, b.folder)
	b.clone(w)

	// Replace the store's packs with one that lacks only y1.
	old := storePacks(t, b.folder)
	w.git(b.work, "rev-parse", "--verify", y1) // B has y1 to restore it.
	script := fmt.Sprintf("git rev-list --objects --no-object-names %s | grep -v %s | git pack-objects -q %s",
		y2, y1, filepath.Join(dataDir(w.t, b.folder), "objects", "pack", "pack"))
	if out, err := w.run(b.work, "sh", "-c", script); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	removeStorePacks(t, b.folder, old)
	if w.storeHas(a, b.folder, y1) || !w.storeHas(a, b.folder, y2) {
		t.Fatal("the store should hold y2 but not y1")
	}

	_, stderr, err := w.gitSplit(b.work, "push", "origin", "main")
	if err != nil {
		t.Fatalf("push: %v\n%s", err, stderr)
	}
	if !strings.Contains(stderr, "restored 1 lost object(s)") || !w.storeHas(a, b.folder, y1) {
		t.Fatalf("push did not restore %s:\n%s", y1[:7], stderr)
	}
}

// TestValueLostForGoodBlocksOnlyItself: a replaced value that no checkout has
// any more does not block later pushes or their acceptance elsewhere.
func TestValueLostForGoodBlocksOnlyItself(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	lost := storePacks(t, a.folder)
	x := w.revParse(a.work, "HEAD")
	w.git(a.work, "commit", "-q", "--amend", "-m", "x2")
	w.git(a.work, "push", "-q", "-f", "origin", "main")
	w.sync(a.folder, b.folder)
	b.clone(w)

	// x goes everywhere; the objects x2 shares with it stay in A's repo.
	w.git(a.work, "reflog", "expire", "--expire=now", "--all")
	w.git(a.work, "gc", "-q", "--prune=now")
	if _, err := w.run(a.work, "git", "cat-file", "-e", x); err == nil {
		t.Fatal("A still has x")
	}
	removeStorePacks(t, a.folder, lost)
	removeStorePacks(t, b.folder, lost)

	y := w.pushCommit(a, "y")
	w.sync(a.folder, b.folder)
	w.git(b.work, "fetch", "-q", "origin")
	if got := w.revParse(b.work, "origin/main"); got != y {
		t.Fatalf("origin/main = %s, want %s", got, y)
	}
}

// TestPushRestoresWhatItHas: a push restores the lost objects its repo has;
// the others stay missing and keep the hint.
func TestPushRestoresWhatItHas(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)
	w.git(a.work, "checkout", "-q", "-b", "side")
	y := w.commit(a, "y")
	w.git(a.work, "push", "-q", "origin", "side")
	w.sync(a.folder, b.folder)
	w.git(b.work, "ls-remote", "origin") // B accepts y's record without fetching y.

	removeStorePacks(t, b.folder, storePacks(t, b.folder))
	_, stderr, err := w.gitSplit(b.work, "push", "origin", "main")
	if err == nil {
		t.Fatalf("push succeeded with %s lost:\n%s", y[:7], stderr)
	}
	if !strings.Contains(stderr, "restored") || !w.storeHas(b, b.folder, x) {
		t.Fatalf("push did not restore %s:\n%s", x[:7], stderr)
	}
	if !strings.Contains(stderr, "side: the objects of "+y[:7]+" have not synced yet") || !strings.Contains(stderr, lostHint) {
		t.Fatalf("push does not report %s as missing with the hint:\n%s", y[:7], stderr)
	}
}

// TestDeletionBeforeMergedPack delivers a peer's pack deletions before the
// merged pack that holds those objects, then the rest.
func TestDeletionBeforeMergedPack(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	w.pushCommit(a, "base")
	b := w.machine("b")
	w.sync(a.folder, b.folder)
	b.clone(w)

	// Push until compaction deletes packs that B still has. B syncs and
	// fetches once in the middle, so it keeps packs that A later merges and
	// deletes, among them the objects of the push B last accepted.
	var last string
	const pushes = 24
	for i := range pushes {
		ageStore(t, a.folder)
		last = w.pushCommit(a, fmt.Sprintf("c%d", i))
		if i == 7 {
			w.sync(a.folder, b.folder)
			w.git(b.work, "fetch", "origin")
		}
	}
	aPacks := storePacks(t, a.folder)
	var deleted []string
	for _, name := range storePacks(t, b.folder) {
		if !slices.Contains(aPacks, name) {
			deleted = append(deleted, name)
		}
	}
	if len(deleted) == 0 {
		t.Fatal("A deleted no pack that B still has")
	}

	// Deliver the deletions and A's log, but not the new packs.
	beforeMain := w.revParse(b.work, "origin/main")
	syncDeletions(t, a.folder, b.folder)
	syncTree(t, a.folder, b.folder, func(rel string) bool {
		return !strings.Contains(rel, "objects/pack/")
	}, nil)
	_, stderr, err := w.gitSplit(b.work, "fetch", "origin")
	if err != nil {
		if !strings.Contains(stderr, "have not synced yet") {
			t.Fatalf("fetch after deletions: %v\n%s", err, stderr)
		}
	} else {
		switch got := w.revParse(b.work, "origin/main"); got {
		case beforeMain:
		case last:
			for line := range strings.Lines(w.git(b.work, "rev-list", "--objects", "--missing=print", last)) {
				if strings.HasPrefix(line, "?") {
					t.Fatalf("fetch succeeded with a missing object: %s", line)
				}
			}
		default:
			t.Fatalf("origin/main = %s, want %s or %s", got, beforeMain, last)
		}
	}

	// The full sync repairs any missing objects.
	w.sync(a.folder, b.folder)
	w.git(b.work, "fetch", "origin")
	if got := w.revParse(b.work, "origin/main"); got != last {
		t.Fatalf("origin/main = %s, want %s", got, last)
	}
	if got := strings.TrimSpace(w.git(b.work, "rev-list", "--count", "origin/main")); got != fmt.Sprint(pushes+1) {
		t.Fatalf("origin/main has %s commits, want %d", got, pushes+1)
	}
	w.git(b.work, "fsck", "--no-progress")
}
