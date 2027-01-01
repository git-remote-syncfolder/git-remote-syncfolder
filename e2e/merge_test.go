package e2e_test

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// automerge is the setting under test.
const automerge = "syncfolder.automerge=true"

// automergeMachines returns checkouts with automerge set that share the commit
// base, which holds files and their contents.
func (w *world) automergeMachines(format objFormat, files map[string]string, names ...string) []*machine {
	w.t.Helper()
	var ms []*machine
	for _, name := range names {
		m := w.machine(name)
		if len(ms) == 0 {
			m.init(w, format)
			for path, content := range files {
				w.write(filepath.Join(m.work, path), content)
			}
			w.pushCommit(m, "base")
		} else {
			w.sync(ms[0].folder, m.folder)
			m.clone(w)
		}
		w.git(m.work, "config", "syncfolder.automerge", "true")
		ms = append(ms, m)
	}
	return ms
}

// syncAll delivers each checkout's own repo and all new files to the others.
func (w *world) syncAll(ms ...*machine) {
	for _, src := range ms {
		own := w.id(src) + ".git"
		for _, dst := range ms {
			syncTree(w.t, src.folder, dst.folder, func(rel string) bool {
				_, err := os.Stat(filepath.Join(dst.folder, rel))
				return err != nil || strings.Contains(rel, own)
			}, nil)
		}
	}
}

// nextSecond waits until a push gets a later date than the ones before.
func nextSecond() { time.Sleep(1100 * time.Millisecond) }

// files lists the files of rev in m's checkout.
func (w *world) files(m *machine, rev string) []string {
	return strings.Fields(w.git(m.work, "ls-tree", "-r", "--name-only", rev))
}

// folderState maps each path in a folder to its size and modification time.
func folderState(t *testing.T, root string) map[string]string {
	t.Helper()
	state := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err == nil {
			state[path] = info.ModTime().String() + " " + info.Mode().String()
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// TestAutomerge: every checkout sees the same merge of diverged pushes without
// writing to the folder, and an ordinary push on top of it settles the branch.
func TestAutomerge(t *testing.T) {
	for _, format := range []objFormat{sha1, sha256} {
		t.Run(string(format), func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			ms := w.automergeMachines(format, nil, "a", "b")
			a, b := ms[0], ms[1]
			x, y := w.pushCommit(a, "x"), w.pushCommit(b, "y")
			w.syncAll(a, b)

			before := folderState(t, a.folder)
			for range 2 {
				w.git(a.work, "pull", "--ff-only", "origin", "main")
			}
			refs := parseRefs(w.git("", "-c", automerge, "ls-remote", "syncfolder::"+a.folder))
			status := w.direct(a, "--status")
			w.direct(a, "--log", "--all")
			if after := folderState(t, a.folder); !maps.Equal(before, after) {
				t.Fatalf("reading changed the folder:\n%v\n%v", before, after)
			}
			w.git(b.work, "pull", "--ff-only", "origin", "main")

			merge := w.revParse(a.work, "HEAD")
			if got := w.revParse(b.work, "HEAD"); got != merge {
				t.Fatalf("checkouts see different merges: %s, %s", merge, got)
			}
			assertNoConflict(t, refs)
			if refs["refs/heads/main"] != merge || refs["HEAD"] != merge {
				t.Fatalf("ls-remote %v, want main and HEAD at %s", refs, merge)
			}
			parents := strings.Fields(w.git(a.work, "log", "-1", "--format=%P"))
			slices.Sort(parents)
			if want := slices.Sorted(slices.Values([]string{x, y})); !slices.Equal(parents, want) {
				t.Fatalf("parents %v, want %v", parents, want)
			}
			if got := w.files(a, "HEAD"); !slices.Equal(got, []string{"base.txt", "x.txt", "y.txt"}) {
				t.Fatalf("merged files %v", got)
			}
			for _, want := range []string{"main  " + merge[:7], "merges diverged pushes", x[:7], y[:7]} {
				if !strings.Contains(status, want) {
					t.Fatalf("status lacks %q:\n%s", want, status)
				}
			}
			// Without the setting, the pushes stay apart.
			if plain := mainFamily(w.lsRemote("", "syncfolder::"+a.folder)); len(plain) != 2 || plain["refs/heads/main"] == merge {
				t.Fatalf("view without automerge: %v", plain)
			}

			w.direct(a, "--gc", "--expire=now")
			w.direct(a, "--cleanup-assume-uploads-done")
			if got := w.direct(a, "--status"); !strings.Contains(got, "merges diverged pushes") {
				t.Fatalf("status after gc:\n%s", got)
			}

			z := w.pushCommit(b, "z")
			w.syncAll(a, b)
			w.git(a.work, "pull", "--ff-only", "origin", "main")
			if got := w.revParse(a.work, "HEAD"); got != z {
				t.Fatalf("after a push on the merge, main is %s, want %s", got, z)
			}
			// The merge itself is in the folder now.
			c := w.machine("c")
			w.sync(a.folder, c.folder)
			c.clone(w)
			assertNoConflict(t, w.lsRemote("", "syncfolder::"+c.folder))
			w.git(c.work, "fsck", "--full")
			w.git(c.work, "cat-file", "-e", merge)
		})
	}
}

// direct runs a direct command of the helper in m's checkout.
func (w *world) direct(m *machine, args ...string) string {
	w.t.Helper()
	out, err := w.run(m.work, "git-remote-syncfolder", args...)
	if err != nil {
		w.t.Fatal(err)
	}
	return out
}

// TestAutomergeKeepsConflicts: a push that does not merge stays a conflict
// ref, while the others merge.
func TestAutomergeKeepsConflicts(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ms := w.automergeMachines(sha1, nil, "a", "b", "c")
	a, b, c := ms[0], ms[1], ms[2]
	w.write(filepath.Join(a.work, "f"), "a\n")
	x := w.pushCommit(a, "x")
	nextSecond()
	w.write(filepath.Join(b.work, "f"), "b\n")
	y := w.pushCommit(b, "y")
	w.syncAll(a, b)
	conflict := conflictRef("main", w.id(a))
	refs := w.lsRemote(b.work, "origin")
	if refs["refs/heads/main"] != y || refs[conflict] != x {
		t.Fatalf("conflicting pushes: %v", refs)
	}

	nextSecond()
	z := w.pushCommit(c, "z")
	w.syncAll(a, b, c)
	out := w.git(a.work, "fetch", "origin")
	if want := "main merges diverged pushes: " + z[:7]; !strings.Contains(out, want) {
		t.Fatalf("fetch lacks %q:\n%s", want, out)
	}
	w.git(b.work, "pull", "--ff-only", "origin", "main")
	if got := w.git(b.work, "log", "-1", "--format=%P"); strings.TrimSpace(got) != z+" "+y {
		t.Fatalf("parents %q, want %s %s", got, z, y)
	}
	if refs := w.lsRemote(b.work, "origin"); refs[conflict] != x || len(mainFamily(refs)) != 2 {
		t.Fatalf("the conflict is gone: %v", refs)
	}

	// Pushing on top keeps the conflict too.
	w.pushCommit(b, "more")
	if refs := w.lsRemote(b.work, "origin"); refs[conflict] != x || len(mainFamily(refs)) != 2 {
		t.Fatalf("a push dropped the conflict: %v", refs)
	}
}

// TestAutomergeExtends: a later push that saw none of the merged ones extends
// the merge others already pulled.
func TestAutomergeExtends(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ms := w.automergeMachines(sha1, nil, "a", "b", "c")
	a, b, c := ms[0], ms[1], ms[2]
	w.pushCommit(a, "x")
	w.pushCommit(b, "y")
	w.syncAll(a, b)
	w.git(a.work, "pull", "--ff-only", "origin", "main")
	nextSecond()
	w.pushCommit(c, "z")
	w.syncAll(a, b, c)
	w.git(a.work, "pull", "--ff-only", "origin", "main")
	if got := w.files(a, "HEAD"); !slices.Equal(got, []string{"base.txt", "x.txt", "y.txt", "z.txt"}) {
		t.Fatalf("merged files %v", got)
	}
}

// TestAutomergeReplacesAll: a force push or a delete of a merged branch also
// drops the pushes it merged, instead of showing them again.
func TestAutomergeReplacesAll(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ms := w.automergeMachines(sha1, nil, "a", "b")
	a, b := ms[0], ms[1]
	base := w.revParse(a.work, "HEAD")
	w.pushCommit(a, "x")
	w.pushCommit(b, "y")
	w.syncAll(a, b)

	// Third checkouts, as a push always replaces the pusher's own entries.
	for name, tc := range map[string]struct {
		args []string
		want map[string]string
	}{
		"c": {[]string{"push", "origin", ":main"}, map[string]string{}},
		"d": {[]string{"push", "--force-with-lease", "origin", base + ":main"}, map[string]string{"refs/heads/main": base}},
	} {
		m := w.machine(name)
		w.sync(a.folder, m.folder)
		w.git(w.root, "clone", "-c", automerge, "syncfolder::"+m.folder, m.work)
		w.git(m.work, tc.args...)
		if refs := mainFamily(w.lsRemote(m.work, "origin")); !maps.Equal(refs, tc.want) {
			t.Fatalf("after %v: %v, want %v", tc.args, refs, tc.want)
		}
	}
}

// TestAutomergeRevivesNoUnseenCommit: the same if the other checkout got the
// dropped commit from another branch, so that the logs do not connect them.
func TestAutomergeRevivesNoUnseenCommit(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ms := w.automergeMachines(sha1, nil, "a", "b")
	a, b := ms[0], ms[1]
	base := w.revParse(a.work, "HEAD")
	w.commit(a, "dropped")
	w.git(a.work, "push", "origin", "HEAD:topic")
	w.syncAll(a, b)
	w.git(b.work, "pull", "--ff-only", "origin", "topic")
	w.commit(b, "y")
	w.git(b.work, "push", "origin", "HEAD:dev")
	w.git(a.work, "push", "origin", "HEAD:dev")
	w.git(a.work, "reset", "--hard", base)
	w.git(a.work, "push", "--force", "origin", "HEAD:dev")
	w.commit(a, "x")
	w.git(a.work, "push", "origin", "HEAD:dev")
	w.syncAll(a, b)
	if n := conflictsOf(w.lsRemote(a.work, "origin"), "dev"); n != 1 {
		t.Fatalf("%d conflict refs of dev, want 1", n)
	}
}

// TestAutomergeDuplicate: a commit pushed twice, before and after another
// push, counts as the newer one, whose attributes decide.
func TestAutomergeDuplicate(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	lines := strings.Repeat("line\n", 9)
	ms := w.automergeMachines(sha1, map[string]string{"data": "1\n" + lines + "2\n"}, "a", "b", "c")
	a, b, c := ms[0], ms[1], ms[2]
	w.write(filepath.Join(b.work, "data"), "1\n"+lines+"two\n")
	w.write(filepath.Join(b.work, ".gitattributes"), "data -merge\n")
	y := w.pushCommit(b, "y")
	nextSecond()
	w.write(filepath.Join(a.work, "data"), "one\n"+lines+"2\n")
	x := w.pushCommit(a, "x")
	nextSecond()
	w.git(c.work, "pull", "--ff-only", b.work, "main")
	w.git(c.work, "push", "origin", "HEAD:main")
	w.syncAll(a, b, c)
	want := map[string]string{"refs/heads/main": y, conflictRef("main", w.id(a)): x}
	if refs := mainFamily(w.lsRemote(a.work, "origin")); !maps.Equal(refs, want) {
		t.Fatalf("refs %v, want %v", refs, want)
	}
}

// TestAutomergeFailedUpdate: if the cache cannot store the new view, a fetch
// still gets the old merge, and a partial clone the objects only it has.
func TestAutomergeFailedUpdate(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ms := w.automergeMachines(sha1, nil, "a", "b")
	a, b := ms[0], ms[1]
	w.pushCommit(a, "x")
	w.pushCommit(b, "y")
	w.syncAll(a, b)
	c := w.machine("c")
	w.sync(a.folder, c.folder)
	w.git(w.root, "clone", "--no-checkout", "--filter=tree:0", "syncfolder::"+c.folder, c.work)
	merge := parseRefs(w.git(c.work, "-c", automerge, "ls-remote", "origin"))["refs/heads/main"]
	lock := filepath.Join(c.work, ".git", "syncfolder", w.id(c), "refs", "heads", "main.lock")
	w.write(lock, "")
	w.git(c.work, "fetch", "origin")
	if got := w.revParse(c.work, "origin/main"); got != merge {
		t.Fatalf("fetched %s, want %s", got, merge)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	w.git(c.work, "fetch", "origin")
	if got := w.revParse(c.work, "origin/main"); got == merge {
		t.Fatal("still shows the merge")
	}
	// Git would have to fetch a missing tree, but no one has it any more.
	w.git(c.work, "ls-tree", merge)
}

// TestAutomergeError: an error other than a conflict, here unrelated
// histories, leaves the whole branch unmerged.
func TestAutomergeError(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ms := w.automergeMachines(sha1, nil, "a", "b", "c")
	w.git(ms[0].work, "checkout", "--orphan", "new")
	for _, m := range ms {
		w.commit(m, "by-"+m.name)
		w.git(m.work, "push", "origin", "HEAD:dev")
		nextSecond()
	}
	w.syncAll(ms...)
	out := w.git(ms[0].work, "fetch", "origin")
	if !strings.Contains(out, "cannot merge the diverged pushes of dev") {
		t.Fatalf("no warning:\n%s", out)
	}
	if n := conflictsOf(w.lsRemote(ms[0].work, "origin"), "dev"); n != 2 {
		t.Fatalf("%d conflict refs of dev, want 2", n)
	}
}

// conflictsOf counts the conflict refs of branch.
func conflictsOf(refs map[string]string, branch string) int {
	n := 0
	for ref := range refs {
		if strings.HasSuffix(ref, "/"+branch) && isConflictRef(ref) {
			n++
		}
	}
	return n
}

// TestAutomergeRevivesNothing: a push based on commits that a force push
// dropped is not merged, or they would come back.
func TestAutomergeRevivesNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ms := w.automergeMachines(sha1, nil, "a", "b")
	a, b := ms[0], ms[1]
	base := w.revParse(a.work, "HEAD")
	w.pushCommit(a, "dropped")
	w.syncAll(a, b)
	w.git(b.work, "pull", "--ff-only", "origin", "main")
	w.git(a.work, "reset", "--hard", base)
	w.commit(a, "x")
	w.pushCommit(b, "y")
	nextSecond()
	w.git(a.work, "push", "--force", "origin", "main")
	for range 2 {
		w.syncAll(a, b)
		if refs := mainFamily(w.lsRemote(b.work, "origin")); len(refs) != 2 {
			t.Fatalf("merged a push on dropped commits: %v", refs)
		}
		// The same once an ordinary push replaced the forced one.
		w.git(a.work, "commit", "--allow-empty", "-m", "on top")
		w.git(a.work, "push", "origin", "main")
	}
}

// TestAutomergeAttributes: changes to one file merge as Git does it, unless its
// attributes forbid that.
func TestAutomergeAttributes(t *testing.T) {
	lines := strings.Repeat("line\n", 9)
	for name, tc := range map[string]struct {
		attributes string
		refs       int
	}{"text": {"", 1}, "no merge": {"data -merge\n", 2}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			// The user's own attributes must not matter.
			w.write(filepath.Join(w.root, ".config", "git", "attributes"), "data -merge\n")
			ms := w.automergeMachines(sha1, map[string]string{"data": "1\n" + lines + "2\n", ".gitattributes": tc.attributes}, "a", "b")
			a, b := ms[0], ms[1]
			w.write(filepath.Join(a.work, "data"), "one\n"+lines+"2\n")
			w.pushCommit(a, "x")
			w.write(filepath.Join(b.work, "data"), "1\n"+lines+"two\n")
			w.pushCommit(b, "y")
			w.syncAll(a, b)
			w.git(a.work, "fetch", "origin")
			if refs := mainFamily(w.lsRemote(a.work, "origin")); len(refs) != tc.refs {
				t.Fatalf("refs %v, want %d", refs, tc.refs)
			}
			if got := w.git(a.work, "show", "origin/main:data"); tc.refs == 1 && got != "one\n"+lines+"two\n" {
				t.Fatalf("merged data %q", got)
			}
		})
	}
}

// TestAutomergeWaitsForPack: a checkout that computed a merge itself still
// waits for the pack of a push that publishes it.
func TestAutomergeWaitsForPack(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ms := w.automergeMachines(sha1, nil, "a", "b")
	a, b := ms[0], ms[1]
	w.pushCommit(a, "x")
	w.pushCommit(b, "y")
	w.syncAll(a, b)
	w.git(a.work, "pull", "--ff-only", "origin", "main")
	w.git(b.work, "pull", "--ff-only", "origin", "main")
	w.git(b.work, "push", "origin", "main:release")
	syncTree(t, b.folder, a.folder, func(rel string) bool {
		return !strings.Contains(rel, "/objects/pack/") || strings.Contains(rel, ".git/")
	}, nil)
	if got, ok := w.lsRemote(a.work, "origin")["refs/heads/release"]; ok {
		t.Fatalf("release shown at %s without its pack", got)
	}
	w.syncAll(a, b)
	if got := w.lsRemote(a.work, "origin")["refs/heads/release"]; got != w.revParse(b.work, "HEAD") {
		t.Fatalf("release = %q after its pack arrived", got)
	}
}

// TestAutomergePartialClone: a partial clone gets all objects of a merge,
// which nobody may be able to send later.
func TestAutomergePartialClone(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ms := w.automergeMachines(sha1, nil, "a", "b")
	a, b := ms[0], ms[1]
	w.pushCommit(a, "x")
	w.pushCommit(b, "y")
	w.syncAll(a, b)
	c := w.machine("c")
	w.sync(a.folder, c.folder)
	w.git(w.root, "clone", "--no-checkout", "--filter=tree:0", "-c", automerge, "syncfolder::"+c.folder, c.work)
	if out := w.git(c.work, "rev-list", "--objects", "--missing=print", "origin/main"); strings.Contains(out, "?") {
		t.Fatalf("missing objects:\n%s", out)
	}
}
