package e2e_test

// Black-box end-to-end tests for git-remote-syncfolder. They build the helper
// once in TestMain and exercise it only through plain git, against per-test
// synced-folder replicas that a small sync helper copies between.

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	hex32    = regexp.MustCompile(`^[0-9a-f]{32}$`)
	objectID = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
)

// objFormat is a git object format; the folder marker encodes it.
type objFormat string

const (
	sha1   objFormat = "sha1"
	sha256 objFormat = "sha256"
)

// markerName is the empty marker file that records the folder's format.
func markerName(f objFormat) string { return "format-v1-" + string(f) }

// readmeText is the exact README.txt content the helper writes once.
const readmeText = "This folder is a Git remote managed by git-remote-syncfolder.\n" +
	"Do not edit, move or delete files in it; use Git with a syncfolder:: URL.\n" +
	"https://gitlab.com/git-remote-syncfolder/git-remote-syncfolder\n"

// TestMain builds git-remote-syncfolder once and puts it on PATH. If the
// build fails, tests fail clearly instead of being skipped.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "git-remote-syncfolder-e2e-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer os.RemoveAll(dir)

	bin := filepath.Join(dir, "git-remote-syncfolder")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Dir = ".."
	out, err := build.CombinedOutput()
	if err != nil {
		fmt.Fprintf(os.Stderr, "building git-remote-syncfolder failed: %v\n%s\n", err, out)
		os.Exit(1)
	}
	os.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	os.Exit(m.Run())
}

// baseEnv returns an isolated environment: HOME under root, no system or
// inherited git config, no date or identity variables.
func baseEnv(root string) []string {
	var env []string
	for _, kv := range os.Environ() {
		key := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			key = kv[:i]
		}
		switch key {
		case "HOME", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL", "GIT_DIR",
			"GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_PREFIX",
			"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_CEILING_DIRECTORIES", "GIT_AUTHOR_DATE", "GIT_COMMITTER_DATE",
			"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME",
			"GIT_COMMITTER_EMAIL", "GIT_TERMINAL_PROMPT":
		default:
			env = append(env, kv)
		}
	}
	return append(env,
		"HOME="+root,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+filepath.Join(root, "gitconfig"),
		"GIT_TERMINAL_PROMPT=0",
	)
}

type world struct {
	t    *testing.T
	root string
	env  []string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	root := t.TempDir()
	w := &world{t: t, root: root, env: baseEnv(root)}
	// safe.bareRepository=explicit is Git 3.0's default: bare repos need --git-dir.
	cfg := "[user]\n\tname = Test\n\temail = test@example.com\n" +
		"[init]\n\tdefaultBranch = main\n" +
		"[safe]\n\tbareRepository = explicit\n"
	if err := os.WriteFile(filepath.Join(root, "gitconfig"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	return w
}

// machine is one simulated checkout: its own working repo and its own replica
// of the synced folder.
type machine struct {
	name   string
	work   string
	folder string
}

func (w *world) machine(name string) *machine {
	return &machine{
		name:   name,
		work:   filepath.Join(w.root, name, "work"),
		folder: filepath.Join(w.root, name, "folder"),
	}
}

func (m *machine) init(w *world, format objFormat) {
	w.t.Helper()
	if err := os.MkdirAll(m.work, 0o755); err != nil {
		w.t.Fatal(err)
	}
	w.git(m.work, "init", "--object-format="+string(format))
	w.git(m.work, "remote", "add", "origin", "syncfolder::"+m.folder)
}

func (m *machine) clone(w *world) {
	w.t.Helper()
	if err := os.MkdirAll(filepath.Dir(m.work), 0o755); err != nil {
		w.t.Fatal(err)
	}
	w.git(w.root, "clone", "syncfolder::"+m.folder, m.work)
}

func (w *world) run(dir, name string, args ...string) (string, error) {
	w.t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = w.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %w\n%s", name, strings.Join(args, " "), err, out)
	}
	return string(out), nil
}

func (w *world) git(dir string, args ...string) string {
	w.t.Helper()
	out, err := w.run(dir, "git", args...)
	if err != nil {
		w.t.Fatal(err)
	}
	return out
}

func (w *world) gitSplit(dir string, args ...string) (stdout, stderr string, err error) {
	w.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = w.env
	var so, se bytes.Buffer
	cmd.Stdout = &so
	cmd.Stderr = &se
	err = cmd.Run()
	return so.String(), se.String(), err
}

func (w *world) write(path, content string) {
	w.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

// commit adds a uniquely named file and returns the new commit hash.
func (w *world) commit(m *machine, msg string) string {
	w.t.Helper()
	w.write(filepath.Join(m.work, msg+".txt"), msg+"\n")
	w.git(m.work, "add", ".")
	w.git(m.work, "commit", "-m", msg)
	return w.revParse(m.work, "HEAD")
}

func (w *world) pushCommit(m *machine, msg string) string {
	w.t.Helper()
	h := w.commit(m, msg)
	w.git(m.work, "push", "origin", "main")
	return h
}

func (w *world) revParse(dir, ref string) string {
	return strings.TrimSpace(w.git(dir, "rev-parse", ref))
}

func (w *world) objFormatOf(dir string) string {
	return strings.TrimSpace(w.git(dir, "rev-parse", "--show-object-format"))
}

func (w *world) cfg(m *machine, key string) string {
	return strings.TrimSpace(w.git(m.work, "config", "--get", key))
}

// lsRemote lists remote refs; dir "" runs outside any checkout.
func (w *world) lsRemote(dir, remote string) map[string]string {
	w.t.Helper()
	out := w.git(dir, "ls-remote", remote)
	refs := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && objectID.MatchString(f[0]) {
			refs[f[1]] = f[0]
		}
	}
	return refs
}

func (w *world) sync(src, dst string) { syncTree(w.t, src, dst, nil, nil) }

func (w *world) syncBoth(a, b string) { syncBoth(w.t, a, b) }

// syncTree copies new or changed files from src into dst, preserving relative
// paths. filter keeps only matching files; mutate rewrites a file's bytes
// before copying (for truncation). Unchanged files are left alone.
func syncTree(t *testing.T, src, dst string, filter func(string) bool, mutate func(string, []byte) []byte) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if filter != nil && !filter(rel) {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if old, err := os.ReadFile(target); err == nil && bytes.Equal(old, data) {
			return nil
		}
		if mutate != nil {
			data = mutate(rel, data)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// syncBoth makes a and b identical. New files propagate both ways; when the
// same file differs (both sides changed it), a wins and b's version is kept
// beside it as <name>.sync-conflict-1.<ext>, modelling Syncthing.
func syncBoth(t *testing.T, a, b string) {
	t.Helper()
	rels := map[string]bool{}
	for _, root := range []string{a, b} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rels[rel] = true
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for rel := range rels {
		ap, bp := filepath.Join(a, rel), filepath.Join(b, rel)
		ad, aok := readIfExists(ap)
		bd, bok := readIfExists(bp)
		switch {
		case aok && bok && bytes.Equal(ad, bd):
			continue
		case aok && bok:
			writeSyncFile(t, ap, ad)
			writeSyncFile(t, bp, ad)
			cf := conflictPath(rel)
			writeSyncFile(t, filepath.Join(a, cf), bd)
			writeSyncFile(t, filepath.Join(b, cf), bd)
		case aok:
			writeSyncFile(t, bp, ad)
		case bok:
			writeSyncFile(t, ap, bd)
		}
	}
}

func readIfExists(path string) ([]byte, bool) {
	b, err := os.ReadFile(path)
	return b, err == nil
}

func writeSyncFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func conflictPath(rel string) string {
	dir, base := filepath.Split(rel)
	if i := strings.LastIndexByte(base, '.'); i > 0 {
		return filepath.Join(dir, base[:i]+".sync-conflict-1"+base[i:])
	}
	return filepath.Join(dir, base+".sync-conflict-1")
}

func mustExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected %s to exist: %v", path, err)
	}
}

func assertLayout(t *testing.T, folder, id string, format objFormat) {
	t.Helper()
	marker := filepath.Join(folder, markerName(format))
	mustExist(t, marker)
	if b, err := os.ReadFile(marker); err != nil || len(b) != 0 {
		t.Fatalf("marker %s should be empty: %v %q", marker, err, b)
	}
	mustExist(t, filepath.Join(folder, "README.txt"))
	if b, err := os.ReadFile(filepath.Join(folder, "README.txt")); err != nil || string(b) != readmeText {
		t.Fatalf("README.txt content mismatch: %v %q", err, b)
	}
	repo := filepath.Join(folder, id+".git")
	mustExist(t, filepath.Join(repo, "HEAD"))
	mustExist(t, filepath.Join(repo, "refs", "heads", "main"))
	mustExist(t, filepath.Join(repo, "refs", "syncfolder", "log"))
	packs, err := filepath.Glob(filepath.Join(folder, "objects", "pack", "*.pack"))
	if err != nil || len(packs) == 0 {
		t.Fatalf("no packs in store: %v", err)
	}
	for _, p := range packs {
		base := strings.TrimSuffix(p, ".pack")
		for _, ext := range []string{".idx", ".rev"} {
			mustExist(t, base+ext)
		}
	}
}

func assertNoConflict(t *testing.T, refs map[string]string) {
	t.Helper()
	for r := range refs {
		if strings.HasPrefix(r, "refs/heads/main-") {
			t.Fatalf("unexpected conflict branch %s", r)
		}
	}
}

// mainFamily keeps only the main branch and its conflict branches.
func mainFamily(refs map[string]string) map[string]string {
	m := map[string]string{}
	for r, v := range refs {
		if r == "refs/heads/main" || strings.HasPrefix(r, "refs/heads/main-") {
			m[r] = v
		}
	}
	return m
}

func assertNoConflictFiles(t *testing.T, root string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.Contains(d.Name(), ".sync-conflict-") {
			t.Fatalf("unexpected conflict copy: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// --- scenarios ---

func TestPushClone(t *testing.T) {
	for _, f := range []objFormat{sha1, sha256} {
		t.Run(string(f), func(t *testing.T) {
			testPushClone(t, newWorld(t), f)
		})
	}
}

func testPushClone(t *testing.T, w *world, format objFormat) {
	a, b := w.machine("a"), w.machine("b")
	a.init(w, format)
	x := w.pushCommit(a, "x")

	id := w.cfg(a, "remote.origin.syncfolderid")
	if !hex32.MatchString(id) {
		t.Fatalf("syncfolderid %q is not 32 lowercase hex", id)
	}
	assertLayout(t, a.folder, id, format)

	w.sync(a.folder, b.folder)
	b.clone(w)

	if got := w.revParse(b.work, "HEAD"); got != x {
		t.Fatalf("HEAD = %s, want %s", got, x)
	}
	if got := w.revParse(b.work, "refs/remotes/origin/main"); got != x {
		t.Fatalf("origin/main = %s, want %s", got, x)
	}
	if got := strings.TrimSpace(w.git(b.work, "symbolic-ref", "HEAD")); got != "refs/heads/main" {
		t.Fatalf("HEAD symref = %q, want refs/heads/main", got)
	}
	if got := w.cfg(b, "remote.origin.prune"); got != "true" {
		t.Fatalf("remote.origin.prune = %q, want true", got)
	}
	if got := w.objFormatOf(b.work); got != string(format) {
		t.Fatalf("clone object format = %s, want %s", got, format)
	}
}

func TestFastForwardAlternate(t *testing.T) {
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)

	w.pushCommit(b, "y")
	w.sync(b.folder, a.folder)
	w.git(a.work, "fetch", "origin")
	w.git(a.work, "merge", "--ff-only", "origin/main")

	z := w.pushCommit(a, "z")
	w.sync(a.folder, b.folder)
	w.git(b.work, "fetch", "origin")

	if got := w.revParse(b.work, "origin/main"); got != z {
		t.Fatalf("origin/main = %s, want %s", got, z)
	}
	assertNoConflict(t, w.lsRemote("", "syncfolder::"+b.folder))
}

func TestConcurrentPushConflict(t *testing.T) {
	for _, f := range []objFormat{sha1, sha256} {
		t.Run(string(f), func(t *testing.T) {
			testConcurrentPushConflict(t, newWorld(t), f)
		})
	}
}

func testConcurrentPushConflict(t *testing.T, w *world, format objFormat) {
	a, b := w.machine("a"), w.machine("b")
	a.init(w, format)
	w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)

	idA := w.cfg(a, "remote.origin.syncfolderid")
	idB := w.cfg(b, "remote.origin.syncfolderid")

	y := w.pushCommit(a, "y")
	z := w.pushCommit(b, "z")

	w.syncBoth(a.folder, b.folder)
	w.git(a.work, "fetch", "origin")
	w.git(b.work, "fetch", "origin")

	if got := w.revParse(a.work, "origin/main"); got != y {
		t.Fatalf("a origin/main = %s, want %s", got, y)
	}
	if got := w.revParse(a.work, "origin/main-"+idB); got != z {
		t.Fatalf("a origin/main-%s = %s, want %s", idB, got, z)
	}
	if got := w.revParse(b.work, "origin/main"); got != z {
		t.Fatalf("b origin/main = %s, want %s", got, z)
	}
	if got := w.revParse(b.work, "origin/main-"+idA); got != y {
		t.Fatalf("b origin/main-%s = %s, want %s", idA, got, y)
	}

	// Resolve by merging the conflict branch into main on a, then push.
	w.git(a.work, "merge", "origin/main-"+idB, "-m", "merge conflict")
	m := w.revParse(a.work, "HEAD")
	w.git(a.work, "push", "origin", "main")
	w.sync(a.folder, b.folder)
	w.git(b.work, "fetch", "origin")

	if got := w.revParse(b.work, "origin/main"); got != m {
		t.Fatalf("b origin/main = %s, want merged %s", got, m)
	}
	w.git(b.work, "merge-base", "--is-ancestor", y, "origin/main")
	w.git(b.work, "merge-base", "--is-ancestor", z, "origin/main")
	assertNoConflict(t, w.lsRemote("", "syncfolder::"+b.folder))
	if out := w.git(b.work, "branch", "-r"); strings.Contains(out, "origin/main-"+idA) {
		t.Fatalf("stale conflict branch not pruned: %s", out)
	}
}

func TestConflictDeterminism(t *testing.T) {
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)

	y := w.pushCommit(a, "y")
	z := w.pushCommit(b, "z")
	w.syncBoth(a.folder, b.folder)

	// Two fresh machines with no own entry must agree on main and on the
	// conflict branch set, and both commits must be present regardless of
	// which entry is named main.
	c, d := w.machine("c"), w.machine("d")
	w.sync(a.folder, c.folder)
	w.sync(a.folder, d.folder)

	fc := mainFamily(w.lsRemote("", "syncfolder::"+c.folder))
	fd := mainFamily(w.lsRemote("", "syncfolder::"+d.folder))
	if len(fc) != 2 {
		t.Fatalf("want main plus one conflict branch, got %v", fc)
	}
	for r, v := range fc {
		if fd[r] != v {
			t.Fatalf("c and d disagree on %s: %s vs %s", r, v, fd[r])
		}
	}
	if len(fd) != len(fc) {
		t.Fatalf("conflict set differs: c=%v d=%v", fc, fd)
	}
	vals := map[string]bool{}
	for _, v := range fc {
		vals[v] = true
	}
	if !vals[y] || !vals[z] {
		t.Fatalf("expected both commits reachable, got %v", fc)
	}
}

func TestDeleteConflictBranch(t *testing.T) {
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)

	idB := w.cfg(b, "remote.origin.syncfolderid")
	y := w.pushCommit(a, "y")
	w.pushCommit(b, "z")
	w.syncBoth(a.folder, b.folder)
	w.git(a.work, "fetch", "origin")

	w.git(a.work, "push", "origin", ":main-"+idB)
	w.sync(a.folder, b.folder)
	w.git(b.work, "fetch", "origin")

	refs := w.lsRemote("", "syncfolder::"+b.folder)
	if refs["refs/heads/main"] != y {
		t.Fatalf("main = %s, want %s", refs["refs/heads/main"], y)
	}
	assertNoConflict(t, refs)
}

func TestPushToConflictRejected(t *testing.T) {
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)

	idB := w.cfg(b, "remote.origin.syncfolderid")
	w.pushCommit(a, "y")
	z := w.pushCommit(b, "z")
	w.syncBoth(a.folder, b.folder)
	w.git(a.work, "fetch", "origin")

	h := w.commit(a, "evil")
	if out, err := w.run(a.work, "git", "push", "origin", h+":refs/heads/main-"+idB); err == nil {
		t.Fatalf("push to conflict name succeeded: %s", out)
	}
	if got := w.lsRemote(a.work, "origin")["refs/heads/main-"+idB]; got != z {
		t.Fatalf("conflict branch = %s, want %s", got, z)
	}
}

func TestContainmentNoConflict(t *testing.T) {
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	shared := filepath.Join(w.root, "shared.git")
	w.git("", "init", "--bare", shared)

	a.init(w, sha1)
	w.git(a.work, "remote", "add", "shared", shared)
	w.commit(a, "x")
	w.git(a.work, "push", "origin", "main")
	w.git(a.work, "push", "shared", "main")

	w.sync(a.folder, b.folder)
	b.clone(w)
	w.git(b.work, "remote", "add", "shared", shared)

	w.commit(a, "y")
	w.git(a.work, "push", "origin", "main")
	w.git(a.work, "push", "shared", "main")

	// b gets y via the plain shared remote and builds z on top of it.
	w.git(b.work, "fetch", "shared")
	w.git(b.work, "merge", "--ff-only", "shared/main")
	z := w.pushCommit(b, "z")

	w.syncBoth(a.folder, b.folder)
	w.git(a.work, "fetch", "origin")
	w.git(b.work, "fetch", "origin")

	refs := w.lsRemote("", "syncfolder::"+b.folder)
	if refs["refs/heads/main"] != z {
		t.Fatalf("main = %s, want %s", refs["refs/heads/main"], z)
	}
	assertNoConflict(t, refs)
	if got := w.revParse(a.work, "origin/main"); got != z {
		t.Fatalf("a origin/main = %s, want %s", got, z)
	}
}

func TestRewriteForcePush(t *testing.T) {
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)

	idA := w.cfg(a, "remote.origin.syncfolderid")
	idB := w.cfg(b, "remote.origin.syncfolderid")

	w.pushCommit(a, "y")
	w.sync(a.folder, b.folder)
	w.git(b.work, "fetch", "origin")
	w.git(b.work, "merge", "--ff-only", "origin/main")

	// Concurrent: a resets to x and force-pushes; b pushes z on top of y.
	w.git(a.work, "reset", "--hard", x)
	w.git(a.work, "push", "origin", "main", "--force")
	z := w.pushCommit(b, "z")

	w.syncBoth(a.folder, b.folder)
	w.git(a.work, "fetch", "origin")
	w.git(b.work, "fetch", "origin")

	if got := w.revParse(a.work, "origin/main"); got != x {
		t.Fatalf("a origin/main = %s, want reset %s", got, x)
	}
	if got := w.revParse(a.work, "origin/main-"+idB); got != z {
		t.Fatalf("a origin/main-%s = %s, want %s", idB, got, z)
	}
	if got := w.revParse(b.work, "origin/main"); got != z {
		t.Fatalf("b origin/main = %s, want %s", got, z)
	}
	if got := w.revParse(b.work, "origin/main-"+idA); got != x {
		t.Fatalf("b origin/main-%s = %s, want reset %s (must not be lost)", idA, got, x)
	}
}

func TestDeleteVsUpdate(t *testing.T) {
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)

	w.pushCommit(a, "y")
	w.sync(a.folder, b.folder)
	w.git(b.work, "fetch", "origin")
	w.git(b.work, "merge", "--ff-only", "origin/main")

	// Concurrent: a deletes main; b updates it.
	w.git(a.work, "push", "origin", "--delete", "main")
	z := w.pushCommit(b, "z")

	w.syncBoth(a.folder, b.folder)
	w.git(a.work, "fetch", "origin")
	w.git(b.work, "fetch", "origin")

	if got := w.lsRemote("", "syncfolder::"+b.folder)["refs/heads/main"]; got != z {
		t.Fatalf("main = %s, want %s (update should win over delete)", got, z)
	}
}

func TestBranchDeletePropagates(t *testing.T) {
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	w.git(a.work, "branch", "feature")
	w.git(a.work, "push", "origin", "feature")
	w.sync(a.folder, b.folder)
	b.clone(w)

	if got := w.revParse(b.work, "origin/feature"); got == "" {
		t.Fatal("feature branch missing after clone")
	}

	w.git(a.work, "push", "origin", "--delete", "feature")
	w.sync(a.folder, b.folder)
	w.git(b.work, "fetch", "origin")

	if _, ok := w.lsRemote("", "syncfolder::"+b.folder)["refs/heads/feature"]; ok {
		t.Fatal("feature still present on remote after delete")
	}
	if out := w.git(b.work, "branch", "-r"); strings.Contains(out, "origin/feature") {
		t.Fatalf("origin/feature not pruned locally: %s", out)
	}
}

func TestTags(t *testing.T) {
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.git(a.work, "tag", "lw", x)
	w.git(a.work, "tag", "-a", "an", "-m", "annotated", x)
	w.git(a.work, "push", "origin", "lw", "an")

	w.sync(a.folder, b.folder)
	b.clone(w)

	if got := w.revParse(b.work, "refs/tags/lw"); got != x {
		t.Fatalf("lightweight tag = %s, want %s", got, x)
	}
	if got := w.revParse(b.work, "refs/tags/an^{}"); got != x {
		t.Fatalf("annotated tag peeled = %s, want %s", got, x)
	}
	if got := w.revParse(b.work, "refs/tags/an"); got == x {
		t.Fatal("annotated tag should be a tag object, not the commit")
	}
}

// partialSync is a sync that delivers only some files, or some damaged.
type partialSync struct {
	name   string
	filter func(string) bool
	mutate func(string, []byte) []byte
}

var partialSyncCases = []partialSync{
	{
		name: "missing pack",
		filter: func(rel string) bool {
			return !strings.HasPrefix(rel, "objects/pack/")
		},
	},
	{
		name: "idx without pack",
		filter: func(rel string) bool {
			return !strings.HasSuffix(rel, ".pack")
		},
	},
	{
		name: "truncated pack",
		mutate: func(rel string, b []byte) []byte {
			if strings.HasSuffix(rel, ".pack") && len(b) > 2 {
				return b[:len(b)/2]
			}
			return b
		},
	},
}

func TestPartialSync(t *testing.T) {
	for _, f := range []objFormat{sha1, sha256} {
		for _, c := range partialSyncCases {
			t.Run(string(f)+"/"+c.name, func(t *testing.T) {
				testPartialSync(t, newWorld(t), f, c)
			})
		}
	}
}

func testPartialSync(t *testing.T, w *world, format objFormat, c partialSync) {
	a, b := w.machine("a"), w.machine("b")
	a.init(w, format)
	x := w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)

	y := w.pushCommit(a, "y")

	syncTree(t, a.folder, b.folder, c.filter, c.mutate)

	_, stderr, err := w.gitSplit(b.work, "fetch", "origin")
	if err != nil {
		t.Fatalf("fetch should exit 0: %v\nstderr:\n%s", err, stderr)
	}
	if stderr == "" {
		t.Fatal("expected a warning on stderr")
	}
	if got := w.revParse(b.work, "origin/main"); got != x {
		t.Fatalf("origin/main = %s, want earlier state %s", got, x)
	}

	w.sync(a.folder, b.folder)
	w.git(b.work, "fetch", "origin")
	if got := w.revParse(b.work, "origin/main"); got != y {
		t.Fatalf("origin/main = %s, want %s after pack arrived", got, y)
	}
}

func TestCopiedCheckout(t *testing.T) {
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	w.pushCommit(a, "x")

	// Copy the whole working repo (incl. .git) and its folder replica: a2 is
	// now the same checkout (same syncfolderid), pointed at its own replica.
	a2 := w.machine("a2")
	w.sync(a.work, a2.work)
	w.sync(a.folder, a2.folder)
	w.git(a2.work, "remote", "set-url", "origin", "syncfolder::"+a2.folder)

	// Both copies push different commits before syncing.
	y := w.pushCommit(a, "y")
	z := w.pushCommit(a2, "z")

	// Sync the two replicas with Syncthing-style conflict copies (a wins).
	syncBoth(t, a.folder, a2.folder)

	// Next push/fetch from the copied checkout: fetch sees a's commit, merge,
	// and push (which re-publishes under a new id).
	w.git(a2.work, "fetch", "origin")
	w.git(a2.work, "merge", "origin/main", "-m", "merge y")
	w.git(a2.work, "push", "origin", "main")

	b := w.machine("b")
	w.sync(a2.folder, b.folder)
	b.clone(w)
	w.git(b.work, "merge-base", "--is-ancestor", y, "origin/main")
	w.git(b.work, "merge-base", "--is-ancestor", z, "origin/main")
}

func TestRecoveryNoLocal(t *testing.T) {
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.git(a.work, "branch", "feature")
	w.git(a.work, "push", "origin", "feature")

	id := w.cfg(a, "remote.origin.syncfolderid")
	recovered := filepath.Join(w.root, "recovered")
	w.git(w.root, "clone", "--no-local", filepath.Join(a.folder, id+".git"), recovered)

	if got := w.revParse(recovered, "HEAD"); got != x {
		t.Fatalf("recovered HEAD = %s, want %s", got, x)
	}
	if got := w.revParse(recovered, "origin/feature"); got == "" {
		t.Fatal("feature branch missing from recovery clone")
	}
}

func TestPushDryRun(t *testing.T) {
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	w.commit(a, "x")
	w.git(a.work, "push", "--dry-run", "origin", "main")

	entries, _ := os.ReadDir(a.folder)
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("dry-run changed the folder: %v", names)
	}
}

func TestEmptyFolderCloneAndFirstPushHead(t *testing.T) {
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")

	if err := os.MkdirAll(b.folder, 0o755); err != nil {
		t.Fatal(err)
	}
	b.clone(w)
	if out, err := w.run(b.work, "git", "rev-parse", "HEAD"); err == nil {
		t.Fatalf("empty clone should have unborn HEAD, got %s", out)
	}

	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	id := w.cfg(a, "remote.origin.syncfolderid")
	head, err := os.ReadFile(filepath.Join(a.folder, id+".git", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(head)) != "ref: refs/heads/main" {
		t.Fatalf("HEAD = %q, want ref: refs/heads/main", head)
	}

	c := w.machine("c")
	w.sync(a.folder, c.folder)
	c.clone(w)
	if got := w.revParse(c.work, "HEAD"); got != x {
		t.Fatalf("HEAD = %s, want %s", got, x)
	}
	if got := strings.TrimSpace(w.git(c.work, "symbolic-ref", "HEAD")); got != "refs/heads/main" {
		t.Fatalf("HEAD symref = %q, want refs/heads/main", got)
	}
}

func TestFormatMismatch(t *testing.T) {
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)

	b.init(w, sha256)
	w.commit(b, "y")
	if out, err := w.run(b.work, "git", "push", "origin", "main"); err == nil {
		t.Fatalf("push with mismatched format succeeded: %s", out)
	}
	if out, err := w.run(b.work, "git", "fetch", "origin"); err == nil {
		t.Fatalf("fetch with mismatched format succeeded: %s", out)
	}
}

func TestConflictingMarkers(t *testing.T) {
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	b.init(w, sha256)
	w.pushCommit(b, "y")
	w.syncBoth(a.folder, b.folder)

	// Both markers now present: ambiguous.
	w.commit(a, "z")
	if out, err := w.run(a.work, "git", "fetch", "origin"); err == nil {
		t.Fatalf("fetch with two markers succeeded: %s", out)
	}
	if out, err := w.run(a.work, "git", "push", "origin", "main"); err == nil {
		t.Fatalf("push with two markers succeeded: %s", out)
	}

	// Unknown marker format.
	c := w.machine("c")
	c.init(w, sha1)
	if err := os.MkdirAll(c.folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.folder, "format-v2"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := w.run(c.work, "git", "fetch", "origin"); err == nil {
		t.Fatalf("fetch with unknown marker succeeded: %s", out)
	}
}

func TestConcurrentInitSameFormat(t *testing.T) {
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	b.init(w, sha1)
	w.pushCommit(a, "x")
	w.pushCommit(b, "y")

	w.syncBoth(a.folder, b.folder)

	for _, f := range []string{"README.txt", markerName(sha1)} {
		ad, _ := os.ReadFile(filepath.Join(a.folder, f))
		bd, _ := os.ReadFile(filepath.Join(b.folder, f))
		if !bytes.Equal(ad, bd) {
			t.Fatalf("%s differs between replicas: %q vs %q", f, ad, bd)
		}
	}
	assertNoConflictFiles(t, a.folder)
	assertNoConflictFiles(t, b.folder)
}

func TestUnknownRootFilesIgnored(t *testing.T) {
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")

	// Unknown files a sync tool might leave in the folder root.
	if err := os.MkdirAll(filepath.Join(a.folder, ".stfolder"), 0o755); err != nil {
		t.Fatal(err)
	}
	w.write(filepath.Join(a.folder, ".DS_Store"), "junk")
	w.write(filepath.Join(a.folder, "notes.sync-conflict-20260101-010101.txt"), "junk")

	y := w.pushCommit(a, "y")
	w.sync(a.folder, b.folder)
	b.clone(w)
	if got := w.revParse(b.work, "HEAD"); got != y {
		t.Fatalf("HEAD = %s, want %s", got, y)
	}
}

func TestUserHooksDoNotReachInternalRepos(t *testing.T) {
	w := newWorld(t)
	hooks := filepath.Join(w.root, "hooks")
	w.write(filepath.Join(hooks, "reference-transaction"),
		"#!/bin/sh\ncase \"${GIT_DIR:-$(git rev-parse --absolute-git-dir)}\" in .git|*/.git) exit 0;; esac\necho user hook ran in an internal repo >&2\nexit 1\n")
	if err := os.Chmod(filepath.Join(hooks, "reference-transaction"), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(w.root, "gitconfig"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(f, "[core]\n\thooksPath = %s\n", hooks)
	f.Close()

	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)
	y := w.pushCommit(a, "y")
	w.sync(a.folder, b.folder)
	w.git(b.work, "fetch", "origin")
	if got := w.revParse(b.work, "origin/main"); got != y {
		t.Fatalf("origin/main = %s, want %s", got, y)
	}
}
