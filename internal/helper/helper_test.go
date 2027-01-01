package helper

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/eventlog"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/folder"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/object"
)

func testRef(t *testing.T, ref string) eventlog.RefName {
	t.Helper()
	r, err := eventlog.ParseRef(ref)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func testValue(t *testing.T, v string) eventlog.Value {
	t.Helper()
	value, err := eventlog.ParseValue(v, "sha1")
	if err != nil {
		t.Fatal(err)
	}
	return value
}

// isolate gives the test its own directory; TestMain isolates the Git config.
func isolate(t *testing.T) string { return t.TempDir() }

// gitIn runs git in dir with the user's config, failing the test on error.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "GIT_DIR=") })
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, stderr.String())
	}
	return strings.TrimSpace(string(out))
}

// dataFolder resolves root to this version's folder.
func dataFolder(t *testing.T, root string) folder.Folder {
	t.Helper()
	f, err := folder.Resolve(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// checkout is a working repo with the remote origin on a folder.
type checkout struct {
	t           *testing.T
	dir, folder string
	stderr      io.Writer // where its sessions warn; nil is os.Stderr
}

func newCheckout(t *testing.T, dir, folder string, initArgs ...string) checkout {
	gitIn(t, filepath.Dir(dir), append(append([]string{"init", "-q"}, initArgs...), dir)...)
	gitIn(t, dir, "remote", "add", "origin", "syncfolder::"+folder)
	return checkout{t: t, dir: dir, folder: folder}
}

func (c checkout) commit(msg string) string {
	gitIn(c.t, c.dir, "commit", "-q", "--allow-empty", "-m", msg)
	return gitIn(c.t, c.dir, "rev-parse", "HEAD")
}

// id returns the checkout's effective ID.
func (c checkout) id() string {
	seed := gitIn(c.t, c.dir, "config", "remote.origin.syncfolderid")
	dir := gitIn(c.t, c.dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	return CheckoutID(seed, dir)
}

// work is the checkout's repo as Git sets it up for a helper, with the process
// environment at the time of the call.
func (c checkout) work() git.Repo { return git.Working.With("GIT_DIR=" + filepath.Join(c.dir, ".git")) }

// session starts a helper session as Git would for this checkout.
func (c checkout) session() *helper {
	c.t.Helper()
	h, err := newHelper(c.work(), c.stderr, "origin", c.folder)
	if err != nil {
		c.t.Fatal(err)
	}
	return h
}

// list returns what "list" shows in a session.
func list(t *testing.T, h *helper) map[string]string {
	t.Helper()
	return listArg(t, h, "")
}

// listForPush returns what "list for-push" shows in a session.
func listForPush(t *testing.T, h *helper) map[string]string {
	t.Helper()
	return listArg(t, h, "for-push")
}

func listArg(t *testing.T, h *helper, arg string) map[string]string {
	t.Helper()
	var b strings.Builder
	if err := h.list(arg, &b); err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for line := range strings.Lines(b.String()) {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, ":") {
			continue
		}
		if v, ref, ok := strings.Cut(line, " "); ok {
			m[ref] = v
		}
	}
	return m
}

func (c checkout) list() map[string]string {
	h := c.session()
	defer h.close()
	return list(c.t, h)
}

// push lists and pushes in one session, as Git does.
func (c checkout) push(specs ...pushSpec) error {
	h := c.session()
	defer h.close()
	listForPush(c.t, h)
	return h.apply(specs)
}

func (c checkout) mustPush(specs ...pushSpec) {
	c.t.Helper()
	if err := c.push(specs...); err != nil {
		c.t.Fatal(err)
	}
}

func branch(name string) pushSpec { return pushSpec{"refs/heads/" + name, "refs/heads/" + name} }

func expectRefs(t *testing.T, got map[string]string, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("refs %v, want %v", got, want)
	}
	for ref, v := range want {
		if got[ref] != v {
			t.Fatalf("refs %v, want %v", got, want)
		}
	}
}

func TestPushThenListFromAnotherCheckout(t *testing.T) {
	t.Parallel()
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			root := isolate(t)
			f := folder.Folder(filepath.Join(root, "folder"))
			a := newCheckout(t, filepath.Join(root, "a"), string(f), "--object-format="+format)
			x := a.commit("x")
			a.mustPush(branch("main"))
			gitIn(t, a.dir, "branch", "feature")
			a.mustPush(branch("feature"))
			expectRefs(t, a.list(), map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": x, "refs/heads/feature": x})

			id := a.id()
			if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(id) || gitIn(t, a.dir, "config", "remote.origin.prune") != "true" {
				t.Fatalf("checkout ID %q or prune not set", id)
			}
			if _, err := os.Stat(filepath.Join(string(f), "README.txt")); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(dataFolder(t, string(f)).Path()); err != nil {
				t.Fatal(err)
			}
			for _, p := range []string{id + ".git/refs/syncfolder/log", id + ".git/refs/heads/main", id + ".git/refs/heads/feature"} {
				if _, err := os.Stat(dataFolder(t, string(f)).Path(p)); err != nil {
					t.Fatal(err)
				}
			}
			if head, _ := os.ReadFile(dataFolder(t, string(f)).Path(id+".git", "HEAD")); string(head) != "ref: refs/heads/main\n" {
				t.Fatalf("checkout repo HEAD = %q", head)
			}
			if _, err := os.Stat(filepath.Join(a.dir, ".git", "syncfolder", id, "HEAD")); err != nil {
				t.Fatal(err)
			}
			log := gitIn(t, root, "--git-dir="+dataFolder(t, string(f)).Path(id+".git"), "log", "--format=%B", "refs/syncfolder/log")
			if !strings.Contains(log, "HEAD updated to refs/heads/main\nrefs/heads/main updated to "+x) {
				t.Fatalf("event message %q", log)
			}

			args := []string{"--object-format=" + format}
			if git.AtLeast(2, 45) { // reftable needs Git 2.45
				args = append(args, "--ref-format=reftable")
			}
			b := newCheckout(t, filepath.Join(root, "b"), string(f), args...)
			expectRefs(t, b.list(), map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": x, "refs/heads/feature": x})
		})
	}
}

// looseObjects returns the IDs of a checkout repo's loose objects.
func looseObjects(t *testing.T, own string) map[string]bool {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(own, "objects", "[0-9a-f][0-9a-f]", "*"))
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !info.IsDir() {
			ids[filepath.Base(filepath.Dir(path))+filepath.Base(path)] = true
		}
	}
	return ids
}

// packedObjects returns the IDs of a checkout repo's packed objects.
func packedObjects(t *testing.T, own string) map[string]bool {
	t.Helper()
	idxs, err := filepath.Glob(filepath.Join(own, "objects", "pack", "*.idx"))
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, idx := range idxs {
		for line := range strings.Lines(gitIn(t, own, "--git-dir="+own, "verify-pack", "-v", idx)) {
			if f := strings.Fields(line); len(f) >= 2 && (len(f[0]) == 40 || len(f[0]) == 64) {
				ids[f[0]] = true
			}
		}
	}
	return ids
}

// TestPushesKeepCheckoutRepoSmall: each push repacks the checkout repo, so
// nothing stays loose and its pack count stays bounded.
func TestPushesKeepCheckoutRepoSmall(t *testing.T) {
	t.Parallel()
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			t.Parallel()
			root := isolate(t)
			f := folder.Folder(filepath.Join(root, "folder"))
			a := newCheckout(t, filepath.Join(root, "a"), string(f), "--object-format="+format)
			const pushes = 32
			for i := range pushes {
				a.commit(fmt.Sprintf("c%d", i))
				a.mustPush(branch("main"))
			}
			own := dataFolder(t, string(f)).Path(a.id() + ".git")
			if loose := looseObjects(t, own); len(loose) != 0 {
				t.Errorf("%d loose objects after %d pushes, want none", len(loose), pushes)
			}
			main := gitIn(t, root, "--git-dir="+own, "rev-parse", "refs/heads/main")
			if packedObjects(t, own)[main] {
				t.Errorf("checkout pack copied the store's object %s", main)
			}
			if bitmaps, err := filepath.Glob(filepath.Join(own, "objects", "pack", "*.bitmap")); err != nil || len(bitmaps) != 0 {
				t.Errorf("checkout packs have bitmaps: %v, %v", bitmaps, err)
			}
			checkNoServerInfo(t, own)
			if n := packCount(t, own); n > 10 {
				t.Errorf("%d packs after %d pushes, want at most 10", n, pushes)
			}
		})
	}
}

func checkNoServerInfo(t *testing.T, dir string) {
	t.Helper()
	for _, p := range []string{"info/refs", "objects/info/packs"} {
		if _, err := os.Stat(filepath.Join(dir, p)); !os.IsNotExist(err) {
			t.Errorf("expected no %s in %s, stat error: %v", p, dir, err)
		}
	}
}

func packCount(t *testing.T, dir string) int {
	t.Helper()
	packs, err := fs.Glob(os.DirFS(dir), "objects/pack/*.pack")
	if err != nil {
		t.Fatal(err)
	}
	return len(packs)
}

// seedPacks adds n packs of one new blob each to the cache at dir and returns
// the blobs, as if n logs had been fetched.
func seedPacks(t *testing.T, dir string, n int) []string {
	t.Helper()
	g := git.Bare(dir)
	var blobs []string
	for i := range n {
		blob, err := g.Pipe(fmt.Sprintf("seed %d\n", i), "hash-object", "-w", "--stdin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := g.Pipe(blob+"\n", "pack-objects", "-q", filepath.Join(dir, "objects", "pack", "pack")); err != nil {
			t.Fatal(err)
		}
		blobs = append(blobs, blob)
	}
	if _, err := g.Run("prune-packed"); err != nil {
		t.Fatal(err)
	}
	return blobs
}

// A fetch past the limit repacks only local objects, even during partial sync.
func TestCacheRollsUpFetchedPacks(t *testing.T) {
	t.Parallel()
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprintf("missing=%v", missing), func(t *testing.T) {
			t.Parallel()
			root := isolate(t)
			f := filepath.Join(root, "folder")
			a, b := newCheckout(t, filepath.Join(root, "a"), f), newCheckout(t, filepath.Join(root, "b"), f)
			x := a.commit("x")
			a.mustPush(branch("main"))
			b.list()
			dir := filepath.Join(b.dir, ".git", "syncfolder", b.id())
			blobs := seedPacks(t, dir, packLimit-1-packCount(t, dir))

			y := a.commit("y")
			a.mustPush(branch("main"))
			expectRefs(t, b.list(), map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": y})
			if n := packCount(t, dir); n != packLimit {
				t.Fatalf("%d packs at the limit, want %d", n, packLimit)
			}

			z := a.commit("z")
			a.mustPush(branch("main"))
			want := z
			if missing {
				want = y
				if err := os.Rename(dataFolder(t, f).Path("objects"), filepath.Join(root, "aside")); err != nil {
					t.Fatal(err)
				}
			}
			var buf strings.Builder
			b.stderr = &buf
			h := b.session()
			defer h.close()
			if err := h.refresh(); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(buf.String(), "repack") {
				t.Fatalf("refresh warned: %q", buf.String())
			}
			if got := gitIn(t, root, "--git-dir="+dir, "rev-parse", "refs/heads/main"); got != want {
				t.Fatalf("cached main = %s, want %s", got, want)
			}
			if n := packCount(t, dir); n >= 10 {
				t.Fatalf("%d packs after a fetch beyond the limit, want fewer than 10", n)
			}
			packed := packedObjects(t, dir)
			for _, blob := range blobs {
				if !packed[blob] {
					t.Fatalf("repack lost object %s", blob)
				}
			}
			if packed[x] || packed[y] || packed[z] {
				t.Fatal("repack copied the store's objects into the cache")
			}
			checkNoServerInfo(t, dir)
		})
	}
}

// TestCacheRepackFailureOnlyWarns: a fetch whose cache cannot be repacked
// still succeeds.
func TestCacheRepackFailureOnlyWarns(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a := newCheckout(t, filepath.Join(root, "a"), f)
	b := newCheckout(t, filepath.Join(root, "b[1]"), f)
	a.commit("x")
	a.mustPush(branch("main"))
	b.list()
	dir := filepath.Join(b.dir, ".git", "syncfolder", b.id())
	seedPacks(t, dir, packLimit)
	b.list()
	if n := packCount(t, dir); n <= packLimit {
		t.Fatalf("up-to-date fetch repacked the cache: %d packs", n)
	}
	// Only repack reads this invalid boolean.
	gitIn(t, root, "--git-dir="+dir, "config", "repack.packKeptObjects", "invalid")

	y := a.commit("y")
	a.mustPush(branch("main"))
	var buf strings.Builder
	b.stderr = &buf
	got := b.list()
	if !strings.Contains(buf.String(), "repacking the cache failed") {
		t.Fatalf("no repack warning: %q", buf.String())
	}
	expectRefs(t, got, map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": y})
}

// TestCompactCheckoutPacksOldLooseRecords: the maintenance after a push packs
// and prunes loose records written by an older version.
func TestCompactCheckoutPacksOldLooseRecords(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := folder.Folder(filepath.Join(root, "folder"))
	a := newCheckout(t, filepath.Join(root, "a"), string(f))
	x := a.commit("x")
	a.mustPush(branch("main"))
	own := dataFolder(t, string(f)).Path(a.id() + ".git")

	// Simulate an older helper: one more event commit, still loose, on the log.
	tree := gitIn(t, root, "--git-dir="+own, "hash-object", "-t", "tree", "--stdin")
	tip := gitIn(t, root, "--git-dir="+own, "rev-parse", "refs/syncfolder/log")
	old := gitIn(t, root, "--git-dir="+own, "commit-tree", tree, "-p", tip, "-m", "refs/heads/main updated to "+x)
	gitIn(t, root, "--git-dir="+own, "update-ref", "refs/syncfolder/log", old)

	a.commit("y")
	a.mustPush(branch("main"))
	if !packedObjects(t, own)[old] {
		t.Fatal("old loose record was not packed")
	}
	if looseObjects(t, own)[old] {
		t.Fatal("old loose record was not pruned")
	}
}

// TestPushPacksSnapshotRefs: a push packs many loose snapshot refs into one
// file, but never the log ref, and later pushes and recovery still work.
func TestPushPacksSnapshotRefs(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a := newCheckout(t, filepath.Join(root, "a"), f)
	x := a.commit("x")
	want := map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": x}
	specs := []pushSpec{branch("main")}
	for i := range 40 {
		ref := fmt.Sprintf("refs/tags/t%d", i)
		gitIn(t, a.dir, "update-ref", ref, x)
		specs = append(specs, pushSpec{ref, ref})
		want[ref] = x
	}
	a.mustPush(specs...)
	own := dataFolder(t, f).Path(a.id() + ".git")
	loose := func() []string {
		var names []string
		for name := range snapshot(t, filepath.Join(own, "refs")) {
			rel, err := filepath.Rel(own, name)
			if err != nil {
				t.Fatal(err)
			}
			names = append(names, filepath.ToSlash(rel))
		}
		slices.Sort(names)
		return names
	}
	if got := loose(); !slices.Equal(got, []string{"refs/syncfolder/log"}) {
		t.Fatalf("loose refs after a push of many = %v, want only the log", got)
	}

	want["refs/heads/main"] = a.commit("y")
	delete(want, "refs/tags/t0")
	a.mustPush(branch("main"), pushSpec{"", "refs/tags/t0"})
	if got := loose(); !slices.Equal(got, []string{"refs/heads/main", "refs/syncfolder/log"}) {
		t.Fatalf("loose refs after a small push = %v, want main and the log", got)
	}
	expectRefs(t, newCheckout(t, filepath.Join(root, "b"), f).list(), want)
	recovered := filepath.Join(root, "recovered")
	gitIn(t, root, "clone", "-q", "--no-local", own, recovered)
	if got := gitIn(t, recovered, "rev-parse", "HEAD"); got != want["refs/heads/main"] {
		t.Fatalf("recovered HEAD = %s, want %s", got, want["refs/heads/main"])
	}
	if got := len(strings.Fields(gitIn(t, recovered, "tag"))); got != 39 {
		t.Fatalf("recovered %d tags, want 39", got)
	}
}

// TestCacheKeepsLogsAfterGC: the cache copies accepted logs from the checkout
// repos, so gc keeps them readable while the store's objects are missing.
func TestCacheKeepsLogsAfterGC(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := folder.Folder(filepath.Join(root, "folder"))
	a, b := newCheckout(t, filepath.Join(root, "a"), string(f)), newCheckout(t, filepath.Join(root, "b"), string(f))
	for i := range 3 {
		a.commit(fmt.Sprintf("c%d", i))
		a.mustPush(branch("main"))
		b.list()
	}
	cache := git.Bare(filepath.Join(b.dir, ".git", "syncfolder", b.id()))
	if _, err := cache.Run("gc", "--prune=now"); err != nil {
		t.Fatal(err)
	}
	aside := filepath.Join(root, "objects-aside")
	if err := os.Rename(dataFolder(t, string(f)).Path("objects"), aside); err != nil {
		t.Fatal(err)
	}
	defer os.Rename(aside, dataFolder(t, string(f)).Path("objects"))

	h := b.session()
	defer h.close()
	if err := h.refresh(); err != nil {
		t.Fatal(err)
	}
	if len(h.st.events) != 3 {
		t.Fatalf("events after gc without the store = %d, want 3", len(h.st.events))
	}
}

// TestCacheResetsWhenCheckoutLogIsGone: without a folder log, only a copy in
// the checkout's own repo counts, so a removed repo, or one recreated without
// its log, resets the cache, although the cache holds the log itself.
func TestCacheResetsWhenCheckoutLogIsGone(t *testing.T) {
	t.Parallel()
	for _, recreate := range []bool{false, true} {
		t.Run(fmt.Sprintf("recreate=%v", recreate), func(t *testing.T) {
			t.Parallel()
			root := isolate(t)
			f := folder.Folder(filepath.Join(root, "folder"))
			a, b := newCheckout(t, filepath.Join(root, "a"), string(f)), newCheckout(t, filepath.Join(root, "b"), string(f))
			a.commit("x")
			a.mustPush(branch("main"))
			b.list()

			data, err := folder.Resolve(string(f), nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(data.Path(a.id() + ".git")); err != nil {
				t.Fatal(err)
			}
			if recreate {
				if err := data.InitCheckout(a.id()); err != nil {
					t.Fatal(err)
				}
			}
			h := b.session()
			defer h.close()
			if err := h.refresh(); err != nil {
				t.Fatal(err)
			}
			if len(h.st.events) != 0 || len(h.st.view.Refs) != 0 {
				t.Fatalf("cache kept %d events and %d refs after the checkout's log vanished", len(h.st.events), len(h.st.view.Refs))
			}
		})
	}
}

func TestConcurrentPushesConflict(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a, b := newCheckout(t, filepath.Join(root, "a"), f), newCheckout(t, filepath.Join(root, "b"), f)
	x, y := a.commit("x"), b.commit("y")

	hb := b.session()
	listForPush(t, hb)
	a.mustPush(branch("main"))
	if err := hb.apply([]pushSpec{branch("main")}); err != nil {
		t.Fatal(err)
	}
	hb.close()

	idA, idB := a.id(), b.id()
	va, vb := a.list(), b.list()
	// Both checkouts agree on the winner; the loser's commit is the conflict
	// ref named after its own checkout ID.
	winner, loser, loserID := x, y, idB
	if va["refs/heads/main"] != x {
		winner, loser, loserID = y, x, idA
	}
	conflict := "refs/heads/sync-conflict/" + eventlog.ShortID(loserID) + "/main"
	want := map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": winner, conflict: loser}
	expectRefs(t, va, want)
	expectRefs(t, vb, want)

	// A conflict ref accepts only deletes.
	if err := b.push(pushSpec{"refs/heads/main", conflict}); err == nil || !strings.Contains(err.Error(), conflict+" has a sync-conflict part and accepts only deletes") {
		t.Fatalf("push to conflict ref: %v", err)
	}
	// The loser deletes its own conflict ref, converging on the winner.
	b.mustPush(pushSpec{"", conflict})
	expectRefs(t, a.list(), map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": winner})
}

// TestPushUnderSyncConflictRejected: a name with a sync-conflict part accepts
// only deletes, even when no conflict ref has that name yet.
func TestPushUnderSyncConflictRejected(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a := newCheckout(t, filepath.Join(root, "a"), f)
	x := a.commit("x")
	a.mustPush(branch("main"))
	for _, dst := range []string{"refs/heads/sync-conflict/0123abcd/main", "refs/heads/Sync-Conflict", "refs/tags/v/sync-conflict"} {
		if err := a.push(pushSpec{"refs/heads/main", dst}); err == nil || !strings.Contains(err.Error(), "has a sync-conflict part") {
			t.Fatalf("push to %s: %v", dst, err)
		}
	}
	a.mustPush(pushSpec{"", "refs/heads/sync-conflict/0123abcd/main"})
	expectRefs(t, a.list(), map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": x})
}

func TestPresenceCheckKeepsEarlierState(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := folder.Folder(filepath.Join(root, "folder"))
	a, b := newCheckout(t, filepath.Join(root, "a"), string(f)), newCheckout(t, filepath.Join(root, "b"), string(f))
	x := a.commit("x")
	a.mustPush(branch("main"))
	expectRefs(t, b.list(), map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": x})

	before, _ := filepath.Glob(dataFolder(t, string(f)).Path("objects", "pack", "*"))
	y := a.commit("y")
	a.mustPush(branch("main"))
	after, _ := filepath.Glob(dataFolder(t, string(f)).Path("objects", "pack", "*"))
	added := slices.DeleteFunc(after, func(p string) bool { return slices.Contains(before, p) })
	aside := filepath.Join(root, "aside")
	os.Mkdir(aside, 0o777)
	for _, p := range added {
		os.Rename(p, filepath.Join(aside, filepath.Base(p)))
	}
	expectRefs(t, b.list(), map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": x})

	for _, p := range added {
		os.Rename(filepath.Join(aside, filepath.Base(p)), p)
	}
	expectRefs(t, b.list(), map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": y})
}

func TestDryRunWritesNothing(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	a := newCheckout(t, filepath.Join(root, "a"), filepath.Join(root, "folder"))
	a.commit("x")
	h := a.session()
	defer h.close()
	listForPush(t, h)
	h.dryRun = true
	if err := h.apply([]pushSpec{branch("main")}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(a.folder); !os.IsNotExist(err) {
		t.Fatalf("folder created: %v", err)
	}
}

func TestPushRefusals(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a := newCheckout(t, filepath.Join(root, "a"), f)
	a.commit("x")
	a.mustPush(branch("main"))
	if err := a.push(pushSpec{"refs/heads/main", "refs/syncfolder/log"}); err == nil {
		t.Fatal("push to refs/syncfolder succeeded")
	}
	if err := a.push(pushSpec{"refs/heads/main", "refs/syncfolder"}); err == nil {
		t.Fatal("push to refs/syncfolder without slash succeeded")
	}
	c := newCheckout(t, filepath.Join(root, "c"), f, "--object-format=sha256")
	c.commit("y")
	if err := c.push(branch("main")); err == nil || !strings.Contains(err.Error(), "sha1") {
		t.Fatalf("push with another object format: %v", err)
	}
	// TestMain clears GIT_DIR and the like, so this session has no checkout.
	h, _ := newHelper(git.Working, nil, "syncfolder::"+f, f)
	defer h.close()
	list(t, h)
	if err := h.apply([]pushSpec{branch("main")}); err == nil {
		t.Fatal("anonymous push succeeded")
	}
}

// TestCopiedCheckoutTakesNewID: a copy that keeps the same location, as a
// cloned machine does, stops once the original replaced its log, and goes on
// with a new ID. The pushes it lost are pushed again by hand.
func TestCopiedCheckoutTakesNewID(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f1, f2 := folder.Folder(filepath.Join(root, "f1")), folder.Folder(filepath.Join(root, "f2"))
	dir := filepath.Join(root, "a")
	a, c := newCheckout(t, dir, string(f1)), newCheckout(t, filepath.Join(root, "c"), string(f1))
	dev := pushSpec{"refs/heads/main", "refs/heads/dev"}
	c1 := c.commit("c1")
	c.mustPush(dev)
	peer, heldPeer := c.id()+".git", filepath.Join(root, "held-peer")
	copyTree(t, dataFolder(t, string(f1)).Path(peer), heldPeer)
	c.commit("c2")
	c.mustPush(dev)
	a.commit("x")
	a.mustPush(branch("main"))
	id := a.id()

	// Save a copy, then let the original push on. Both run at dir: a copy at
	// another path would take a new ID at once, which split detection does not
	// cover.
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
	z := a2.commit("z")
	a2.mustPush(branch("main"))

	// The sync tool lets the original's copy of the checkout repo win; its pack
	// is still missing. Another copied checkout's log is replaced too.
	os.RemoveAll(dataFolder(t, string(f2)).Path(id + ".git"))
	copyTree(t, dataFolder(t, string(f1)).Path(id+".git"), dataFolder(t, string(f2)).Path(id+".git"))
	os.RemoveAll(dataFolder(t, string(f2)).Path(peer))
	copyTree(t, heldPeer, dataFolder(t, string(f2)).Path(peer))

	stops := func(h *helper) error {
		t.Helper()
		defer h.close()
		err := h.refresh()
		if !errors.Is(err, errCopied) {
			t.Fatalf("refresh of a copied checkout: %v", err)
		}
		return err
	}
	lock := filepath.Join(a2.dir, ".git", "config.lock")
	if err := os.WriteFile(lock, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	stops(a2.session())
	logRef := dataFolder(t, string(f2)).Path(id+".git", "refs", "syncfolder", "log")
	if err := os.Rename(logRef, lock+"-log"); err != nil {
		t.Fatal(err)
	}
	stops(a2.session()) // the original's log has not arrived yet
	if err := os.Rename(lock+"-log", logRef); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if a2.id() != id {
		t.Fatal("the ID changed despite a locked config")
	}
	early := a2.session()
	var stderr strings.Builder
	a2.stderr = &stderr
	if err := stops(a2.session()); !strings.Contains(err.Error(), "run the command again") || !strings.Contains(stderr.String(), "push them again") {
		t.Fatalf("no hint what to do: %v\n%s", err, stderr.String())
	}
	if a2.id() == id {
		t.Fatal("copied checkout kept its ID")
	}
	if err := early.refresh(); err == nil { // it still has the old ID
		t.Fatal("a session with the old ID goes on")
	}
	early.close()

	copyTree(t, dataFolder(t, string(f1)).Path("objects"), dataFolder(t, string(f2)).Path("objects"))
	got := a2.list()
	delete(got, "HEAD")
	expectRefs(t, got, map[string]string{"refs/heads/main": y, "refs/heads/dev": c1})
	a2.mustPush(pushSpec{"refs/heads/main", "refs/heads/feature"})
	got = a2.list()
	delete(got, "HEAD")
	expectRefs(t, got, map[string]string{"refs/heads/main": y, "refs/heads/dev": c1, "refs/heads/feature": z})
}

// TestCopyNoticedAfterReset: a reset of the cache does not forget this
// checkout's last push, even while its objects are missing.
func TestCopyNoticedAfterReset(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a, b := newCheckout(t, filepath.Join(root, "a"), f), newCheckout(t, filepath.Join(root, "b"), f)
	a.commit("x")
	a.mustPush(branch("main"))
	b.commit("b")
	b.mustPush(pushSpec{"refs/heads/main", "refs/heads/dev"})
	data := dataFolder(t, f)
	own, peer := data.Path(a.id()+".git"), data.Path(b.id()+".git")
	held := filepath.Join(root, "held")
	copyTree(t, own, held)
	a.commit("y")
	a.mustPush(branch("main"))

	// b's log is gone, which resets the cache, and so are all packs.
	for _, dir := range []string{peer, data.Path("objects", "pack")} {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	a.list()

	// Then a's log is replaced by that of a copy, which lacks the last push.
	if err := os.RemoveAll(own); err != nil {
		t.Fatal(err)
	}
	copyTree(t, held, own)
	h := a.session()
	defer h.close()
	if err := h.refresh(); !errors.Is(err, errCopied) {
		t.Fatalf("refresh of a copied checkout: %v", err)
	}
}

// TestUnreadableOwnLogAfterReset: if a reset forgets this checkout's last push
// and the own log cannot restore it, a copy could go unnoticed, so it stops.
func TestUnreadableOwnLogAfterReset(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a, b := newCheckout(t, filepath.Join(root, "a"), f), newCheckout(t, filepath.Join(root, "b"), f)
	a.commit("x")
	a.mustPush(branch("main"))
	b.commit("b")
	b.mustPush(pushSpec{"refs/heads/main", "refs/heads/dev"})
	a.list()

	// b's log is gone, which resets the cache, and a's log lacks its commits.
	data := dataFolder(t, f)
	own := data.Path(a.id()+".git", "objects")
	if err := os.RemoveAll(data.Path(b.id() + ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(own); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(own, "pack"), 0o777); err != nil {
		t.Fatal(err)
	}
	h := a.session()
	defer h.close()
	if err := h.refresh(); !errors.Is(err, errCopied) {
		t.Fatalf("refresh without the last push: %v", err)
	}
}

// writerFunc runs on each write.
type writerFunc func()

func (f writerFunc) Write(p []byte) (int, error) { f(); return len(p), nil }

// TestLogReplacedDuringPush: a push fails if the log of a copy, which contains
// all pushes but this one, replaces the own log before the push is done.
func TestLogReplacedDuringPush(t *testing.T) {
	if os.Geteuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("permission checks do not apply to root, nor to directories on Windows")
	}
	t.Parallel()
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a := newCheckout(t, filepath.Join(root, "a"), f)
	a.commit("x")
	a.mustPush(branch("main"))
	id, data := a.id(), dataFolder(t, f)
	own, held := data.Path(id+".git"), filepath.Join(root, "held")
	copyTree(t, own, held)

	// The failing repack warns after the push moved the log.
	packs := filepath.Join(own, "objects", "pack")
	if err := os.Chmod(packs, 0o555); err != nil {
		t.Fatal(err)
	}
	replaced := false
	a.stderr = writerFunc(func() {
		if replaced {
			return
		}
		replaced = true
		if err := errors.Join(os.Chmod(packs, 0o755), os.RemoveAll(own)); err != nil {
			t.Error(err)
		}
		copyTree(t, held, own)
	})
	a.commit("y")
	if err := a.push(branch("main")); !replaced || !errors.Is(err, errCopied) {
		t.Fatalf("push whose log was replaced (%v): %v", replaced, err)
	}
	if a.id() == id {
		t.Fatal("the checkout keeps its ID")
	}
}

// TestSessionStopsOnceIDChanged: a session does not go on with an ID that
// another one replaced, even if the log in the folder looks right.
func TestSessionStopsOnceIDChanged(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	a := newCheckout(t, filepath.Join(root, "a"), filepath.Join(root, "folder"))
	a.commit("x")
	a.mustPush(branch("main"))
	early := a.session()
	defer early.close()
	if err := a.session().newID(); err != nil {
		t.Fatal(err)
	}
	if err := early.refresh(); err == nil {
		t.Fatal("a session with the old ID goes on")
	}
}

// TestConflictDeleteKeepsShownClash: deleting a conflict ref does not free
// the shown ref's name for a clashing push.
func TestConflictDeleteKeepsShownClash(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a, b := newCheckout(t, filepath.Join(root, "a"), f), newCheckout(t, filepath.Join(root, "b"), f)
	a.commit("x")
	b.commit("y")

	// b's session lists before a pushes, so b's push is concurrent.
	hb := b.session()
	listForPush(t, hb)
	a.mustPush(branch("main"))
	if err := hb.apply([]pushSpec{branch("main")}); err != nil {
		t.Fatal(err)
	}
	hb.close()

	before := a.list()
	loser := ""
	for r := range before {
		if strings.HasPrefix(r, "refs/heads/sync-conflict/") {
			loser = r
		}
	}
	if loser == "" {
		t.Fatalf("no conflict ref: %v", before)
	}
	time.Sleep(1100 * time.Millisecond)
	err := a.push(pushSpec{"", loser}, pushSpec{"refs/heads/main", "refs/heads/main/x"})
	if err == nil || !strings.Contains(err.Error(), "'refs/heads/main' exists") {
		t.Fatalf("push hiding main: err = %v, refs = %v", err, a.list())
	}
	expectRefs(t, a.list(), before)
}

// copyTree copies a directory tree, keeping files that already exist.
func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o777)
		}
		if _, err := os.Stat(target); err == nil {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o666)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRejectedRefRejectsWholePush(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a := newCheckout(t, filepath.Join(root, "a"), f)
	x := a.commit("x")
	a.mustPush(branch("main"))
	before := snapshot(t, f)
	a.commit("y")
	gitIn(t, a.dir, "branch", "feature")
	if err := a.push(branch("main"), branch("feature"), pushSpec{"refs/heads/main", "refs/syncfolder/x"}); err == nil {
		t.Fatal("push with a reserved ref succeeded")
	}
	if after := snapshot(t, f); !maps.Equal(before, after) {
		t.Fatalf("folder changed:\n%v\n%v", before, after)
	}
	expectRefs(t, a.list(), map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": x})
}

func TestPushSkipsUnwritablePlainRef(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := folder.Folder(filepath.Join(root, "folder"))
	a := newCheckout(t, filepath.Join(root, "a"), string(f))
	a.commit("x")
	a.mustPush(branch("main"))

	own := dataFolder(t, string(f)).Path(a.id() + ".git")
	blocked := filepath.Join(own, "refs", "heads", "blocked")
	if err := os.MkdirAll(blocked, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blocked, ".keep"), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	y := a.commit("y")
	gitIn(t, a.dir, "branch", "blocked", y)
	gitIn(t, a.dir, "branch", "ok", y)

	var buf strings.Builder
	a.stderr = &buf
	if err := a.push(branch("blocked"), branch("ok")); err != nil {
		t.Fatalf("push with one unwritable plain ref: %v", err)
	}
	if !strings.Contains(buf.String(), "refs/heads/blocked") {
		t.Fatalf("missing warning: %q", buf.String())
	}
	log := gitIn(t, root, "--git-dir="+own, "log", "--format=%B", "-1", "refs/syncfolder/log")
	if !strings.Contains(log, "refs/heads/blocked") || !strings.Contains(log, "refs/heads/ok") {
		t.Fatalf("event not recorded: %q", log)
	}
	refs := gitIn(t, root, "--git-dir="+own, "for-each-ref", "--format=%(refname)")
	if !strings.Contains(refs, "refs/heads/ok") {
		t.Fatalf("writable plain ref missing: %q", refs)
	}
}

func TestStaleLocksDoNotBlockPush(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := folder.Folder(filepath.Join(root, "folder"))
	a := newCheckout(t, filepath.Join(root, "a"), string(f))
	a.commit("x")
	a.mustPush(branch("main"))
	own := dataFolder(t, string(f)).Path(a.id() + ".git")
	for _, name := range []string{"refs/syncfolder/log.lock", "refs/heads/main.lock", "packed-refs.lock"} {
		os.WriteFile(filepath.Join(own, name), nil, 0o666)
	}
	y := a.commit("y")
	a.mustPush(branch("main"))
	expectRefs(t, a.list(), map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": y})
}

// snapshot maps every file below dir to its content.
func snapshot(t *testing.T, dir string) map[string]string {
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

// noAncestry is an ancestry where nothing contains anything, so every entry is live.
type noAncestry struct{}

func (noAncestry) IsAncestor(a, b object.ID) bool { return false }

func (noAncestry) Independent(values []object.ID) []object.ID {
	var res []object.ID
	for _, v := range values {
		if !slices.Contains(res, v) {
			res = append(res, v)
		}
	}
	return res
}

func TestEventNameRoundTrip(t *testing.T) {
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a := newCheckout(t, filepath.Join(root, "a"), f)
	x := a.commit("x")
	host, _ := os.Hostname()
	// git rev-parse resolves symlinks (e.g. /var -> /private/var); match it.
	dir, err := filepath.EvalSymlinks(a.dir)
	if err != nil {
		t.Fatal(err)
	}
	want := host + ":" + filepath.ToSlash(dir)
	t.Setenv("GIT_WORK_TREE", a.dir)
	a.mustPush(branch("main"))
	id := a.id()

	// The event commit is authored as <hostname>:<working tree>.
	if got := gitIn(t, root, "--git-dir="+dataFolder(t, f).Path(id+".git"), "log", "--format=%an", "-1", "refs/syncfolder/log"); got != want {
		t.Fatalf("author name = %q, want %q", got, want)
	}
	// Reading the log back fills Event.Name.
	h := a.session()
	defer h.close()
	if err := h.refresh(); err != nil {
		t.Fatal(err)
	}
	if len(h.st.events) != 1 || h.st.events[0].Name != want {
		t.Fatalf("events = %+v, want one with Name %q", h.st.events, want)
	}
	for _, ch := range h.st.events[0].Changes {
		if ch.Ref == testRef(t, "refs/heads/main") && ch.Value.String() == x {
			return
		}
	}
	t.Fatalf("event changes = %+v, want refs/heads/main=%s", h.st.events[0].Changes, x)
}

func TestCheckoutNameWithoutHost(t *testing.T) {
	t.Parallel()
	if got := checkoutName("", "/Users/m/wt"); got != "/Users/m/wt" {
		t.Errorf("name without host = %q", got)
	}
	if got := checkoutName("host", "/Users/m/wt"); got != "host:/Users/m/wt" {
		t.Errorf("name with host = %q", got)
	}
}

func TestOpenCacheRecoversBrokenRefs(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	dir := filepath.Join(root, "cache")
	gitIn(t, root, "init", "-q", "--bare", dir)
	if err := os.WriteFile(filepath.Join(dir, "packed-refs"), []byte("deadbeef\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	c, err := openCache(dir, folder.Folder(filepath.Join(root, "missing")), "", "sha1")
	if err != nil {
		t.Fatal(err)
	}
	defer c.lock.Close()
	if _, err := c.Run("for-each-ref"); err != nil {
		t.Fatalf("broken cache not reset: %v", err)
	}
}

func TestCacheWriteSkipsUnwritableRef(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a := newCheckout(t, filepath.Join(root, "a"), f)
	x := a.commit("x")
	a.mustPush(branch("main"))
	b := newCheckout(t, filepath.Join(root, "b"), f)
	b.list()

	blocked := filepath.Join(b.dir, ".git", "syncfolder", b.id(), "refs", "heads", "blocked")
	if err := os.MkdirAll(blocked, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blocked, ".keep"), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	gitIn(t, a.dir, "branch", "blocked", x)
	gitIn(t, a.dir, "branch", "ok", x)
	a.mustPush(branch("blocked"), branch("ok"))

	var buf strings.Builder
	b.stderr = &buf
	for range 2 {
		h := b.session()
		got := listForPush(t, h)
		h.close()
		if got["refs/heads/blocked"] != x {
			t.Fatalf("unwritable ref not advertised for push: %v", got)
		}
		if got["refs/heads/ok"] != x {
			t.Fatalf("ok ref = %q, want %s", got["refs/heads/ok"], x)
		}
	}
	if !strings.Contains(buf.String(), "refs/heads/blocked") {
		t.Fatalf("missing warning: %q", buf.String())
	}
}

func TestOpenCacheResetsRejectedRef(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	dir := filepath.Join(root, "cache")
	gitIn(t, root, "init", "-q", "--bare", dir)
	g := git.Bare(dir)
	tree, err := g.Run("mktree")
	if err != nil {
		t.Fatal(err)
	}
	commit, err := g.With("GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@e",
		"GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@e").Pipe("x\n", "commit-tree", tree)
	if err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "refs", "heads", "evil\u202e")
	if err := os.MkdirAll(filepath.Dir(bad), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte(commit+"\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	c, err := openCache(dir, folder.Folder(filepath.Join(root, "missing")), "", "sha1")
	if err != nil {
		t.Fatal(err)
	}
	defer c.lock.Close()
	if out, err := c.Run("for-each-ref", "--format=%(refname)"); err != nil || strings.Contains(out, "evil") {
		t.Fatalf("rejected ref survived reset: %q, %v", out, err)
	}
}

// TestOpenCacheKeepsLogs: a cache is kept if it knows a log, even only this
// checkout's last push, which tells whether the checkout was copied, but not if
// the folder has another object format.
func TestOpenCacheKeepsLogs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		ref, format string
		kept        bool
	}{
		{"refs/syncfolder/self", "sha1", true},
		{"refs/syncfolder/self", "", true},
		{logsPrefix + strings.Repeat("a", 32), "sha1", true},
		{"refs/syncfolder/self", "sha256", false},
		{"refs/heads/main", "sha1", false},
	} {
		root := isolate(t)
		dir := filepath.Join(root, "cache")
		gitIn(t, root, "init", "-q", "--bare", "--object-format=sha1", dir)
		commit := gitIn(t, dir, "--git-dir="+dir, "commit-tree", "-m", "x", gitIn(t, dir, "--git-dir="+dir, "mktree"))
		gitIn(t, dir, "--git-dir="+dir, "update-ref", tc.ref, commit)
		c, err := openCache(dir, folder.Folder(filepath.Join(root, "missing")), "", tc.format)
		if err != nil {
			t.Fatal(err)
		}
		defer c.lock.Close()
		got := gitIn(t, dir, "--git-dir="+dir, "for-each-ref", "--format=%(refname)")
		if kept := got == tc.ref; kept != tc.kept {
			t.Errorf("%s with format %q: refs %q", tc.ref, tc.format, got)
		}
		if own := gitIn(t, dir, "--git-dir="+dir, "rev-parse", "--show-object-format"); tc.format != "" && own != tc.format {
			t.Errorf("%s with format %q: the cache has %s", tc.ref, tc.format, own)
		}
	}
}

func TestInvalidCheckoutIDIsReplaced(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a := newCheckout(t, filepath.Join(root, "a"), f)
	a.commit("x")
	a.mustPush(branch("main"))
	gitIn(t, a.dir, "config", "remote.origin.syncfolderid", "../../evil")
	h := a.session()
	defer h.close()
	if !folder.ValidID(h.self) {
		t.Fatalf("helper uses invalid checkout ID %q", h.self)
	}
	if id := a.id(); !folder.ValidID(id) {
		t.Fatalf("stored checkout ID = %q", id)
	}
}

// TestPushSources: a push finds each source as Git does. One that Git cannot
// look up fails the push, unless the push is rejected without looking.
func TestPushSources(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	a := newCheckout(t, filepath.Join(root, "a"), filepath.Join(root, "folder"))
	x := a.commit("first one")
	y := a.commit("y")
	a.mustPush(pushSpec{"main~1", "refs/heads/a"}, pushSpec{":/first one", "refs/heads/b"}, pushSpec{"HEAD", "refs/heads/c"},
		pushSpec{y, "refs/heads/d"}, pushSpec{"HEAD^{tree}", "refs/tags/tree"})
	got := a.list()
	for ref, want := range map[string]string{"refs/heads/a": x, "refs/heads/b": x, "refs/heads/c": y, "refs/heads/d": y,
		"refs/tags/tree": gitIn(t, a.dir, "rev-parse", "HEAD^{tree}")} {
		if got[ref] != want {
			t.Errorf("%s = %s, want %s", ref, got[ref], want)
		}
	}

	good := pushSpec{"HEAD", "refs/heads/e"}
	for _, src := range []string{"nope", "@{u}"} { // cat-file stops at the second.
		if err := a.push(good, pushSpec{src, "refs/heads/f"}); err == nil || !strings.Contains(err.Error(), "rev-parse") {
			t.Errorf("push of %s: %v", src, err)
		}
		var rejected *pushRejection
		if err := a.push(good, pushSpec{src, "refs/heads/HEAD"}); !errors.As(err, &rejected) || rejected.Error() != headPush {
			t.Errorf("push of %s to HEAD: %v", src, err)
		}
	}
	if err := a.push(pushSpec{"HEAD^{tree}", "refs/heads/f"}, good); err == nil || err.Error() != nonCommit {
		t.Errorf("push of a tree to a branch: %v", err)
	}
}

// TestSessionConfig: a session reads the configuration as git config does.
func TestSessionConfig(t *testing.T) {
	t.Parallel()
	seed := strings.Repeat("a", 32)
	for _, tc := range []struct {
		config      string
		merge, fail bool
	}{
		{"", false, false},
		{"[syncfolder]\n\tautomerge = true\n", true, false},
		{"[syncfolder]\n\tautomerge\n", true, false},
		{"[SyncFolder]\n\tAutoMerge = yes\n", true, false},
		{"[syncfolder]\n\tautomerge = true\n\tautomerge = off\n", false, false},
		{"[syncfolder]\n\tautomerge = nonsense\n\tautomerge = true\n", false, true},
	} {
		root := isolate(t)
		a := newCheckout(t, filepath.Join(root, "a"), filepath.Join(root, "folder"))
		file, err := os.OpenFile(filepath.Join(a.dir, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(file, "[remote \"origin\"]\n\tsyncfolderid = \" %s \"\n%s", seed, tc.config)
		file.Close()
		h, err := newHelper(a.work(), io.Discard, "origin", a.folder)
		if (err != nil) != tc.fail {
			t.Errorf("%q: %v", tc.config, err)
		}
		if err != nil {
			continue
		}
		if h.merge != tc.merge {
			t.Errorf("%q: automerge = %v", tc.config, h.merge)
		}
		if want := CheckoutID(seed, h.gitDir); h.self != want {
			t.Errorf("%q: checkout ID %s, want %s", tc.config, h.self, want)
		}
	}
}

func TestRefsHideReservedNamespace(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	for i, reserved := range []string{"refs/syncfolder", "refs/SyncFolder"} {
		repo := filepath.Join(root, fmt.Sprintf("repo%d", i))
		gitIn(t, root, "init", "-q", "--bare", repo)
		g := git.Bare(repo)
		tree, err := g.Run("mktree")
		if err != nil {
			t.Fatal(err)
		}
		commit, err := g.With("GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@e",
			"GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@e").Pipe("x\n", "commit-tree", tree)
		if err != nil {
			t.Fatal(err)
		}
		for _, ref := range []string{"refs/heads/main", reserved} {
			if _, err := g.Run("update-ref", ref, commit); err != nil {
				t.Fatal(err)
			}
		}
		got, err := refs(g)
		if err != nil {
			t.Fatal(err)
		}
		for ref := range got.view {
			if ref.String() == reserved {
				t.Fatalf("refs() exposed %s: %v", reserved, got)
			}
		}
		if got.view[testRef(t, "refs/heads/main")].String() != commit {
			t.Fatalf("refs = %v", got)
		}
	}
}

func TestLogRejectsInvalidEvents(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	repo := filepath.Join(root, "repo")
	gitIn(t, root, "init", "-q", "--bare", repo)
	g := git.Bare(repo)
	tree, err := g.Run("mktree")
	if err != nil {
		t.Fatal(err)
	}
	g = g.With("GIT_AUTHOR_NAME=git-remote-syncfolder", "GIT_AUTHOR_EMAIL=x",
		"GIT_AUTHOR_DATE=1760000000 +0000", "GIT_COMMITTER_NAME=git-remote-syncfolder",
		"GIT_COMMITTER_EMAIL=x", "GIT_COMMITTER_DATE=1760000000 +0000")
	oid := strings.Repeat("a", 40)
	for _, msg := range []string{
		"packed-refs updated to " + oid + "\n",
		"refs/syncfolder updated to " + oid + "\n",
		"refs/syncfolder/log updated to " + oid + "\n",
		"refs/heads/main updated to --\n",
		"refs/heads/main updated to -h\n",
		"refs/heads/main updated to deadbeef\n",
		"refs/heads/main updated to refs/tags/v\n",
		"refs/heads/main updated to " + strings.ToUpper(oid) + "\n",
		"refs/heads/main " + oid + " replaces\n",
	} {
		commit, err := g.Pipe(msg, "commit-tree", tree)
		if err != nil {
			t.Fatal(err)
		}
		c := &cache{Repo: git.Bare(repo)}
		if _, err := c.log("checkout", commit, nil); err == nil {
			t.Errorf("event %q accepted", strings.TrimSpace(msg))
		}
	}
}

// TestParseLogsApart: the logs are read together, but each one gets only its
// own events, and one that misses a commit does not hide the others.
func TestParseLogsApart(t *testing.T) {
	t.Parallel()
	repo := filepath.Join(isolate(t), "repo")
	gitIn(t, filepath.Dir(repo), "init", "-q", "--bare", repo)
	tree := gitIn(t, repo, "--git-dir="+repo, "mktree")
	commit := func(ref string, parent ...string) string {
		args := []string{"--git-dir=" + repo, "commit-tree", tree, "-m", ref + " deleted"}
		for _, p := range parent {
			args = append(args, "-p", p)
		}
		return gitIn(t, repo, args...)
	}
	a1 := commit("refs/heads/a1")
	a2 := commit("refs/heads/a2", a1)
	b1 := commit("refs/heads/b1")
	b2 := commit("refs/heads/b2", b1)
	gitIn(t, repo, "--git-dir="+repo, "tag", "-a", "-m", "x", "x", a2)
	tips := map[string]string{"a": a2, "b": b2, "tag": gitIn(t, repo, "--git-dir="+repo, "rev-parse", "x")}
	ids := func(evs []eventlog.Event) (ids []string) {
		for _, ev := range evs {
			ids = append(ids, ev.ID)
		}
		return ids
	}

	var warned strings.Builder
	c := &cache{Repo: git.Bare(repo), stderr: &warned}
	logs := c.parseLogs(tips, c.read(tips))
	if a, b := ids(logs["a"]), ids(logs["b"]); !slices.Equal(a, []string{a2, a1}) || !slices.Equal(b, []string{b2, b1}) {
		t.Fatalf("logs %v and %v", a, b)
	}
	if n := strings.Count(warned.String(), "unreadable log"); n != 1 || len(logs["tag"]) != 0 {
		t.Fatalf("a tip that is no commit was read as %v: %q", logs["tag"], warned.String())
	}

	if err := os.Remove(filepath.Join(repo, "objects", b1[:2], b1[2:])); err != nil {
		t.Fatal(err)
	}
	warned.Reset()
	delete(tips, "tag")
	c = &cache{Repo: git.Bare(repo), stderr: &warned}
	logs = c.parseLogs(tips, c.read(tips))
	if a := ids(logs["a"]); !slices.Equal(a, []string{a2, a1}) || len(logs["b"]) != 0 {
		t.Fatalf("logs %v and %v", a, ids(logs["b"]))
	}
	if n := strings.Count(warned.String(), "unreadable log"); n != 1 {
		t.Fatalf("warnings %q", warned.String())
	}
}

func TestCachedUnreadablePeerLogIsSkipped(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a := newCheckout(t, filepath.Join(root, "a"), f)
	x := a.commit("x")
	a.mustPush(branch("main"))
	b := newCheckout(t, filepath.Join(root, "b"), f)
	b.list()

	id := a.id()
	repo := dataFolder(t, f).Path(id + ".git")
	head := strings.TrimSpace(gitIn(t, root, "--git-dir="+repo, "rev-parse", "refs/syncfolder/log"))
	tree := strings.TrimSpace(gitIn(t, root, "--git-dir="+repo, "rev-parse", head+"^{tree}"))
	bad := strings.TrimSpace(gitIn(t, root, "--git-dir="+repo, "commit-tree", tree, "-m", "packed-refs updated to "+x))
	gitIn(t, root, "--git-dir="+repo, "update-ref", "refs/syncfolder/log", bad)
	cache := git.Bare(filepath.Join(b.dir, ".git", "syncfolder", b.id()))
	if _, err := cache.Run("fetch", "-q", repo, "+refs/syncfolder/log:"+logsPrefix+id); err != nil {
		t.Fatal(err)
	}

	var buf strings.Builder
	b.stderr = &buf
	h := b.session()
	defer h.close()
	if err := h.refresh(); err != nil {
		t.Fatalf("refresh with unreadable peer log: %v", err)
	}
	if !strings.Contains(buf.String(), "unreadable log") {
		t.Fatalf("missing warning: %q", buf.String())
	}
}

// TestPrintStatus: every shown ref says who pushed it, and each one that is not
// a plain push says why it exists; hidden refs say why they are hidden.
func TestPrintStatus(t *testing.T) {
	t.Parallel()
	idA, idB := strings.Repeat("a", 32), strings.Repeat("b", 32)
	c1, c2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	ch := func(ref, value string) eventlog.Change {
		return eventlog.Change{Ref: testRef(t, ref), Value: testValue(t, value)}
	}
	events := []eventlog.Event{
		{ID: "e1", Checkout: idA, Name: "hostA:/a\x1b", Date: 100, Changes: []eventlog.Change{
			ch("HEAD", "refs/heads/main"), ch("refs/heads/main", c1), ch("refs/heads/b/b", c1)}},
		{ID: "e2", Checkout: idB, Date: 200, Changes: []eventlog.Change{
			ch("refs/heads/main", c2), ch("refs/heads/b", c1)}},
	}
	var b strings.Builder
	printStatus(&b, eventlog.Combine(events, noAncestry{}), idA)
	date := func(d int64) string { return time.Unix(d, 0).Format("2006-01-02 15:04") }
	width := len("sync-conflict/aaaaaaaa/main")
	row := func(name, value string, d int64, by string) string {
		return name + strings.Repeat(" ", width-len(name)) + "  " + value + "  " + date(d) + "  " + by + "\n"
	}
	want := "HEAD -> main\n" +
		row("b", "1111111", 200, "bbbbbbbb") +
		row("main", "2222222", 200, "bbbbbbbb") +
		"    diverged: this push wins over sync-conflict/aaaaaaaa/main\n" +
		row("sync-conflict/aaaaaaaa/b/b", "1111111", 100, "hostA:/a? (this checkout)") +
		"    conflict ref of b/b, which clashes with b\n" +
		row("sync-conflict/aaaaaaaa/main", "1111111", 100, "hostA:/a? (this checkout)") +
		"    conflict ref of main, which diverged\n"
	if got := b.String(); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	// A fetch warns with the sentence --status shows below the conflict ref.
	shown := "sync-conflict/aaaaaaaa/b/b"
	warnings := viewWarnings(eventlog.Combine(events, noAncestry{}))
	if len(warnings) != 1 || !strings.HasPrefix(warnings[0], shown+": ") ||
		!strings.Contains(want, row(shown, "1111111", 100, "hostA:/a? (this checkout)")+"    "+strings.TrimPrefix(warnings[0], shown+": ")+"\n") {
		t.Fatalf("warnings %q do not match:\n%s", warnings, want)
	}
}

// TestPrintStatusDropped: a ref that clashes even as a conflict ref is
// listed as not shown.
func TestPrintStatusDropped(t *testing.T) {
	t.Parallel()
	idA, idB := strings.Repeat("a", 32), strings.Repeat("b", 32)
	c1, c2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	ch := func(ref, value string) []eventlog.Change {
		return []eventlog.Change{{Ref: testRef(t, ref), Value: testValue(t, value)}}
	}
	events := []eventlog.Event{
		{ID: "e1", Checkout: idA, Date: 100, Changes: ch("refs/heads/b/b", c1)},
		{ID: "e2", Checkout: idB, Date: 200, Changes: ch("refs/heads/b", c2)},
		{ID: "e3", Checkout: idB, Date: 300, Changes: ch("refs/heads/sync-conflict/aaaaaaaa/b/b", c2)},
	}
	var b strings.Builder
	printStatus(&b, eventlog.Combine(events, noAncestry{}), idB)
	if want := "\nnot shown:\n  sync-conflict/aaaaaaaa/b/b: conflict ref of b/b, but another push has this name\n"; !strings.HasSuffix(b.String(), want) {
		t.Fatalf("got:\n%s\nwant suffix:\n%s", b.String(), want)
	}
	// A fetch warns with the same sentence.
	warnings := viewWarnings(eventlog.Combine(events, noAncestry{}))
	if len(warnings) != 1 || !strings.Contains(b.String(), "\n  "+strings.TrimPrefix(warnings[0], "not shown: ")+"\n") {
		t.Fatalf("warnings %q do not match:\n%s", warnings, b.String())
	}
}

// TestDroppedWhyConflictRef: a conflict ref that is not shown says which
// ref it is a conflict ref of, and why.
func TestDroppedWhyConflictRef(t *testing.T) {
	t.Parallel()
	ch := func(ref, value string) []eventlog.Change {
		return []eventlog.Change{{Ref: testRef(t, ref), Value: testValue(t, strings.Repeat(value, 40))}}
	}
	for _, tc := range []struct {
		name   string
		events []eventlog.Event
		want   string
	}{
		{"same short ID", []eventlog.Event{
			{ID: "e1", Checkout: "0123456711111111", Date: 1, Changes: ch("refs/heads/main", "1")},
			{ID: "e2", Checkout: "0123456722222222", Date: 2, Changes: ch("refs/heads/main", "2")},
			{ID: "e3", Checkout: "B", Date: 3, Changes: ch("refs/heads/main", "3")},
		}, "sync-conflict/01234567/main: conflict ref of main, but another push has this name"},
		{"clashing ref", []eventlog.Event{
			{ID: "e1", Checkout: "A", Date: 1, Changes: ch("refs/heads/main", "1")},
			{ID: "e2", Checkout: "B", Date: 3, Changes: ch("refs/heads/main", "2")},
			{ID: "e3", Checkout: "C", Date: 2, Changes: ch("refs/heads/sync-conflict/A/main/x", "3")},
		}, "sync-conflict/A/main: conflict ref of main, clashes with sync-conflict/A/main/x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := eventlog.Combine(tc.events, noAncestry{})
			if len(v.Dropped) != 1 {
				t.Fatalf("dropped = %v, want one", v.Dropped)
			}
			if got := droppedWhy(v.Dropped[0]); got != tc.want {
				t.Fatalf("droppedWhy = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestPrintStatusClashingWinner: a winner shown as a conflict ref because
// its name clashes says both why it exists and which push it wins over.
func TestPrintStatusClashingWinner(t *testing.T) {
	t.Parallel()
	idA, idB, idC := strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 32)
	c1, c2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	ch := func(ref, value string) []eventlog.Change {
		return []eventlog.Change{{Ref: testRef(t, ref), Value: testValue(t, value)}}
	}
	events := []eventlog.Event{
		{ID: "e1", Checkout: idA, Date: 100, Changes: ch("refs/heads/b/b", c1)},
		{ID: "e2", Checkout: idC, Date: 200, Changes: ch("refs/heads/b/b", c2)},
		{ID: "e3", Checkout: idB, Date: 300, Changes: ch("refs/heads/b", c1)},
	}
	var b strings.Builder
	printStatus(&b, eventlog.Combine(events, noAncestry{}), idB)
	out := b.String()
	for _, want := range []string{
		"\n    diverged: this push wins over sync-conflict/aaaaaaaa/b/b\n    conflict ref of b/b, which clashes with b\n",
		"\n    conflict ref of b/b, which diverged\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, idA) || strings.Contains(out, idC) {
		t.Errorf("full checkout ID shown:\n%s", out)
	}
}

// TestPrintStatusShortID: a pusher without a name shows as its short ID.
func TestPrintStatusShortID(t *testing.T) {
	t.Parallel()
	id := "0123456789abcdef0123456789abcdef"
	events := []eventlog.Event{{ID: "e1", Checkout: id, Date: 100,
		Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, strings.Repeat("1", 40))}}}}
	var b strings.Builder
	printStatus(&b, eventlog.Combine(events, noAncestry{}), "")
	if out := b.String(); !strings.HasSuffix(out, "  01234567\n") {
		t.Fatalf("pusher not shown as short ID:\n%s", out)
	}
}

func TestCombineManyEventsIsFast(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	repo := filepath.Join(root, "repo")
	gitIn(t, root, "init", "-q", "--bare", repo)
	g := git.Bare(repo).With("GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@e",
		"GIT_AUTHOR_DATE=1760000000 +0000", "GIT_COMMITTER_NAME=T",
		"GIT_COMMITTER_EMAIL=t@e", "GIT_COMMITTER_DATE=1760000000 +0000")
	tree, err := g.Run("mktree")
	if err != nil {
		t.Fatal(err)
	}
	var events []eventlog.Event
	parent := ""
	for i := range 200 {
		args := []string{"commit-tree", tree}
		if parent != "" {
			args = append(args, "-p", parent)
		}
		if parent, err = g.Pipe(fmt.Sprintf("c%d\n", i), args...); err != nil {
			t.Fatal(err)
		}
		events = append(events, eventlog.Event{ID: fmt.Sprintf("e%d", i), Checkout: "A", Date: int64(i),
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, parent)}}})
	}
	start := time.Now()
	v := eventlog.Combine(events, git.NewAncestry(g))
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("combining 200 events took %v", d)
	}
	if got := v.Values()[testRef(t, "refs/heads/main")].String(); got != parent {
		t.Fatalf("main = %s, want newest %s", got, parent)
	}
	if n := len(v.Refs[testRef(t, "refs/heads/main")].Live()); n != 1 {
		t.Fatalf("%d live entries, want only the newest", n)
	}
}

func TestCombineHeadSymrefsHaveNoAncestry(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	repo := filepath.Join(root, "repo")
	gitIn(t, root, "init", "-q", "--bare", repo)
	g := git.Bare(repo).With("GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@e",
		"GIT_AUTHOR_DATE=1760000000 +0000", "GIT_COMMITTER_NAME=T",
		"GIT_COMMITTER_EMAIL=t@e", "GIT_COMMITTER_DATE=1760000000 +0000")
	tree, err := g.Run("mktree")
	if err != nil {
		t.Fatal(err)
	}
	c1, err := g.Pipe("1\n", "commit-tree", tree)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := g.Pipe("2\n", "commit-tree", tree, "-p", c1)
	if err != nil {
		t.Fatal(err)
	}
	events := []eventlog.Event{
		{ID: "r1", Checkout: "A", Date: 1, Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/a"), Value: testValue(t, c1)}}},
		{ID: "r2", Checkout: "B", Date: 2, Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/b"), Value: testValue(t, c2)}}},
		{ID: "e1", Checkout: "A", Date: 1, Changes: []eventlog.Change{{Ref: testRef(t, "HEAD"), Value: testValue(t, "refs/heads/a")}}},
		{ID: "e2", Checkout: "B", Date: 2, Changes: []eventlog.Change{{Ref: testRef(t, "HEAD"), Value: testValue(t, "refs/heads/b")}}},
	}
	// The branches are ancestor-related, but symbolic ref targets are not.
	if _, err := g.Run("update-ref", "refs/heads/a", c1); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run("update-ref", "refs/heads/b", c2); err != nil {
		t.Fatal(err)
	}
	v := eventlog.Combine(events, git.NewAncestry(g))
	if n := len(v.Refs[eventlog.Head].Live()); n != 2 {
		t.Fatalf("%d live HEAD entries, want both symbolic targets", n)
	}
}

// TestWaitingForShowsReadableSize: the download announcement shows small sizes
// in kB and large ones in MB.
func TestWaitingForShowsReadableSize(t *testing.T) {
	for _, tc := range []struct {
		files int
		size  int64
		want  string
	}{
		{2, 172, "2 online-only files (0.2 kB) in /x;"},
		{3, 1500, "3 online-only files (1.5 kB) in /x;"},
		{1, 20006434, "1 online-only file (20.0 MB) in /x;"},
		{2, 999999, "2 online-only files (1.0 MB) in /x;"},
		{0, 0, "download online-only folders in /x;"},
	} {
		var b strings.Builder
		waitingFor(&b, "/x")(tc.files, tc.size)
		if !strings.Contains(b.String(), tc.want) {
			t.Errorf("waitingFor(%d, %d) = %q, want %q", tc.files, tc.size, b.String(), tc.want)
		}
	}
}

func TestSanitize(t *testing.T) {
	t.Parallel()
	in := "a\x1b[31mb\x07c\nd\re\tf ü\u202e\u2028\u2029"
	got := Sanitize(in)
	for _, bad := range []string{"\x1b", "\x07", "\n", "\r", "\t", "\u202e", "\u2028", "\u2029"} {
		if strings.Contains(got, bad) {
			t.Errorf("Sanitize(%q) = %q still contains %q", in, got, bad)
		}
	}
	if !strings.Contains(got, "ü") {
		t.Errorf("Sanitize(%q) = %q dropped normal Unicode", in, got)
	}
}

// TestFindCheckout: the checkout is found as Git would set it up for a helper,
// without changing the process: relative URLs resolve against the worktree
// root, or the cwd without a worktree.
func TestFindCheckout(t *testing.T) {
	root := isolate(t)
	work := filepath.Join(root, "work")
	gitIn(t, root, "init", "-q", work)
	bare := filepath.Join(root, "bare.git")
	gitIn(t, root, "init", "-q", "--bare", bare)
	for _, tc := range []struct{ name, cwd, gitDir, base string }{
		{"worktree subdir", filepath.Join(work, "sub"), filepath.Join(work, ".git"), work},
		{"bare subdir", filepath.Join(bare, "sub"), bare, filepath.Join(bare, "sub")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.MkdirAll(tc.cwd, 0o777); err != nil {
				t.Fatal(err)
			}
			t.Chdir(tc.cwd)
			// A worktree is found from the cwd alone; the bare case covers a set GIT_DIR.
			t.Setenv("GIT_DIR", bare)
			if tc.gitDir != bare {
				os.Unsetenv("GIT_DIR")
			}
			env := os.Getenv("GIT_DIR")
			repo, base, err := findCheckout()
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := os.Getwd(); got != tc.cwd && !sameDir(t, got, tc.cwd) {
				t.Errorf("cwd moved to %q", got)
			}
			if got := os.Getenv("GIT_DIR"); got != env {
				t.Errorf("GIT_DIR changed to %q", got)
			}
			if !sameDir(t, base, tc.base) {
				t.Errorf("base = %q, want %q", base, tc.base)
			}
			if got, err := repo.Run("rev-parse", "--absolute-git-dir"); err != nil || !sameDir(t, got, tc.gitDir) {
				t.Errorf("git dir = %q, %v, want %q", got, err, tc.gitDir)
			}
		})
	}
}

// sameDir reports whether a and b name one directory, resolving symlinks.
func sameDir(t *testing.T, a, b string) bool {
	t.Helper()
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	return err1 == nil && err2 == nil && ra == rb
}

func TestPushResultSanitizes(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	writePushResult(&b, "refs/heads/x\x1b[2J", fmt.Errorf("bad \x1b[2J name"))
	if strings.ContainsRune(b.String(), '\x1b') {
		t.Fatalf("push result contains ESC: %q", b.String())
	}
}

func TestWarnSanitizes(t *testing.T) {
	t.Parallel()
	var buf strings.Builder
	warnTo(&buf, "checkout %s: %v", "x\x1b[2Jy", "boom\x07")
	if strings.ContainsAny(buf.String(), "\x1b\x07") {
		t.Fatalf("warn printed control characters: %q", buf.String())
	}
}

func TestDivergedBlockSanitizesName(t *testing.T) {
	t.Parallel()
	var buf strings.Builder

	events := []eventlog.Event{
		{ID: "e1", Checkout: "other", Name: "evil\x1b[2J\x07\u202e\nname", Date: 2000000000,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "9999999aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")}}},
		{ID: "e2", Checkout: "myid", Name: "my-host:/Users/m/proj", Date: 1000000000,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "1111111bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")}}},
	}
	v := eventlog.Combine(events, noAncestry{})
	(&cache{self: "myid", stderr: &buf}).diverged(v, testRef(t, "refs/heads/main"))

	out := buf.String()
	for _, bad := range []string{"\x1b", "\x07", "\u202e"} {
		if strings.Contains(out, bad) {
			t.Fatalf("block contains %q:\n%q", bad, out)
		}
	}
	if lines := strings.Count(out, "\n"); lines != 4 {
		t.Fatalf("block has %d lines:\n%s", lines, out)
	}
}

func TestDivergedBlock(t *testing.T) {
	t.Parallel()
	var buf strings.Builder

	events := []eventlog.Event{
		{ID: "e1", Checkout: "other", Name: "other-host:/Users/m/proj", Date: 2000000000,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "9999999aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")}}},
		{ID: "e2", Checkout: "myid", Name: "my-host:/Users/m/proj", Date: 1000000000,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "1111111bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")}}},
	}
	v := eventlog.Combine(events, noAncestry{})
	(&cache{self: "myid", stderr: &buf}).diverged(v, testRef(t, "refs/heads/main"))

	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("block has %d lines:\n%s", len(lines), buf.String())
	}
	if lines[0] != "git-remote-syncfolder: main diverged; the push listed first wins" {
		t.Errorf("header = %q", lines[0])
	}
	if !strings.Contains(lines[1], "main") || !strings.Contains(lines[1], "9999999") ||
		!strings.Contains(lines[1], "other-host:/Users/m/proj") || strings.Contains(lines[1], "this checkout") {
		t.Errorf("winner line = %q", lines[1])
	}
	if !strings.Contains(lines[2], "sync-conflict/myid/main") || !strings.Contains(lines[2], "1111111") ||
		!strings.Contains(lines[2], "my-host:/Users/m/proj (this checkout)") {
		t.Errorf("loser line = %q", lines[2])
	}
	// The variable-length checkout name comes last, after the date.
	for i, d := range []int64{2000000000, 1000000000} {
		date := time.Unix(d, 0).Format("2006-01-02 15:04")
		if strings.Index(lines[i+1], date) < 0 || strings.Index(lines[i+1], date) > strings.Index(lines[i+1], "host:/Users/m/proj") {
			t.Errorf("line %d does not end with the checkout name: %q", i+1, lines[i+1])
		}
	}
	if lines[3] != "your push of main is now sync-conflict/myid/main" {
		t.Errorf("your-push line = %q", lines[3])
	}
}

func TestDivergedBlockSkipsIdenticalValue(t *testing.T) {
	t.Parallel()
	var buf strings.Builder

	// A and B push the same commit; C diverges and loses. A's entry has the
	// same value as the winner, so it has no conflict ref and must be omitted.
	events := []eventlog.Event{
		{ID: "eA", Checkout: "A", Date: 1,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "1111111aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")}}},
		{ID: "eB", Checkout: "B", Date: 3,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "1111111aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")}}},
		{ID: "eC", Checkout: "C", Name: "chost:/c", Date: 2,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "2222222bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")}}},
	}
	v := eventlog.Combine(events, noAncestry{})
	(&cache{self: "C", stderr: &buf}).diverged(v, testRef(t, "refs/heads/main"))

	out := buf.String()
	if !strings.Contains(out, "main diverged") {
		t.Fatalf("missing header:\n%s", out)
	}
	if strings.Contains(out, "sync-conflict/A/main") {
		t.Fatalf("listed an entry without a conflict ref:\n%s", out)
	}
	if !strings.Contains(out, "sync-conflict/C/main") || !strings.Contains(out, "chost:/c (this checkout)") {
		t.Fatalf("missing conflict entry sync-conflict/C/main:\n%s", out)
	}
	if !strings.Contains(out, "your push of main is now sync-conflict/C/main") {
		t.Fatalf("missing your-push line:\n%s", out)
	}
}

// TestDivergedShortID: conflict refs and unnamed pushers show short IDs.
func TestDivergedShortID(t *testing.T) {
	t.Parallel()
	var buf strings.Builder
	idA, idB := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	events := []eventlog.Event{
		{ID: "e1", Checkout: idA, Date: 2,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "1111111aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")}}},
		{ID: "e2", Checkout: idB, Date: 1,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "2222222bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")}}},
	}
	v := eventlog.Combine(events, noAncestry{})
	(&cache{self: idB, stderr: &buf}).diverged(v, testRef(t, "refs/heads/main"))
	out := buf.String()
	if strings.Contains(out, idA) || strings.Contains(out, idB) {
		t.Fatalf("full checkout ID shown:\n%s", out)
	}
	if !strings.Contains(out, "  01234567\n") || !strings.Contains(out, "  fedcba98 (this checkout)\n") ||
		!strings.Contains(out, "your push of main is now sync-conflict/fedcba98/main\n") {
		t.Fatalf("short IDs missing:\n%s", out)
	}
}

func TestDivergedAlignsNonASCII(t *testing.T) {
	t.Parallel()
	var buf strings.Builder

	events := []eventlog.Event{
		{ID: "e1", Checkout: "myid", Name: "host:/Müller", Date: 2000000000,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "1111111aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")}}},
		{ID: "e2", Checkout: "other", Name: "host:/b", Date: 1000000000,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "9999999bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")}}},
	}
	v := eventlog.Combine(events, noAncestry{})
	(&cache{self: "myid", stderr: &buf}).diverged(v, testRef(t, "refs/heads/main"))

	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("block has %d lines:\n%s", len(lines), buf.String())
	}
	date := func(sec int64) string { return time.Unix(sec, 0).Format("2006-01-02 15:04") }
	// Only the ref column is padded: the name (here with "Müller") ends the line.
	want := []string{
		fmt.Sprintf("  %-24s  %s  %s  %s", "main", "1111111", date(2000000000), "host:/Müller (this checkout)"),
		fmt.Sprintf("  %-24s  %s  %s  %s", "sync-conflict/other/main", "9999999", date(1000000000), "host:/b"),
	}
	for i, w := range want {
		if lines[i+1] != w {
			t.Errorf("line %d = %q, want %q", i+1, lines[i+1], w)
		}
	}
}

func TestDivergedQuiet(t *testing.T) {
	t.Parallel()
	var buf strings.Builder

	events := []eventlog.Event{
		{ID: "e1", Checkout: "other", Name: "other-host:/Users/m/proj", Date: 2000000000,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "9999999aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")}}},
		{ID: "e2", Checkout: "myid", Name: "my-host:/Users/m/proj", Date: 1000000000,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "1111111bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")}}},
	}
	v := eventlog.Combine(events, noAncestry{})
	(&cache{self: "myid", quiet: true, stderr: &buf}).diverged(v, testRef(t, "refs/heads/main"))
	if buf.String() != "" {
		t.Fatalf("quiet block printed: %q", buf.String())
	}
}

func TestOneLevelRefRejected(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a := newCheckout(t, filepath.Join(root, "a"), f)
	a.commit("x")
	a.mustPush(branch("main"))
	for _, dst := range []string{"refs/stash", "refs/x", "refs/heads"} {
		if err := a.push(pushSpec{"refs/heads/main", dst}); err == nil || !strings.Contains(err.Error(), "funny refname") {
			t.Fatalf("push to %s: %v", dst, err)
		}
	}
}

func TestSetHeadSkipsConflictRefs(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	repo := filepath.Join(root, "repo")
	gitIn(t, root, "init", "-q", "--bare", repo)
	g := git.Bare(repo).With("GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@e",
		"GIT_AUTHOR_DATE=1760000000 +0000", "GIT_COMMITTER_NAME=T",
		"GIT_COMMITTER_EMAIL=t@e", "GIT_COMMITTER_DATE=1760000000 +0000")
	tree, err := g.Run("mktree")
	if err != nil {
		t.Fatal(err)
	}
	commit := func(msg string) string {
		id, err := g.Pipe(msg+"\n", "commit-tree", tree)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	c1, c2, c3 := commit("1"), commit("2"), commit("3")
	if _, err := g.Run("update-ref", "refs/heads/sync-conflict/B/a", c2); err != nil {
		t.Fatal(err)
	}
	v := eventlog.Combine([]eventlog.Event{
		{ID: "e1", Checkout: "B", Date: 1, Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/a"), Value: testValue(t, c2)}}},
		{ID: "e2", Checkout: "A", Date: 2, Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/a"), Value: testValue(t, c1)}}},
		{ID: "e3", Checkout: "A", Date: 2, Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/z"), Value: testValue(t, c3)}}},
	}, noAncestry{})
	if _, ok := v.Conflicts[testRef(t, "refs/heads/sync-conflict/B/a")]; !ok {
		t.Fatalf("view has no conflict ref sync-conflict/B/a: %v", v.Conflicts)
	}
	cur, err := refs(g)
	if err != nil {
		t.Fatal(err)
	}
	if head, ok, err := setHead(g, v, cur.view); err != nil {
		t.Fatal(err)
	} else if ok {
		t.Fatalf("HEAD set to %s, want none", head)
	}
}

// TestHeadKeepsTargetWithoutStoredBranch: if the branch HEAD should point to
// cannot be stored and there is no other, the cache's HEAD stays as it is.
func TestHeadKeepsTargetWithoutStoredBranch(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := filepath.Join(root, "folder")
	if _, err := folder.Create(f, "sha1"); err != nil {
		t.Fatal(err)
	}
	a, b := newCheckout(t, filepath.Join(root, "a"), f), newCheckout(t, filepath.Join(root, "b"), f)
	h := b.session()
	defer h.close()
	if err := h.refresh(); err != nil {
		t.Fatal(err)
	}
	head := func() string {
		out, err := h.c.Run("symbolic-ref", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := head()
	lock := filepath.Join(h.c.dir, "refs", "heads", "trunk.lock")
	if err := os.WriteFile(lock, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	a.commit("x")
	a.mustPush(pushSpec{"refs/heads/main", "refs/heads/trunk"})
	if err := h.refresh(); err != nil {
		t.Fatal(err)
	}
	if got := head(); got != before {
		t.Fatalf("HEAD = %s with trunk not stored, want %s as before", got, before)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if err := h.refresh(); err != nil {
		t.Fatal(err)
	}
	if got := head(); got != "refs/heads/trunk" {
		t.Fatalf("HEAD = %s with trunk stored", got)
	}
}

// TestClashStatus: a pushed name must be shown as itself and must not hide a
// clashing shown name, unless the push deletes that name.
func TestClashStatus(t *testing.T) {
	t.Parallel()
	c1, c2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	set := func(ref, value string, replaces ...string) eventlog.Change {
		return eventlog.Change{Ref: testRef(t, ref), Value: testValue(t, value), Replaces: replaces}
	}
	del := func(ref string, replaces ...string) eventlog.Change {
		return eventlog.Change{Ref: testRef(t, ref), Value: eventlog.DeleteValue(), Replaces: replaces}
	}
	for _, tc := range []struct {
		name    string
		pre     []eventlog.Event
		push    eventlog.Event
		dst     string
		deleted []string
		want    string
	}{
		{"no clash", []eventlog.Event{{ID: "e1", Checkout: "A", Date: 1, Changes: []eventlog.Change{set("refs/heads/main", c1)}}},
			eventlog.Event{Checkout: "A", Date: 2, Changes: []eventlog.Change{set("refs/heads/feature", c1)}}, "refs/heads/feature", nil, ""},
		{"hides shown", []eventlog.Event{{ID: "e1", Checkout: "A", Date: 1, Changes: []eventlog.Change{set("refs/heads/tmp/a", c1)}}},
			eventlog.Event{Checkout: "A", Date: 2, Changes: []eventlog.Change{set("refs/heads/tmp", c1)}}, "refs/heads/tmp", nil, "'refs/heads/tmp/a' exists"},
		{"case", []eventlog.Event{{ID: "e1", Checkout: "A", Date: 1, Changes: []eventlog.Change{set("refs/heads/Topic", c1)}}},
			eventlog.Event{Checkout: "A", Date: 2, Changes: []eventlog.Change{set("refs/heads/topic", c1)}}, "refs/heads/topic", nil, "'refs/heads/Topic' exists"},
		{"loses tie", []eventlog.Event{{ID: "e1", Checkout: "A", Date: 2, Changes: []eventlog.Change{set("refs/heads/tmp/a", c1)}}},
			eventlog.Event{Checkout: "B", Date: 2, Changes: []eventlog.Change{set("refs/heads/tmp", c1)}}, "refs/heads/tmp", nil, "'refs/heads/tmp/a' exists"},
		{"dropped", []eventlog.Event{{ID: "e1", Checkout: "A", Date: 2, Changes: []eventlog.Change{set("refs/heads/tmp/a", c1), set("refs/heads/sync-conflict/B/tmp", c1)}}},
			eventlog.Event{Checkout: "B", Date: 2, Changes: []eventlog.Change{set("refs/heads/tmp", c1)}}, "refs/heads/tmp", nil, "'refs/heads/tmp/a' exists"},
		{"deletes the clash", []eventlog.Event{{ID: "e1", Checkout: "A", Date: 1, Changes: []eventlog.Change{set("refs/heads/tmp/a", c1)}}},
			eventlog.Event{Checkout: "A", Date: 2, Changes: []eventlog.Change{set("refs/heads/tmp", c1), del("refs/heads/tmp/a", "e1")}}, "refs/heads/tmp", []string{"refs/heads/tmp/a"}, ""},
		{"both new", nil,
			eventlog.Event{Checkout: "A", Date: 2, Changes: []eventlog.Change{set("refs/heads/tmp", c1), set("refs/heads/tmp/a", c1)}}, "refs/heads/tmp/a", nil, "'refs/heads/tmp' exists"},
		{"merge drops conflict ref", []eventlog.Event{
			{ID: "e1", Checkout: "A", Date: 1, Changes: []eventlog.Change{set("refs/heads/main", c1)}},
			{ID: "e2", Checkout: "B", Date: 1, Changes: []eventlog.Change{set("refs/heads/main", c2)}}},
			eventlog.Event{Checkout: "A", Date: 2, Changes: []eventlog.Change{set("refs/heads/main", c1, "e1", "e2")}}, "refs/heads/main", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.push.ID = "pending"
			pre := eventlog.Combine(tc.pre, noAncestry{})
			post := eventlog.Combine(append(slices.Clip(tc.pre), tc.push), noAncestry{})
			deleted := map[eventlog.RefName]bool{}
			for _, d := range tc.deleted {
				deleted[testRef(t, d)] = true
			}
			if tc.name == "dropped" && len(post.Dropped) != 1 {
				t.Fatalf("dropped = %v, want one", post.Dropped)
			}
			got := clashStatus(testRef(t, tc.dst), pre, post, deleted)
			if tc.want == "" && got != "" || !strings.Contains(got, tc.want) {
				t.Fatalf("clashStatus = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestClashes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"refs/heads/tmp", "refs/heads/tmp", true},
		{"refs/heads/tmp", "refs/heads/tmp/a", true},
		{"refs/heads/tmp/a", "refs/heads/tmp", true},
		{"refs/heads/Topic", "refs/heads/topic", true},
		{"refs/heads/Team/x", "refs/heads/team/y", true},
		{"refs/heads/tmp", "refs/heads/tmp-1/a", false},
		{"refs/heads/tmp/a", "refs/heads/tmp/b", false},
		{"refs/heads/tmp", "refs/tags/tmp", false},
	} {
		if got := eventlog.Clashes(testRef(t, tc.a), testRef(t, tc.b)); got != tc.want {
			t.Errorf("Clashes(%s, %s) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestPickHead(t *testing.T) {
	t.Parallel()
	feature := testRef(t, "refs/heads/feature")
	zeta := testRef(t, "refs/heads/zeta")
	alpha := testRef(t, "refs/heads/alpha")
	main := testRef(t, "refs/heads/main")
	for _, tc := range []struct {
		name     string
		branches []eventlog.RefName
		prefer   eventlog.RefName
		want     eventlog.RefName
	}{
		{"first sorted", []eventlog.RefName{zeta, alpha}, eventlog.RefName{}, alpha},
		{"only", []eventlog.RefName{zeta, feature}, eventlog.RefName{}, feature},
		{"main", []eventlog.RefName{zeta, main, alpha}, eventlog.RefName{}, main},
		{"prefer", []eventlog.RefName{zeta, main, alpha}, zeta, zeta},
		{"missing prefer", []eventlog.RefName{zeta, alpha}, main, alpha},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := pickHead(tc.branches, tc.prefer)
			if !ok || got != tc.want {
				t.Fatalf("pickHead = %q, %v; want %q", got, ok, tc.want)
			}
		})
	}
	if _, ok := pickHead(nil, eventlog.RefName{}); ok {
		t.Fatal("pickHead with no branches succeeded")
	}
}

func TestOptionVerbosity(t *testing.T) {
	t.Parallel()
	h := &helper{}
	if got := h.option("verbosity 0"); got != "ok" || !h.quiet {
		t.Fatalf("option verbosity 0 = %q, quiet = %v", got, h.quiet)
	}
	if got := h.option("verbosity 1"); got != "ok" || h.quiet || h.verbose {
		t.Fatalf("option verbosity 1 = %q, quiet = %v", got, h.quiet)
	}
	if got := h.option("verbosity 2"); got != "ok" || h.quiet || !h.verbose {
		t.Fatalf("option verbosity 2 = %q, verbose = %v", got, h.verbose)
	}
	if got := h.option("verbosity x"); got != "unsupported" {
		t.Fatalf("option verbosity x = %q", got)
	}
}

func TestOptionForceIfIncludes(t *testing.T) {
	t.Parallel()
	h := &helper{}
	if got := h.option("force-if-includes true"); got != "ok" {
		t.Fatalf("option force-if-includes = %q, want ok", got)
	}
}

// TestListForPushOmitsHEAD: push advertising is stable and excludes HEAD.
func TestListForPushOmitsHEAD(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a := newCheckout(t, filepath.Join(root, "a"), f)
	a.commit("x")
	a.mustPush(branch("main"))

	h := a.session()
	defer h.close()
	one, two := listForPush(t, h), listForPush(t, h)
	if !maps.Equal(one, two) {
		t.Fatalf("list for-push differs:\n%v\n%v", one, two)
	}
	if _, ok := one["HEAD"]; ok {
		t.Fatalf("list for-push advertises HEAD: %v", one)
	}
	if got := list(t, h)["HEAD"]; got != "@refs/heads/main" {
		t.Fatalf("list HEAD = %q, want @refs/heads/main", got)
	}
}

// TestListForPushImportsObjects: advertised objects are copied into the
// working repo so Git's own push checks can use them.
func TestListForPushImportsObjects(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a := newCheckout(t, filepath.Join(root, "a"), f)
	x := a.commit("x")
	a.mustPush(branch("main"))

	b := newCheckout(t, filepath.Join(root, "b"), f)
	h := b.session()
	defer h.close()
	listForPush(t, h)
	gitIn(t, b.dir, "cat-file", "-e", x+"^{commit}")
}

// TestImportAlternatesMergesInherited: an inherited alternate stays visible.
func TestImportAlternatesMergesInherited(t *testing.T) {
	root := isolate(t)
	inherited := filepath.Join(root, "inherited")
	if err := os.MkdirAll(inherited, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_ALTERNATE_OBJECT_DIRECTORIES", inherited)
	cacheDir := filepath.Join(root, "cache")
	if err := os.MkdirAll(filepath.Join(cacheDir, "objects"), 0o777); err != nil {
		t.Fatal(err)
	}
	h := &helper{f: folder.Folder(filepath.Join(root, "folder")), c: &cache{dir: cacheDir}}
	want := []string{inherited, filepath.Join(cacheDir, "objects")}
	got, err := h.importAlternates()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("alternates = %v, want %v", got, want)
	}
}

// TestImportObjectsOfManyRefs: Windows limits a command line to 32,767
// characters, about 780 object IDs.
func TestImportObjectsOfManyRefs(t *testing.T) {
	t.Parallel()
	root := isolate(t)
	a := newCheckout(t, filepath.Join(root, "a"), filepath.Join(root, "folder"))
	x := a.commit("x")
	a.mustPush(branch("main"))
	h := a.session()
	defer h.close()
	listForPush(t, h)
	if err := h.importObjects(slices.Repeat([]string{x}, 1000)); err != nil {
		t.Fatal(err)
	}
}
