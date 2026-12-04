package helper

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/folder"
)

// isolate gives the test its own Git config, where bare repos need an explicit --git-dir.
func isolate(t *testing.T) string {
	root := t.TempDir()
	cfg := filepath.Join(root, "gitconfig")
	os.WriteFile(cfg, []byte("[user]\nname = T\nemail = t@example.com\n[init]\ndefaultBranch = main\n[safe]\nbareRepository = explicit\n"), 0o666)
	t.Setenv("HOME", root)
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_DIR", "")
	return root
}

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

// checkout is a working repo with the remote origin on a folder.
type checkout struct {
	t           *testing.T
	dir, folder string
}

func newCheckout(t *testing.T, dir, folder string, initArgs ...string) checkout {
	gitIn(t, filepath.Dir(dir), append(append([]string{"init", "-q"}, initArgs...), dir)...)
	gitIn(t, dir, "remote", "add", "origin", "syncfolder::"+folder)
	return checkout{t, dir, folder}
}

func (c checkout) commit(msg string) string {
	gitIn(c.t, c.dir, "commit", "-q", "--allow-empty", "-m", msg)
	return gitIn(c.t, c.dir, "rev-parse", "HEAD")
}

func (c checkout) id() string { return gitIn(c.t, c.dir, "config", "remote.origin.syncfolderid") }

// session starts a helper session as Git would for this checkout.
func (c checkout) session() *helper {
	c.t.Helper()
	c.t.Setenv("GIT_DIR", filepath.Join(c.dir, ".git"))
	h, err := newHelper("origin", c.folder)
	if err != nil {
		c.t.Fatal(err)
	}
	return h
}

// list returns what "list for-push" shows in a session.
func list(t *testing.T, h *helper) map[string]string {
	t.Helper()
	var b strings.Builder
	if err := h.list(&b); err != nil {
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
	list(c.t, h)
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
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			root := isolate(t)
			f := folder.Folder(filepath.Join(root, "folder"))
			a := newCheckout(t, filepath.Join(root, "a"), string(f), "--object-format="+format)
			x := a.commit("x")
			gitIn(t, a.dir, "branch", "feature")
			a.mustPush(branch("feature"))
			expectRefs(t, a.list(), map[string]string{"refs/heads/feature": x})
			a.mustPush(branch("main"))

			id := a.id()
			if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(id) || gitIn(t, a.dir, "config", "remote.origin.prune") != "true" {
				t.Fatalf("checkout ID %q or prune not set", id)
			}
			for _, p := range []string{"README.txt", folder.MarkerPrefix + "v1-" + format, id + ".git/refs/syncfolder/log", id + ".git/refs/heads/main", id + ".git/refs/heads/feature"} {
				if _, err := os.Stat(f.Path(p)); err != nil {
					t.Fatal(err)
				}
			}
			if head, _ := os.ReadFile(f.Path(id+".git", "HEAD")); string(head) != "ref: refs/heads/main\n" {
				t.Fatalf("checkout repo HEAD = %q", head)
			}
			if _, err := os.Stat(filepath.Join(a.dir, ".git", "syncfolder", id, "HEAD")); err != nil {
				t.Fatal(err)
			}
			log := gitIn(t, root, "--git-dir="+f.Path(id+".git"), "log", "--format=%B", "-1", "refs/syncfolder/log")
			if !strings.Contains(log, "HEAD refs/heads/main replaces\nrefs/heads/main "+x+" replaces") {
				t.Fatalf("event message %q", log)
			}

			b := newCheckout(t, filepath.Join(root, "b"), string(f), "--object-format="+format, "--ref-format=reftable")
			expectRefs(t, b.list(), map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": x, "refs/heads/feature": x})
		})
	}
}

func TestConcurrentPushesConflict(t *testing.T) {
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a, b := newCheckout(t, filepath.Join(root, "a"), f), newCheckout(t, filepath.Join(root, "b"), f)
	x, y := a.commit("x"), b.commit("y")

	hb := b.session()
	list(t, hb)
	a.mustPush(branch("main"))
	t.Setenv("GIT_DIR", filepath.Join(b.dir, ".git"))
	if err := hb.apply([]pushSpec{branch("main")}); err != nil {
		t.Fatal(err)
	}
	hb.close()

	idA, idB := a.id(), b.id()
	va, vb := a.list(), b.list()
	// Both checkouts agree on the winner; the loser's commit is the conflict
	// branch named after its own checkout ID.
	winner, loser, loserID := x, y, idB
	if va["refs/heads/main"] != x {
		winner, loser, loserID = y, x, idA
	}
	want := map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": winner, "refs/heads/main-" + loserID: loser}
	expectRefs(t, va, want)
	expectRefs(t, vb, want)

	// A conflict branch accepts only deletes.
	if err := b.push(pushSpec{"refs/heads/main", "refs/heads/main-" + loserID}); err == nil || !strings.Contains(err.Error(), "merge it into refs/heads/main") {
		t.Fatalf("push to conflict name: %v", err)
	}
	// The loser deletes its own conflict branch, converging on the winner.
	b.mustPush(pushSpec{"", "refs/heads/main-" + loserID})
	expectRefs(t, a.list(), map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": winner})
}

func TestPresenceCheckKeepsEarlierState(t *testing.T) {
	root := isolate(t)
	f := folder.Folder(filepath.Join(root, "folder"))
	a, b := newCheckout(t, filepath.Join(root, "a"), string(f)), newCheckout(t, filepath.Join(root, "b"), string(f))
	x := a.commit("x")
	a.mustPush(branch("main"))
	expectRefs(t, b.list(), map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": x})

	before, _ := filepath.Glob(f.Path("objects", "pack", "*"))
	y := a.commit("y")
	a.mustPush(branch("main"))
	after, _ := filepath.Glob(f.Path("objects", "pack", "*"))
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
	root := isolate(t)
	a := newCheckout(t, filepath.Join(root, "a"), filepath.Join(root, "folder"))
	a.commit("x")
	h := a.session()
	defer h.close()
	list(t, h)
	h.dryRun = true
	if err := h.apply([]pushSpec{branch("main")}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(a.folder); !os.IsNotExist(err) {
		t.Fatalf("folder created: %v", err)
	}
}

func TestPushRefusals(t *testing.T) {
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a := newCheckout(t, filepath.Join(root, "a"), f)
	a.commit("x")
	a.mustPush(branch("main"))
	if err := a.push(pushSpec{"refs/heads/main", "refs/syncfolder/log"}); err == nil {
		t.Fatal("push to refs/syncfolder succeeded")
	}
	c := newCheckout(t, filepath.Join(root, "c"), f, "--object-format=sha256")
	c.commit("y")
	if err := c.push(branch("main")); err == nil || !strings.Contains(err.Error(), "sha1") {
		t.Fatalf("push with another object format: %v", err)
	}
	t.Setenv("GIT_DIR", "")
	h, _ := newHelper("syncfolder::"+f, f)
	defer h.close()
	list(t, h)
	if err := h.apply([]pushSpec{branch("main")}); err == nil {
		t.Fatal("anonymous push succeeded")
	}
}

func TestCopiedCheckoutTakesNewID(t *testing.T) {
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
	z := a2.commit("z")
	a2.mustPush(branch("main"))

	// The sync tool lets a's copy of the shared checkout repo win.
	os.RemoveAll(f2.Path(id + ".git"))
	copyTree(t, f1.Path(id+".git"), f2.Path(id+".git"))
	copyTree(t, f1.Path("objects"), f2.Path("objects"))

	expectRefs(t, a2.list(), map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": y})
	gitIn(t, a2.dir, "branch", "feature")
	a2.mustPush(branch("feature"))
	newID := a2.id()
	if newID == id {
		t.Fatal("copied checkout kept its ID")
	}
	if _, err := os.Stat(filepath.Join(a2.dir, ".git", "syncfolder", id)); !os.IsNotExist(err) {
		t.Fatalf("old cache kept: %v", err)
	}
	// Both commits survive: the newest is main, the loser's commit is a
	// conflict branch named after its checkout ID.
	refs := a2.list()
	if refs["refs/heads/main"] == z {
		expectRefs(t, refs, map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": z, "refs/heads/main-" + id: y, "refs/heads/feature": z})
	} else {
		expectRefs(t, refs, map[string]string{"HEAD": "@refs/heads/main", "refs/heads/main": y, "refs/heads/main-" + newID: z, "refs/heads/feature": z})
	}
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

func TestStaleLocksDoNotBlockPush(t *testing.T) {
	root := isolate(t)
	f := folder.Folder(filepath.Join(root, "folder"))
	a := newCheckout(t, filepath.Join(root, "a"), string(f))
	a.commit("x")
	a.mustPush(branch("main"))
	own := f.Path(a.id() + ".git")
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
