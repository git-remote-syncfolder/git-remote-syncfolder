package helper

import (
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/eventlog"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/folder"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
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
			for _, p := range []string{"README.txt", folder.MarkerPrefix + "v2-" + format, id + ".git/refs/syncfolder/log", id + ".git/refs/heads/main", id + ".git/refs/heads/feature"} {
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
			log := gitIn(t, root, "--git-dir="+f.Path(id+".git"), "log", "--format=%B", "refs/syncfolder/log")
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

func TestConcurrentPushesConflict(t *testing.T) {
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a, b := newCheckout(t, filepath.Join(root, "a"), f), newCheckout(t, filepath.Join(root, "b"), f)
	x, y := a.commit("x"), b.commit("y")

	hb := b.session()
	listForPush(t, hb)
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

// TestCopiedCheckoutLostDeleteFreesName: a lost delete pushed again by a
// copied checkout frees the name for the push that carries it.
func TestCopiedCheckoutLostDeleteFreesName(t *testing.T) {
	root := isolate(t)
	f1, f2 := folder.Folder(filepath.Join(root, "f1")), folder.Folder(filepath.Join(root, "f2"))
	a := newCheckout(t, filepath.Join(root, "a"), string(f1))
	x := a.commit("x")
	a.mustPush(branch("main"))
	gitIn(t, a.dir, "branch", "tmp/a", x)
	a.mustPush(branch("tmp/a"))
	id := a.id()

	copyTree(t, a.dir, filepath.Join(root, "a2"))
	copyTree(t, string(f1), string(f2))
	a2 := checkout{t, filepath.Join(root, "a2"), string(f2)}
	gitIn(t, a2.dir, "remote", "set-url", "origin", "syncfolder::"+string(f2))
	a2.mustPush(pushSpec{"", "refs/heads/tmp/a"})

	// The sync tool lets a's copy of the shared checkout repo win, losing the delete.
	gitIn(t, a.dir, "branch", "other", x)
	a.mustPush(branch("other"))
	os.RemoveAll(f2.Path(id + ".git"))
	copyTree(t, f1.Path(id+".git"), f2.Path(id+".git"))
	copyTree(t, string(f1), string(f2))

	a2.mustPush(pushSpec{"refs/heads/main", "refs/heads/tmp"})
	refs := a2.list()
	if _, ok := refs["refs/heads/tmp/a"]; ok || refs["refs/heads/tmp"] != x {
		t.Fatalf("refs = %v, want tmp at %s and no tmp/a", refs, x)
	}
}

// TestConflictDeleteKeepsShownClash: deleting a conflict name does not free
// the shown ref's name for a clashing push.
func TestConflictDeleteKeepsShownClash(t *testing.T) {
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a, b := newCheckout(t, filepath.Join(root, "a"), f), newCheckout(t, filepath.Join(root, "b"), f)
	a.commit("x")
	b.commit("y")

	// b's session lists before a pushes, so b's push is concurrent.
	t.Setenv("GIT_DIR", filepath.Join(b.dir, ".git"))
	hb, err := newHelper("origin", f)
	if err != nil {
		t.Fatal(err)
	}
	listForPush(t, hb)
	t.Setenv("GIT_DIR", filepath.Join(a.dir, ".git"))
	a.mustPush(branch("main"))
	t.Setenv("GIT_DIR", filepath.Join(b.dir, ".git"))
	if err := hb.apply([]pushSpec{branch("main")}); err != nil {
		t.Fatal(err)
	}
	hb.close()

	before := a.list()
	loser := ""
	for r := range before {
		if strings.HasPrefix(r, "refs/heads/main-") {
			loser = r
		}
	}
	if loser == "" {
		t.Fatalf("no conflict name: %v", before)
	}
	time.Sleep(1100 * time.Millisecond)
	err = a.push(pushSpec{"", loser}, pushSpec{"refs/heads/main", "refs/heads/main/x"})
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
	root := isolate(t)
	f := folder.Folder(filepath.Join(root, "folder"))
	a := newCheckout(t, filepath.Join(root, "a"), string(f))
	a.commit("x")
	a.mustPush(branch("main"))

	own := f.Path(a.id() + ".git")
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

	old := stderr
	var buf strings.Builder
	stderr = &buf
	defer func() { stderr = old }()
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

// noAncestry is an ancestry where nothing contains anything, so every entry is live.
type noAncestry struct{}

func (noAncestry) IsAncestor(a, b eventlog.OID) bool { return false }

func (noAncestry) Commits(ids []eventlog.OID) (map[eventlog.OID]bool, error) {
	res := make(map[eventlog.OID]bool, len(ids))
	for _, id := range ids {
		res[id] = true
	}
	return res, nil
}

func combine(t *testing.T, events []eventlog.Event, a eventlog.Ancestry) eventlog.View {
	t.Helper()
	v, err := eventlog.Combine(events, a)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func (noAncestry) Independent(values []eventlog.OID) []eventlog.OID {
	var res []eventlog.OID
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
	want := host + ":" + dir
	t.Setenv("GIT_WORK_TREE", a.dir)
	a.mustPush(branch("main"))
	id := a.id()

	// The event commit is authored as <hostname>:<working tree>.
	if got := gitIn(t, root, "--git-dir="+folder.Folder(f).Path(id+".git"), "log", "--format=%an", "-1", "refs/syncfolder/log"); got != want {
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
	if got := checkoutName("", "/Users/m/wt"); got != "/Users/m/wt" {
		t.Errorf("name without host = %q", got)
	}
	if got := checkoutName("host", "/Users/m/wt"); got != "host:/Users/m/wt" {
		t.Errorf("name with host = %q", got)
	}
}

func TestLogTreatsLegacyNameAsNone(t *testing.T) {
	root := isolate(t)
	repo := filepath.Join(root, "repo")
	gitIn(t, root, "init", "-q", "--bare", repo)
	g := git.Bare(repo)
	tree, err := g.Run("mktree")
	if err != nil {
		t.Fatal(err)
	}
	legacy := g.With("GIT_AUTHOR_NAME=git-remote-syncfolder", "GIT_AUTHOR_EMAIL=legacy",
		"GIT_AUTHOR_DATE=1760000000 +0000", "GIT_COMMITTER_NAME=git-remote-syncfolder",
		"GIT_COMMITTER_EMAIL=legacy", "GIT_COMMITTER_DATE=1760000000 +0000")
	commit, err := legacy.Pipe("refs/heads/main updated to "+strings.Repeat("a", 40)+"\n", "commit-tree", tree)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run("update-ref", "refs/syncfolder/log", commit); err != nil {
		t.Fatal(err)
	}

	c := &cache{Repo: git.Bare(repo)}
	evs, err := c.log("checkout", "refs/syncfolder/log")
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].Name != "" || evs[0].Checkout != "checkout" || evs[0].Changes[0].Value.String() != strings.Repeat("a", 40) {
		t.Fatalf("events = %+v", evs)
	}
}

func TestOpenCacheRecoversBrokenRefs(t *testing.T) {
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

	old := stderr
	var buf strings.Builder
	stderr = &buf
	defer func() { stderr = old }()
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
	root := isolate(t)
	dir := filepath.Join(root, "cache")
	gitIn(t, root, "init", "-q", "--bare", dir)
	g := git.Bare(dir)
	tree, err := g.Run("mktree")
	if err != nil {
		t.Fatal(err)
	}
	commit, err := g.Pipe("x\n", "commit-tree", tree)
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

func TestInvalidCheckoutIDIsReplaced(t *testing.T) {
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

func TestRefsHideReservedNamespace(t *testing.T) {
	root := isolate(t)
	for i, reserved := range []string{"refs/syncfolder", "refs/SyncFolder"} {
		repo := filepath.Join(root, fmt.Sprintf("repo%d", i))
		gitIn(t, root, "init", "-q", "--bare", repo)
		g := git.Bare(repo)
		tree, err := g.Run("mktree")
		if err != nil {
			t.Fatal(err)
		}
		commit, err := g.Pipe("x\n", "commit-tree", tree)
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
		for ref := range got {
			if ref.String() == reserved {
				t.Fatalf("refs() exposed %s: %v", reserved, got)
			}
		}
		if got[testRef(t, "refs/heads/main")].String() != commit {
			t.Fatalf("refs = %v", got)
		}
	}
}

func TestLogRejectsInvalidEvents(t *testing.T) {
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
		if _, err := g.Run("update-ref", "refs/syncfolder/log", commit); err != nil {
			t.Fatal(err)
		}
		c := &cache{Repo: git.Bare(repo)}
		if _, err := c.log("checkout", "refs/syncfolder/log"); err == nil {
			t.Errorf("event %q accepted", strings.TrimSpace(msg))
		}
	}
}

func TestCachedUnreadablePeerLogIsSkipped(t *testing.T) {
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a := newCheckout(t, filepath.Join(root, "a"), f)
	x := a.commit("x")
	a.mustPush(branch("main"))
	b := newCheckout(t, filepath.Join(root, "b"), f)
	b.list()

	id := a.id()
	repo := folder.Folder(f).Path(id + ".git")
	head := strings.TrimSpace(gitIn(t, root, "--git-dir="+repo, "rev-parse", "refs/syncfolder/log"))
	tree := strings.TrimSpace(gitIn(t, root, "--git-dir="+repo, "rev-parse", head+"^{tree}"))
	bad := strings.TrimSpace(gitIn(t, root, "--git-dir="+repo, "commit-tree", tree, "-m", "packed-refs updated to "+x))
	gitIn(t, root, "--git-dir="+repo, "update-ref", "refs/syncfolder/log", bad)
	cache := git.Bare(filepath.Join(b.dir, ".git", "syncfolder", b.id()))
	if _, err := cache.Run("fetch", "-q", repo, "+refs/syncfolder/log:"+logsPrefix+id); err != nil {
		t.Fatal(err)
	}

	old := stderr
	var buf strings.Builder
	stderr = &buf
	defer func() { stderr = old }()
	h := b.session()
	defer h.close()
	if err := h.refresh(); err != nil {
		t.Fatalf("refresh with unreadable peer log: %v", err)
	}
	if !strings.Contains(buf.String(), "unreadable log") {
		t.Fatalf("missing warning: %q", buf.String())
	}
}

// commitsExcept is noAncestry where the given values are not commits.
type commitsExcept struct {
	noAncestry
	not eventlog.OID
}

func (c commitsExcept) Commits(ids []eventlog.OID) (map[eventlog.OID]bool, error) {
	res, _ := c.noAncestry.Commits(ids)
	res[c.not] = false
	return res, nil
}

// TestPrintStatus: every shown ref says who pushed it, and each one that is not
// a plain push says why it exists; hidden refs say why they are hidden.
func TestPrintStatus(t *testing.T) {
	idA, idB := strings.Repeat("a", 32), strings.Repeat("b", 32)
	c1, c2, tree := strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("3", 40)
	ch := func(ref, value string) eventlog.Change {
		return eventlog.Change{Ref: testRef(t, ref), Value: testValue(t, value)}
	}
	events := []eventlog.Event{
		{ID: "e1", Checkout: idA, Name: "hostA:/a\x1b", Date: 100, Changes: []eventlog.Change{
			ch("HEAD", "refs/heads/main"), ch("refs/heads/main", c1), ch("refs/heads/b/b", c1)}},
		{ID: "e2", Checkout: idB, Date: 200, Changes: []eventlog.Change{
			ch("refs/heads/main", c2), ch("refs/heads/b", c1), ch("refs/heads/t", tree)}},
	}
	oid, err := eventlog.ParseOID(tree, "sha1")
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	printStatus(&b, combine(t, events, commitsExcept{not: oid}), idA)
	date := func(d int64) string { return time.Unix(d, 0).Format("2006-01-02 15:04") }
	width := len("main-" + idA)
	row := func(name, value string, d int64, by string) string {
		return name + strings.Repeat(" ", width-len(name)) + "  " + value + "  " + date(d) + "  " + by + "\n"
	}
	want := "HEAD -> main\n" +
		row("b", "1111111", 200, idB) +
		row("b-"+idA+"/b", "1111111", 100, "hostA:/a? (this checkout)") +
		"    renamed: b/b clashes with b, a newer push; delete it or push it under another name\n" +
		row("main", "2222222", 200, idB) +
		"    diverged: this push wins over main-" + idA + "\n" +
		row("main-"+idA, "1111111", 100, "hostA:/a? (this checkout)") +
		"    diverged from main: merge it into main, then delete it\n" +
		"\nnot shown:\n" +
		"  refs/heads/t: it holds a non-commit, which a server would reject\n"
	if got := b.String(); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// TestPrintStatusRenamedWinner: a conflict name of a renamed winner points at
// the shown name, since the renamed one accepts no merge.
func TestPrintStatusRenamedWinner(t *testing.T) {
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
	printStatus(&b, combine(t, events, noAncestry{}), idB)
	out := b.String()
	for _, want := range []string{
		"\n    diverged: this push wins over b-" + idA + "/b-" + idA + "\n    renamed: b/b clashes with b, a newer push; delete it or push it under another name\n",
		"\n    diverged from b/b, which is shown as b-" + idC + "/b\n    renamed: b/b-" + idA + " clashes with b, a newer push; delete it or push it under another name\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

// TestCacheMigratesPeerLogs: a cache of an older version keeps its logs, now
// under refs/syncfolder/logs/.
func TestCacheMigratesPeerLogs(t *testing.T) {
	root := isolate(t)
	f := filepath.Join(root, "folder")
	a := newCheckout(t, filepath.Join(root, "a"), f)
	a.commit("x")
	a.mustPush(branch("main"))
	cache := "--git-dir=" + filepath.Join(a.dir, ".git", "syncfolder", a.id())
	ref := "refs/syncfolder/logs/" + a.id()
	tip := gitIn(t, root, cache, "rev-parse", "refs/syncfolder/self")
	gitIn(t, root, cache, "update-ref", "-d", ref)
	gitIn(t, root, cache, "update-ref", "refs/syncfolder/peers/"+a.id(), tip)
	want := ref + " " + tip + "\nrefs/syncfolder/self " + tip
	check := func() {
		t.Helper()
		h := a.session()
		defer h.close()
		if err := h.refresh(); err != nil {
			t.Fatal(err)
		}
		if got := gitIn(t, root, cache, "for-each-ref", "--format=%(refname) %(objectname)", "refs/syncfolder/"); got != want {
			t.Fatalf("cache refs:\n%s", got)
		}
	}
	check()

	// An older version run again recreates the old ref next to the new one.
	gitIn(t, root, cache, "update-ref", "refs/syncfolder/peers/"+a.id(), tip)
	check()
}

func TestCombineManyEventsIsFast(t *testing.T) {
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
	v := combine(t, events, git.NewAncestry(g))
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
	v := combine(t, events, git.NewAncestry(g))
	if n := len(v.Refs[eventlog.Head].Live()); n != 2 {
		t.Fatalf("%d live HEAD entries, want both symbolic targets", n)
	}
}

func TestSanitize(t *testing.T) {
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

// TestEnterCheckoutKeepsBareSubdirCwd: Git keeps the cwd without a worktree, so
// a helper in a bare repo's subdirectory must not move to the git dir.
func TestEnterCheckoutKeepsBareSubdirCwd(t *testing.T) {
	root := isolate(t)
	bare := filepath.Join(root, "bare.git")
	gitIn(t, root, "init", "-q", "--bare", bare)
	sub := filepath.Join(bare, "sub")
	if err := os.MkdirAll(sub, 0o777); err != nil {
		t.Fatal(err)
	}
	wantDir, err := filepath.EvalSymlinks(bare)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
	t.Setenv("GIT_DIR", bare)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := enterCheckout(); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.Getwd(); got != cwd {
		t.Fatalf("cwd = %q, want unchanged %q", got, cwd)
	}
	if got := os.Getenv("GIT_DIR"); got != wantDir {
		t.Fatalf("GIT_DIR = %q, want %q", got, wantDir)
	}
}

func TestPushResultSanitizes(t *testing.T) {
	var b strings.Builder
	writePushResult(&b, "refs/heads/x\x1b[2J", fmt.Errorf("bad \x1b[2J name"))
	if strings.ContainsRune(b.String(), '\x1b') {
		t.Fatalf("push result contains ESC: %q", b.String())
	}
}

func TestWarnSanitizes(t *testing.T) {
	old := stderr
	var buf strings.Builder
	stderr = &buf
	defer func() { stderr = old }()
	warn("checkout %s: %v", "x\x1b[2Jy", "boom\x07")
	if strings.ContainsAny(buf.String(), "\x1b\x07") {
		t.Fatalf("warn printed control characters: %q", buf.String())
	}
}

func TestDivergedBlockSanitizesName(t *testing.T) {
	old := stderr
	var buf strings.Builder
	stderr = &buf
	defer func() { stderr = old }()

	events := []eventlog.Event{
		{ID: "e1", Checkout: "other", Name: "evil\x1b[2J\x07\u202e\nname", Date: 2000000000,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "9999999aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")}}},
		{ID: "e2", Checkout: "myid", Name: "my-host:/Users/m/proj", Date: 1000000000,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "1111111bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")}}},
	}
	v := combine(t, events, noAncestry{})
	(&cache{self: "myid"}).diverged(v, testRef(t, "refs/heads/main"))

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
	old := stderr
	var buf strings.Builder
	stderr = &buf
	defer func() { stderr = old }()

	events := []eventlog.Event{
		{ID: "e1", Checkout: "other", Name: "other-host:/Users/m/proj", Date: 2000000000,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "9999999aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")}}},
		{ID: "e2", Checkout: "myid", Name: "my-host:/Users/m/proj", Date: 1000000000,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "1111111bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")}}},
	}
	v := combine(t, events, noAncestry{})
	(&cache{self: "myid"}).diverged(v, testRef(t, "refs/heads/main"))

	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("block has %d lines:\n%s", len(lines), buf.String())
	}
	if lines[0] != "git-remote-syncfolder: main diverged; the newest push wins" {
		t.Errorf("header = %q", lines[0])
	}
	if !strings.Contains(lines[1], "main") || !strings.Contains(lines[1], "9999999") ||
		!strings.Contains(lines[1], "other-host:/Users/m/proj") || strings.Contains(lines[1], "this checkout") {
		t.Errorf("winner line = %q", lines[1])
	}
	if !strings.Contains(lines[2], "main-myid") || !strings.Contains(lines[2], "1111111") ||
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
	if lines[3] != "your push of main is now main-myid" {
		t.Errorf("your-push line = %q", lines[3])
	}
}

func TestDivergedBlockSkipsIdenticalValue(t *testing.T) {
	old := stderr
	var buf strings.Builder
	stderr = &buf
	defer func() { stderr = old }()

	// A and B push the same commit; C diverges and loses. A's entry has the
	// same value as the winner, so it has no conflict name and must be omitted.
	events := []eventlog.Event{
		{ID: "eA", Checkout: "A", Date: 1,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "1111111aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")}}},
		{ID: "eB", Checkout: "B", Date: 3,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "1111111aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")}}},
		{ID: "eC", Checkout: "C", Name: "chost:/c", Date: 2,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "2222222bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")}}},
	}
	v := combine(t, events, noAncestry{})
	(&cache{self: "C"}).diverged(v, testRef(t, "refs/heads/main"))

	out := buf.String()
	if !strings.Contains(out, "main diverged") {
		t.Fatalf("missing header:\n%s", out)
	}
	if strings.Contains(out, "main-A") {
		t.Fatalf("listed an entry without a conflict name:\n%s", out)
	}
	if !strings.Contains(out, "main-C") || !strings.Contains(out, "chost:/c (this checkout)") {
		t.Fatalf("missing conflict entry main-C:\n%s", out)
	}
	if !strings.Contains(out, "your push of main is now main-C") {
		t.Fatalf("missing your-push line:\n%s", out)
	}
}

func TestDivergedAlignsNonASCII(t *testing.T) {
	old := stderr
	var buf strings.Builder
	stderr = &buf
	defer func() { stderr = old }()

	events := []eventlog.Event{
		{ID: "e1", Checkout: "myid", Name: "host:/Müller", Date: 2000000000,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "1111111aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")}}},
		{ID: "e2", Checkout: "other", Name: "host:/b", Date: 1000000000,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "9999999bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")}}},
	}
	v := combine(t, events, noAncestry{})
	(&cache{self: "myid"}).diverged(v, testRef(t, "refs/heads/main"))

	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("block has %d lines:\n%s", len(lines), buf.String())
	}
	date := func(sec int64) string { return time.Unix(sec, 0).Format("2006-01-02 15:04") }
	// Only the ref column is padded: the name (here with "Müller") ends the line.
	want := []string{
		fmt.Sprintf("  %-10s  %s  %s  %s", "main", "1111111", date(2000000000), "host:/Müller (this checkout)"),
		fmt.Sprintf("  %-10s  %s  %s  %s", "main-other", "9999999", date(1000000000), "host:/b"),
	}
	for i, w := range want {
		if lines[i+1] != w {
			t.Errorf("line %d = %q, want %q", i+1, lines[i+1], w)
		}
	}
}

func TestDivergedQuiet(t *testing.T) {
	old := stderr
	var buf strings.Builder
	stderr = &buf
	defer func() { stderr = old }()

	events := []eventlog.Event{
		{ID: "e1", Checkout: "other", Name: "other-host:/Users/m/proj", Date: 2000000000,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "9999999aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")}}},
		{ID: "e2", Checkout: "myid", Name: "my-host:/Users/m/proj", Date: 1000000000,
			Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/main"), Value: testValue(t, "1111111bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")}}},
	}
	v := combine(t, events, noAncestry{})
	(&cache{self: "myid", quiet: true}).diverged(v, testRef(t, "refs/heads/main"))
	if buf.String() != "" {
		t.Fatalf("quiet block printed: %q", buf.String())
	}
}

func TestOneLevelRefRejected(t *testing.T) {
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

func TestSetHeadSkipsConflictNames(t *testing.T) {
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
	if _, err := g.Run("update-ref", "refs/heads/a-B", c2); err != nil {
		t.Fatal(err)
	}
	v := combine(t, []eventlog.Event{
		{ID: "e1", Checkout: "B", Date: 1, Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/a"), Value: testValue(t, c2)}}},
		{ID: "e2", Checkout: "A", Date: 2, Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/a"), Value: testValue(t, c1)}}},
		{ID: "e3", Checkout: "A", Date: 2, Changes: []eventlog.Change{{Ref: testRef(t, "refs/heads/z"), Value: testValue(t, c3)}}},
	}, noAncestry{})
	if _, ok := v.Names[testRef(t, "refs/heads/a-B")]; !ok {
		t.Fatalf("view has no conflict name a-B: %v", v.Names)
	}
	if head, ok, err := setHead(g, v); err != nil {
		t.Fatal(err)
	} else if ok {
		t.Fatalf("HEAD set to %s, want none", head)
	}
}

// TestClashStatus: a pushed name must be shown as itself and must not hide a
// clashing shown name, unless the push deletes that name.
func TestClashStatus(t *testing.T) {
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
		{"dropped", []eventlog.Event{{ID: "e1", Checkout: "A", Date: 2, Changes: []eventlog.Change{set("refs/heads/tmp/a", c1), set("refs/heads/tmp-B", c1)}}},
			eventlog.Event{Checkout: "B", Date: 2, Changes: []eventlog.Change{set("refs/heads/tmp", c1)}}, "refs/heads/tmp", nil, "'refs/heads/tmp/a' exists"},
		{"deletes the clash", []eventlog.Event{{ID: "e1", Checkout: "A", Date: 1, Changes: []eventlog.Change{set("refs/heads/tmp/a", c1)}}},
			eventlog.Event{Checkout: "A", Date: 2, Changes: []eventlog.Change{set("refs/heads/tmp", c1), del("refs/heads/tmp/a", "e1")}}, "refs/heads/tmp", []string{"refs/heads/tmp/a"}, ""},
		{"both new", nil,
			eventlog.Event{Checkout: "A", Date: 2, Changes: []eventlog.Change{set("refs/heads/tmp", c1), set("refs/heads/tmp/a", c1)}}, "refs/heads/tmp/a", nil, "'refs/heads/tmp' exists"},
		{"merge drops conflict name", []eventlog.Event{
			{ID: "e1", Checkout: "A", Date: 1, Changes: []eventlog.Change{set("refs/heads/main", c1)}},
			{ID: "e2", Checkout: "B", Date: 1, Changes: []eventlog.Change{set("refs/heads/main", c2)}}},
			eventlog.Event{Checkout: "A", Date: 2, Changes: []eventlog.Change{set("refs/heads/main", c1, "e1", "e2")}}, "refs/heads/main", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.push.ID = "pending"
			pre := combine(t, tc.pre, noAncestry{})
			post := combine(t, append(slices.Clip(tc.pre), tc.push), noAncestry{})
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
	h := &helper{}
	if got := h.option("verbosity 0"); got != "ok" || !h.quiet {
		t.Fatalf("option verbosity 0 = %q, quiet = %v", got, h.quiet)
	}
	if got := h.option("verbosity 1"); got != "ok" || h.quiet {
		t.Fatalf("option verbosity 1 = %q, quiet = %v", got, h.quiet)
	}
	if got := h.option("verbosity x"); got != "unsupported" {
		t.Fatalf("option verbosity x = %q", got)
	}
}

func TestOptionForceIfIncludes(t *testing.T) {
	h := &helper{}
	if got := h.option("force-if-includes true"); got != "ok" {
		t.Fatalf("option force-if-includes = %q, want ok", got)
	}
}

// TestListForPushOmitsHEAD: push advertising is stable and excludes HEAD.
func TestListForPushOmitsHEAD(t *testing.T) {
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
