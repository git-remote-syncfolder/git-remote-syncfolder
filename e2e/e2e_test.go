package e2e_test

// Black-box end-to-end tests for git-remote-syncfolder. They build the helper
// once in TestMain and exercise it only through plain git, against per-test
// synced-folder replicas that a small sync helper copies between.

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/helper"
)

var (
	hex32        = regexp.MustCompile(`^[0-9a-f]{32}$`)
	objectID     = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
	mainConflict = regexp.MustCompile(`^refs/heads/sync-conflict/[0-9a-f]{8}/main$`)
)

// shortID is how names and messages show a checkout ID: its first eight characters.
func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// conflictBranch returns the branch name, without refs/heads/, of the conflict
// branch for name and checkout id.
func conflictBranch(name, id string) string {
	return "sync-conflict/" + shortID(id) + "/" + name
}

// conflictRef returns the refs/heads/ ref of conflictBranch.
func conflictRef(name, id string) string {
	return "refs/heads/" + conflictBranch(name, id)
}

// objFormat is a git object format; the version folder name encodes it.
type objFormat string

const (
	sha1   objFormat = "sha1"
	sha256 objFormat = "sha256"
)

// versionDir is this version's folder name for format.
func versionDir(f objFormat) string { return "v1-" + string(f) }

// dataDirMaybe returns root's version folder, or "" if root has none.
func dataDirMaybe(root string) string {
	entries, err := os.ReadDir(root)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() && (e.Name() == versionDir(sha1) || e.Name() == versionDir(sha256)) {
			return filepath.Join(root, e.Name())
		}
	}
	return ""
}

// dataDir returns root's version folder.
func dataDir(t *testing.T, root string) string {
	t.Helper()
	if dir := dataDirMaybe(root); dir != "" {
		return dir
	}
	t.Fatalf("no version folder in %s", root)
	return ""
}

// dataPath joins elem to root's version folder.
func dataPath(t *testing.T, root string, elem ...string) string {
	t.Helper()
	return filepath.Join(append([]string{dataDir(t, root)}, elem...)...)
}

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

	build := exec.Command("go", "build", "-o", dir, ".")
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
		case "HOME", "USERPROFILE", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL", "GIT_DIR",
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
		"USERPROFILE="+root, // HOME on Windows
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
	return w.runSplit(dir, "git", args...)
}

// runSplit runs a command and returns its stdout and stderr.
func (w *world) runSplit(dir, name string, args ...string) (stdout, stderr string, err error) {
	w.t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = w.env
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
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

// id returns the checkout's effective ID, or "" without a seed.
func (w *world) id(m *machine) string {
	seed, err := w.run(m.work, "git", "config", "--get", "remote.origin.syncfolderid")
	if err != nil {
		return ""
	}
	dir := strings.TrimSpace(w.git(m.work, "rev-parse", "--path-format=absolute", "--git-common-dir"))
	return helper.CheckoutID(strings.TrimSpace(seed), dir)
}

// localConfig returns the checkout's local config.
func (w *world) localConfig(dir string) string {
	w.t.Helper()
	return w.git(dir, "config", "--local", "--list")
}

// lsRemote lists remote refs; dir "" runs outside any checkout.
func (w *world) run2(dir string, args ...string) string { return w.git(dir, args...) }

func (w *world) lsRemote(dir, remote string) map[string]string {
	w.t.Helper()
	return parseRefs(w.git(dir, "ls-remote", remote))
}

// parseRefs maps the refs in ls-remote's output to their object IDs.
func parseRefs(out string) map[string]string {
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
		if filter != nil && !filter(filepath.ToSlash(rel)) {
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
			data = mutate(filepath.ToSlash(rel), data)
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

// syncDeletions removes from dst the pack files that src lacks in the store
// and in every checkout repo, as a sync tool propagating deletions would; it
// copies nothing.
func syncDeletions(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(dst, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() || filepath.Base(path) != "pack" || filepath.Base(filepath.Dir(path)) != "objects" {
			return nil
		}
		rel, err := filepath.Rel(dst, path)
		if err != nil {
			return err
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if _, err := os.Stat(filepath.Join(src, rel, e.Name())); !errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err := os.Remove(filepath.Join(path, e.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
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
	version := filepath.Join(folder, versionDir(format))
	if fi, err := os.Stat(version); err != nil || !fi.IsDir() {
		t.Fatalf("version folder %s: %v", version, err)
	}
	mustExist(t, filepath.Join(folder, "README.txt"))
	if b, err := os.ReadFile(filepath.Join(folder, "README.txt")); err != nil || string(b) != readmeText {
		t.Fatalf("README.txt content mismatch: %v %q", err, b)
	}
	repo := dataPath(t, folder, id+".git")
	mustExist(t, filepath.Join(repo, "HEAD"))
	mustExist(t, filepath.Join(repo, "refs", "heads", "main"))
	mustExist(t, filepath.Join(repo, "refs", "syncfolder", "log"))
	packs, err := filepath.Glob(filepath.Join(version, "objects", "pack", "*.pack"))
	if err != nil || len(packs) == 0 {
		t.Fatalf("no packs in store: %v", err)
	}
	for _, p := range packs {
		mustExist(t, strings.TrimSuffix(p, ".pack")+".idx")
	}
	for _, dir := range []string{version, repo} {
		if revs, err := filepath.Glob(filepath.Join(dir, "objects", "pack", "*.rev")); err != nil || len(revs) != 0 {
			t.Fatalf("reverse indexes in the folder: %v, %v", revs, err)
		}
	}
}

// isConflictRef reports whether any path part of ref is sync-conflict, ignoring case.
func isConflictRef(ref string) bool {
	for _, p := range strings.Split(ref, "/") {
		if strings.EqualFold(p, "sync-conflict") {
			return true
		}
	}
	return false
}

func assertNoConflict(t *testing.T, refs map[string]string) {
	t.Helper()
	for r := range refs {
		if isConflictRef(r) {
			t.Fatalf("unexpected conflict ref %s", r)
		}
	}
}

// mainFamily keeps only the main branch and its conflict refs.
func mainFamily(refs map[string]string) map[string]string {
	m := map[string]string{}
	for r, v := range refs {
		if r == "refs/heads/main" || mainConflict.MatchString(r) {
			m[r] = v
		}
	}
	return m
}

// conflictParts pushes y from a and z from b concurrently, syncs and fetches,
// then resolves which checkout won (its commit is now main) and which lost.
func conflictParts(w *world, a, b *machine, y, z string) (winner, loser *machine, winnerCommit, loserCommit, loserID string) {
	w.syncBoth(a.folder, b.folder)
	w.git(a.work, "fetch", "origin")
	w.git(b.work, "fetch", "origin")
	idA := w.id(a)
	idB := w.id(b)
	if w.lsRemote("", "syncfolder::"+b.folder)["refs/heads/main"] == z {
		return b, a, z, y, idA
	}
	return a, b, y, z, idB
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
	t.Parallel()
	for _, f := range []objFormat{sha1, sha256} {
		t.Run(string(f), func(t *testing.T) {
			t.Parallel()
			testPushClone(t, newWorld(t), f)
		})
	}
}

func testPushClone(t *testing.T, w *world, format objFormat) {
	a, b := w.machine("a"), w.machine("b")
	a.init(w, format)
	x := w.pushCommit(a, "x")

	id := w.id(a)
	if !hex32.MatchString(id) {
		t.Fatalf("checkout ID %q is not 32 lowercase hex", id)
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

// TestPushFromSubdirectoryNamesCheckout: the event commit names the checkout by
// the working tree's top-level path, even when Git runs the helper from a
// subdirectory.
func TestPushFromSubdirectoryNamesCheckout(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	w.pushCommit(a, "x")

	sub := filepath.Join(a.work, "sub", "dir")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	w.commit(a, "y")
	w.git(sub, "push", "origin", "main")

	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	top, err := filepath.EvalSymlinks(a.work)
	if err != nil {
		t.Fatal(err)
	}
	id := w.id(a)
	repo := dataPath(t, a.folder, id+".git")
	got := strings.TrimSpace(w.git("", "--git-dir="+repo, "log", "-1", "--format=%an", "refs/syncfolder/log"))
	if want := host + ":" + filepath.ToSlash(top); got != want {
		t.Fatalf("event author name = %q, want %q", got, want)
	}
}

func TestFastForwardAlternate(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	for _, f := range []objFormat{sha1, sha256} {
		t.Run(string(f), func(t *testing.T) {
			t.Parallel()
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

	idA := w.id(a)
	idB := w.id(b)

	y := w.pushCommit(a, "y")
	z := w.pushCommit(b, "z")

	winner, loser, winnerCommit, loserCommit, loserID := conflictParts(w, a, b, y, z)

	// Both checkouts agree: the newest push is main, the loser's commit is a
	// conflict ref named after its checkout's short ID.
	conflict := conflictBranch("main", loserID)
	if got := w.revParse(a.work, "origin/main"); got != winnerCommit {
		t.Fatalf("a origin/main = %s, want winner %s", got, winnerCommit)
	}
	if got := w.revParse(a.work, "origin/"+conflict); got != loserCommit {
		t.Fatalf("a origin/%s = %s, want %s", conflict, got, loserCommit)
	}
	if got := w.revParse(b.work, "origin/main"); got != winnerCommit {
		t.Fatalf("b origin/main = %s, want winner %s", got, winnerCommit)
	}
	if got := w.revParse(b.work, "origin/"+conflict); got != loserCommit {
		t.Fatalf("b origin/%s = %s, want %s", conflict, got, loserCommit)
	}

	// The loser's plain push does not fast-forward and is rejected by Git.
	if out, err := w.run(loser.work, "git", "push", "origin", "main"); err == nil {
		t.Fatalf("loser non-fast-forward push succeeded: %s", out)
	}

	// The loser merges the winner and pushes; both checkouts converge to the merge.
	w.git(loser.work, "merge", "origin/main", "-m", "merge conflict")
	m := w.revParse(loser.work, "HEAD")
	w.git(loser.work, "push", "origin", "main")
	w.sync(loser.folder, winner.folder)
	w.git(a.work, "fetch", "origin")
	w.git(b.work, "fetch", "origin")

	if got := w.revParse(a.work, "origin/main"); got != m {
		t.Fatalf("a origin/main = %s, want merged %s", got, m)
	}
	if got := w.revParse(b.work, "origin/main"); got != m {
		t.Fatalf("b origin/main = %s, want merged %s", got, m)
	}
	w.git(b.work, "merge-base", "--is-ancestor", y, "origin/main")
	w.git(b.work, "merge-base", "--is-ancestor", z, "origin/main")
	assertNoConflict(t, w.lsRemote("", "syncfolder::"+b.folder))
	if out := w.git(b.work, "branch", "-r"); strings.Contains(out, "origin/"+conflictBranch("main", idA)) || strings.Contains(out, "origin/"+conflictBranch("main", idB)) {
		t.Fatalf("stale conflict ref not pruned: %s", out)
	}
}

func TestConflictMessage(t *testing.T) {
	t.Parallel()
	for _, f := range []objFormat{sha1, sha256} {
		t.Run(string(f), func(t *testing.T) {
			t.Parallel()
			testConflictMessage(t, newWorld(t), f)
		})
	}
}

func testConflictMessage(t *testing.T, w *world, format objFormat) {
	a, b := w.machine("a"), w.machine("b")
	a.init(w, format)
	w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)

	w.pushCommit(a, "y")
	z := w.pushCommit(b, "z")
	w.syncBoth(a.folder, b.folder)

	// The first fetch after the divergence reports the conflict on stderr.
	_, stderrA, err := w.gitSplit(a.work, "fetch", "origin")
	if err != nil {
		t.Fatalf("a fetch: %v", err)
	}
	_, stderrB, err := w.gitSplit(b.work, "fetch", "origin")
	if err != nil {
		t.Fatalf("b fetch: %v", err)
	}

	winner, loser := a, b
	if w.revParse(a.work, "origin/main") == z {
		winner, loser = b, a
	}
	loserID := w.id(loser)
	stderrWinner, stderrLoser := stderrA, stderrB
	if winner == b {
		stderrWinner, stderrLoser = stderrB, stderrA
	}

	// Both checkouts report the divergence and the loser's entry.
	conflict := conflictBranch("main", loserID)
	for _, out := range []string{stderrWinner, stderrLoser} {
		for _, want := range []string{
			"main diverged; the push listed first wins",
			conflict,
		} {
			if !strings.Contains(out, want) {
				t.Errorf("stderr missing %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, loserID) {
			t.Errorf("stderr shows the full checkout ID:\n%s", out)
		}
	}
	// The winner's own entry is marked, and it has no "your push" line.
	if !strings.Contains(stderrWinner, "(this checkout)") || strings.Contains(stderrWinner, "your push") {
		t.Errorf("winner stderr:\n%s", stderrWinner)
	}
	// The loser is told its push ended up as the conflict ref.
	if !strings.Contains(stderrLoser, "(this checkout)") ||
		!strings.Contains(stderrLoser, "your push of main is now "+conflict) {
		t.Errorf("loser stderr:\n%s", stderrLoser)
	}
	// The loser's checkout name (hostname:path) appears in both.
	realLoserWork, err := filepath.EvalSymlinks(loser.work)
	if err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{stderrWinner, stderrLoser} {
		if !strings.Contains(out, filepath.ToSlash(realLoserWork)) {
			t.Errorf("stderr missing the loser's checkout path %q:\n%s", realLoserWork, out)
		}
	}

	// A routine fetch with an unchanged view reports nothing.
	if _, out, err := w.gitSplit(a.work, "fetch", "origin"); err != nil || strings.Contains(out, "diverged") {
		t.Fatalf("unchanged fetch: %v, stderr %q", err, out)
	}
}

func TestConflictMessageQuiet(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)

	y := w.pushCommit(a, "y")
	z := w.pushCommit(b, "z")
	w.syncBoth(a.folder, b.folder)

	// A quiet first fetch records the conflict without reporting it.
	if _, out, err := w.gitSplit(a.work, "fetch", "-q", "origin"); err != nil || strings.Contains(out, "diverged") {
		t.Fatalf("quiet fetch: %v, stderr %q", err, out)
	}
	// A normal fetch of the now-unchanged view also reports nothing.
	if _, out, err := w.gitSplit(a.work, "fetch", "origin"); err != nil || strings.Contains(out, "diverged") {
		t.Fatalf("unchanged fetch: %v, stderr %q", err, out)
	}

	refs := w.lsRemote("", "syncfolder::"+a.folder)
	if got := refs["refs/heads/main"]; got != y && got != z {
		t.Fatalf("main = %s, want %s or %s", got, y, z)
	}
	for r := range refs {
		if isConflictRef(r) {
			return
		}
	}
	t.Fatalf("no conflict ref recorded: %v", refs)
}

// TestAnonymousSessionNoConflictBlock: a session without a persistent cache
// (no named remote) must not report a divergence again on every invocation.
func TestAnonymousSessionNoConflictBlock(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)

	w.pushCommit(a, "y")
	w.pushCommit(b, "z")
	w.syncBoth(a.folder, b.folder)

	url := "syncfolder::" + a.folder
	for i := range 2 {
		stdout, stderr, err := w.gitSplit(w.root, "ls-remote", url)
		if err != nil {
			t.Fatalf("ls-remote %d: %v", i, err)
		}
		if strings.Contains(stderr, "diverged") {
			t.Fatalf("ls-remote %d printed a conflict block:\n%s", i, stderr)
		}
		if !regexp.MustCompile(`refs/heads/sync-conflict/[0-9a-f]{8}/main`).MatchString(stdout) {
			t.Fatalf("ls-remote %d: no conflict ref:\n%s", i, stdout)
		}
	}
}

// TestConflictMessageTwoRefs: two refs diverged at once are each reported once
// in every checkout, with the conflict refs and only the losing pushes.
func TestConflictMessageTwoRefs(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.git(a.work, "branch", "feature", x)
	w.git(a.work, "push", "origin", "feature")
	w.sync(a.folder, b.folder)
	b.clone(w)

	// Diverge main and feature at the same time.
	w.pushCommit(a, "y")
	w.git(a.work, "checkout", "feature")
	w.commit(a, "fa")
	w.git(a.work, "push", "origin", "feature")
	w.git(a.work, "checkout", "main")

	z := w.pushCommit(b, "z")
	w.git(b.work, "checkout", "-b", "feature", "origin/feature")
	w.commit(b, "fb")
	fB := w.revParse(b.work, "HEAD")
	w.git(b.work, "push", "origin", "feature")
	w.git(b.work, "checkout", "main")
	w.syncBoth(a.folder, b.folder)

	refs := w.lsRemote("", "syncfolder::"+a.folder)
	idA := w.id(a)
	idB := w.id(b)
	mainWinner, featureWinner := a, a
	if refs["refs/heads/main"] == z {
		mainWinner = b
	}
	if refs["refs/heads/feature"] == fB {
		featureWinner = b
	}

	_, outA, err := w.gitSplit(a.work, "fetch", "origin")
	if err != nil {
		t.Fatal(err)
	}
	_, outB, err := w.gitSplit(b.work, "fetch", "origin")
	if err != nil {
		t.Fatal(err)
	}
	c := w.machine("c")
	if err := os.MkdirAll(filepath.Dir(c.work), 0o755); err != nil {
		t.Fatal(err)
	}
	_, outC, err := w.gitSplit(w.root, "clone", "syncfolder::"+b.folder, c.work)
	if err != nil {
		t.Fatal(err)
	}

	// Each ref gets exactly one block per checkout.
	outs := map[string]string{"a": outA, "b": outB, "clone": outC}
	for name, out := range outs {
		for _, ref := range []string{"main", "feature"} {
			if n := strings.Count(out, ref+" diverged; the push listed first wins"); n != 1 {
				t.Errorf("%s: %d %s headers:\n%s", name, n, ref, out)
			}
		}
	}
	// Both pushing checkouts are marked for each of their own entries.
	for _, out := range []string{outA, outB} {
		if n := strings.Count(out, "(this checkout)"); n != 2 {
			t.Errorf("%d checkout markers:\n%s", n, out)
		}
	}
	if strings.Contains(outC, "(this checkout)") {
		t.Errorf("clone marked an entry as its own:\n%s", outC)
	}
	// Only the loser of each ref is told which conflict ref holds its push.
	byMachine := map[*machine]string{a: outA, b: outB}
	for _, tc := range []struct {
		ref    string
		winner *machine
	}{{"main", mainWinner}, {"feature", featureWinner}} {
		loser, id := a, idA
		if tc.winner == a {
			loser, id = b, idB
		}
		want := "your push of " + tc.ref + " is now " + conflictBranch(tc.ref, id)
		if !strings.Contains(byMachine[loser], want) {
			t.Errorf("%s loser missing %q:\n%s", tc.ref, want, byMachine[loser])
		}
		if strings.Contains(byMachine[loser], id) {
			t.Errorf("%s loser shows the full checkout ID:\n%s", tc.ref, byMachine[loser])
		}
		for _, out := range []string{byMachine[tc.winner], outC} {
			if strings.Contains(out, "your push of "+tc.ref+" ") {
				t.Errorf("%s winner/clone got a your-push line:\n%s", tc.ref, out)
			}
		}
	}
	// A second fetch reports nothing anywhere.
	for _, dir := range []string{a.work, b.work, c.work} {
		if _, out, err := w.gitSplit(dir, "fetch", "origin"); err != nil || strings.Contains(out, "diverged") {
			t.Fatalf("second fetch in %s: %v\n%s", dir, err, out)
		}
	}
}

func TestLoserRebaseConverges(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)

	y := w.pushCommit(a, "y")
	z := w.pushCommit(b, "z")
	winner, loser, _, _, _ := conflictParts(w, a, b, y, z)

	// The loser rebases its commit onto the winner and pushes; the rebased
	// commit contains the winner but not its own old commit, which must not
	// linger as a conflict ref.
	w.git(loser.work, "rebase", "origin/main")
	rebased := w.revParse(loser.work, "HEAD")
	w.git(loser.work, "push", "origin", "main")
	w.sync(loser.folder, winner.folder)
	w.git(a.work, "fetch", "origin")
	w.git(b.work, "fetch", "origin")

	if got := w.revParse(a.work, "origin/main"); got != rebased {
		t.Fatalf("a origin/main = %s, want rebased %s", got, rebased)
	}
	if got := w.revParse(b.work, "origin/main"); got != rebased {
		t.Fatalf("b origin/main = %s, want rebased %s", got, rebased)
	}
	assertNoConflict(t, w.lsRemote("", "syncfolder::"+a.folder))
}

func TestLoserForcePushDropsOwnEntry(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)

	y := w.pushCommit(a, "y")
	z := w.pushCommit(b, "z")
	winner, loser, _, _, loserID := conflictParts(w, a, b, y, z)

	// The loser force-pushes a commit containing neither value; its own old
	// entry must not linger as a conflict ref.
	w.git(loser.work, "reset", "--hard", x)
	w.commit(loser, "w")
	w.git(loser.work, "push", "origin", "main", "--force")
	w.sync(loser.folder, winner.folder)
	w.git(a.work, "fetch", "origin")
	w.git(b.work, "fetch", "origin")

	if refs := w.lsRemote("", "syncfolder::"+a.folder); refs[conflictRef("main", loserID)] != "" {
		t.Fatalf("loser's own entry lingered: %v", refs)
	}
	assertNoConflict(t, w.lsRemote("", "syncfolder::"+a.folder))
}

func TestConflictDeterminism(t *testing.T) {
	t.Parallel()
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
	// conflict ref set, and both commits must be present regardless of
	// which entry is named main.
	c, d := w.machine("c"), w.machine("d")
	w.sync(a.folder, c.folder)
	w.sync(a.folder, d.folder)

	fc := mainFamily(w.lsRemote("", "syncfolder::"+c.folder))
	fd := mainFamily(w.lsRemote("", "syncfolder::"+d.folder))
	if len(fc) != 2 {
		t.Fatalf("want main plus one conflict ref, got %v", fc)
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

func TestDeleteConflictRef(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)

	y := w.pushCommit(a, "y")
	z := w.pushCommit(b, "z")
	winner, loser, winnerCommit, _, loserID := conflictParts(w, a, b, y, z)

	// The loser deletes its own conflict ref, converging on the winner.
	w.git(loser.work, "push", "origin", ":"+conflictBranch("main", loserID))
	w.sync(loser.folder, winner.folder)

	refs := w.lsRemote("", "syncfolder::"+winner.folder)
	if refs["refs/heads/main"] != winnerCommit {
		t.Fatalf("main = %s, want %s", refs["refs/heads/main"], winnerCommit)
	}
	assertNoConflict(t, refs)
}

func TestPushToConflictRejected(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)

	y := w.pushCommit(a, "y")
	z := w.pushCommit(b, "z")
	_, _, _, loserCommit, loserID := conflictParts(w, a, b, y, z)

	h := w.commit(a, "evil")
	conflict := conflictRef("main", loserID)
	// Forced, so Git passes it to the helper even if h is no fast-forward.
	if out, err := w.run(a.work, "git", "push", "origin", "+"+h+":"+conflict); err == nil {
		t.Fatalf("push to conflict ref succeeded: %s", out)
	} else if !strings.Contains(out, conflict+" has a sync-conflict part and accepts only deletes") {
		t.Fatalf("push to conflict ref was not rejected: %s", out)
	}
	if got := w.lsRemote(a.work, "origin")[conflict]; got != loserCommit {
		t.Fatalf("conflict ref = %s, want %s", got, loserCommit)
	}
}

func TestContainmentNoConflict(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)

	idA := w.id(a)
	idB := w.id(b)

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

	// Both checkouts agree on the winner; neither commit is lost.
	winner, loser, loserID := x, z, idB
	if w.lsRemote("", "syncfolder::"+b.folder)["refs/heads/main"] == z {
		winner, loser, loserID = z, x, idA
	}
	if got := w.revParse(a.work, "origin/main"); got != winner {
		t.Fatalf("a origin/main = %s, want winner %s", got, winner)
	}
	conflict := conflictBranch("main", loserID)
	if got := w.revParse(a.work, "origin/"+conflict); got != loser {
		t.Fatalf("a origin/%s = %s, want %s", conflict, got, loser)
	}
	if got := w.revParse(b.work, "origin/main"); got != winner {
		t.Fatalf("b origin/main = %s, want winner %s", got, winner)
	}
	if got := w.revParse(b.work, "origin/"+conflict); got != loser {
		t.Fatalf("b origin/%s = %s, want %s", conflict, got, loser)
	}
}

func TestDeleteVsUpdate(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
			return !strings.Contains(rel, "objects/pack/")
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
	t.Parallel()
	for _, f := range []objFormat{sha1, sha256} {
		for _, c := range partialSyncCases {
			t.Run(string(f)+"/"+c.name, func(t *testing.T) {
				t.Parallel()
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
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	w.pushCommit(a, "x")

	// Copy the whole working repo (incl. .git) and its folder replica. A copy
	// at another path would take a new ID at once, so both later run at a's
	// path, like the two machines of a cloned pair.
	a2 := w.machine("a2")
	w.sync(a.work, a2.work)
	w.sync(a.folder, a2.folder)
	w.git(a2.work, "remote", "set-url", "origin", "syncfolder::"+a2.folder)
	id := w.id(a)

	// Both copies push different commits before syncing.
	y := w.pushCommit(a, "y")
	held := filepath.Join(w.root, "a-held")
	if err := os.Rename(a.work, held); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(a2.work, a.work); err != nil {
		t.Fatal(err)
	}
	a2AtA := &machine{name: "a2", work: a.work, folder: a2.folder}
	z := w.pushCommit(a2AtA, "z")

	// Sync the two replicas with Syncthing-style conflict copies (a wins).
	syncBoth(t, a.folder, a2.folder)

	// The copy's next fetch notices a's log, takes a new ID and stops.
	_, stderr, err := w.gitSplit(a2AtA.work, "fetch", "origin")
	if err == nil || !strings.Contains(stderr, "does not descend") {
		t.Fatalf("split not detected: %v\n%s", err, stderr)
	}
	w.git(a2AtA.work, "fetch", "origin")
	w.git(a2AtA.work, "merge", "origin/main", "-m", "merge y")
	w.git(a2AtA.work, "push", "origin", "main")
	if got := w.id(a2AtA); got == id {
		t.Fatalf("split checkout kept its ID %s", got)
	}

	b := w.machine("b")
	w.sync(a2.folder, b.folder)
	b.clone(w)
	w.git(b.work, "merge-base", "--is-ancestor", y, "origin/main")
	w.git(b.work, "merge-base", "--is-ancestor", z, "origin/main")
}

// TestCopiedCheckoutTakesNewIDBeforeWriting: a checkout copied to another path
// takes a new ID at its next command, so the copy never writes the original's
// checkout repo.
func TestCopiedCheckoutTakesNewIDBeforeWriting(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	id := w.id(a)
	tip := w.logTip(a)

	// The copy keeps the folder, so its remote URL is the original's; only its
	// path changed.
	a2 := &machine{name: "a2", work: filepath.Join(w.root, "a2", "work")}
	w.sync(a.work, a2.work)
	z := w.commit(a2, "z")
	_, stderr, err := w.gitSplit(a2.work, "push", "origin", "main")
	if err != nil {
		t.Fatalf("push from the copy: %v\n%s", err, stderr)
	}
	if strings.Contains(stderr, "does not descend") {
		t.Fatalf("copy relied on split detection:\n%s", stderr)
	}
	id2 := w.id(a2)
	if !hex32.MatchString(id2) || id2 == id {
		t.Fatalf("copied checkout ID = %q, original %q", id2, id)
	}
	original := dataPath(t, a.folder, id+".git")
	if got := strings.TrimSpace(w.git("", "--git-dir="+original, "rev-parse", "refs/syncfolder/log")); got != tip {
		t.Fatalf("the copy wrote the original's log: %s -> %s", tip, got)
	}
	mustExist(t, dataPath(t, a.folder, id2+".git"))
	mustExist(t, filepath.Join(a2.work, ".git", "syncfolder", id)) // the old cache stays

	// The original catches up; both checkouts' pushes combine normally.
	w.git(a.work, "fetch", "origin")
	w.git(a.work, "merge", "origin/main", "-m", "merge z")
	y := w.pushCommit(a, "y")
	refs := w.lsRemote("", "syncfolder::"+a.folder)
	if refs["refs/heads/main"] != y {
		t.Fatalf("main = %s, want %s: %v", refs["refs/heads/main"], y, refs)
	}
	for r := range refs {
		if isConflictRef(r) {
			t.Fatalf("unexpected conflict ref %s: %v", r, refs)
		}
	}
	if _, _, err := w.gitSplit(a.work, "merge-base", "--is-ancestor", z, "origin/main"); err != nil {
		t.Fatalf("the copy's commit %s is not part of main", z)
	}
}

// TestMovedCheckoutTakesNewID: renaming a checkout's directory takes a new ID
// at its next command, and its branches still show under their names.
func TestMovedCheckoutTakesNewID(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.git(a.work, "branch", "feature")
	w.git(a.work, "push", "origin", "feature")
	id := w.id(a)
	tip := w.logTip(a)

	moved := &machine{name: "a", work: filepath.Join(w.root, "moved", "work"), folder: a.folder}
	if err := os.MkdirAll(filepath.Dir(moved.work), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(a.work, moved.work); err != nil {
		t.Fatal(err)
	}
	y := w.commit(moved, "y")
	_, stderr, err := w.gitSplit(moved.work, "push", "origin", "main")
	if err != nil {
		t.Fatalf("push from the moved checkout: %v\n%s", err, stderr)
	}
	if strings.Contains(stderr, "does not descend") {
		t.Fatalf("moved checkout relied on split detection:\n%s", stderr)
	}
	id2 := w.id(moved)
	if !hex32.MatchString(id2) || id2 == id {
		t.Fatalf("moved checkout ID = %q, original %q", id2, id)
	}
	refs := w.lsRemote("", "syncfolder::"+a.folder)
	if refs["refs/heads/main"] != y || refs["refs/heads/feature"] != x {
		t.Fatalf("refs after the move = %v, want main %s and feature %s", refs, y, x)
	}
	for r := range refs {
		if isConflictRef(r) {
			t.Fatalf("unexpected conflict ref %s: %v", r, refs)
		}
	}
	original := dataPath(t, a.folder, id+".git")
	if got := strings.TrimSpace(w.git("", "--git-dir="+original, "rev-parse", "refs/syncfolder/log")); got != tip {
		t.Fatalf("the move wrote the original's log: %s -> %s", tip, got)
	}
	mustExist(t, dataPath(t, a.folder, id2+".git"))
}

// TestOldCheckoutIDKeepsWorking: a checkout whose stored value is an ID from
// the old scheme, not a seed, derives a new ID and keeps its branches.
func TestOldCheckoutIDKeepsWorking(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.git(a.work, "branch", "feature")
	w.git(a.work, "push", "origin", "feature")
	old := w.id(a)

	// An ID of the old scheme is also a valid seed; the helper cannot tell.
	w.git(a.work, "config", "remote.origin.syncfolderid", strings.Repeat("a", 32))
	id := w.id(a)
	if id == old {
		t.Fatalf("old checkout ID %s was not replaced", old)
	}
	w.git(a.work, "fetch", "origin")
	refs := w.lsRemote("", "syncfolder::"+a.folder)
	if refs["refs/heads/main"] != x || refs["refs/heads/feature"] != x {
		t.Fatalf("refs after the upgrade = %v, want main and feature at %s", refs, x)
	}

	y := w.pushCommit(a, "y")
	refs = w.lsRemote("", "syncfolder::"+a.folder)
	if refs["refs/heads/main"] != y || refs["refs/heads/feature"] != x {
		t.Fatalf("refs after the push = %v, want main %s and feature %s", refs, y, x)
	}
	for r := range refs {
		if isConflictRef(r) {
			t.Fatalf("unexpected conflict ref %s: %v", r, refs)
		}
	}
	mustExist(t, dataPath(t, a.folder, old+".git"))
	mustExist(t, dataPath(t, a.folder, id+".git"))
}

func TestRecoveryNoLocal(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.git(a.work, "branch", "feature")
	w.git(a.work, "push", "origin", "feature")

	id := w.id(a)
	recovered := filepath.Join(w.root, "recovered")
	w.git(w.root, "clone", "--no-local", dataPath(t, a.folder, id+".git"), recovered)

	if got := w.revParse(recovered, "HEAD"); got != x {
		t.Fatalf("recovered HEAD = %s, want %s", got, x)
	}
	if got := w.revParse(recovered, "origin/feature"); got == "" {
		t.Fatal("feature branch missing from recovery clone")
	}
}

func TestPushDryRun(t *testing.T) {
	t.Parallel()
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

// TestOnlyPushCreatesFolder: fetch never writes to the folder, an existing
// folder must carry a version folder, and only a push creates a missing folder.
func TestOnlyPushCreatesFolder(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	b.init(w, sha1)

	// A remote just added, with no prior fetch, validates on a missing folder.
	stdout, stderr, err := w.gitSplit(b.work, "ls-remote", "origin")
	if err != nil {
		t.Fatalf("ls-remote of a just-added remote: %v\n%s", err, stderr)
	}
	if want := "git-remote-syncfolder: " + b.folder + " does not exist yet; the first push creates it\n"; stdout != "" || stderr != want {
		t.Fatalf("ls-remote of a just-added remote: stdout %q, stderr %q", stdout, stderr)
	}

	// An existing folder without a version folder is refused and left untouched.
	if err := os.MkdirAll(b.folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := w.run(b.work, "git", "fetch", "origin"); err == nil ||
		!strings.Contains(out, "is not a git-remote-syncfolder folder") {
		t.Fatalf("fetch of an unmarked folder: %v, %s", err, out)
	}
	if entries, _ := os.ReadDir(b.folder); len(entries) != 0 {
		t.Fatalf("fetch wrote to the folder: %v", entries)
	}

	// A folder whose version folder synced before its objects reads as empty, silently.
	partial := filepath.Join(w.root, "b", "partial")
	if err := os.MkdirAll(partial, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(partial, versionDir(sha1)), 0o755); err != nil {
		t.Fatal(err)
	}
	if stdout, stderr, err := w.gitSplit(b.work, "ls-remote", "syncfolder::"+partial); err != nil || stdout != "" || stderr != "" {
		t.Fatalf("ls-remote of a folder without objects: %v, stdout %q, stderr %q", err, stdout, stderr)
	}

	// Reading a missing folder gives an empty remote, warns, and creates
	// nothing; -q does not silence the warning.
	missing := filepath.Join(w.root, "b", "missing")
	warning := missing + " does not exist yet; the first push creates it"
	url := "syncfolder::" + missing
	w.git(b.work, "remote", "set-url", "origin", url)
	for _, args := range [][]string{{"fetch", "origin"}, {"fetch", "-q", "origin"}, {"ls-remote", url}} {
		stdout, stderr, err := w.gitSplit(b.work, args...)
		if err != nil {
			t.Fatalf("%v on a missing folder: %v\n%s", args, err, stderr)
		}
		if wantStderr := "git-remote-syncfolder: " + warning + "\n"; stdout != "" || stderr != wantStderr {
			t.Fatalf("%v on a missing folder: stdout %q, stderr %q", args, stdout, stderr)
		}
	}
	clone := filepath.Join(w.root, "b", "clone")
	stdout, stderr, err = w.gitSplit(w.root, "clone", url, clone)
	if err != nil {
		t.Fatalf("clone of a missing folder: %v\n%s", err, stderr)
	}
	if !strings.Contains(stderr, warning) || strings.Contains(stderr, "error:") {
		t.Fatalf("clone of a missing folder: %s", stderr)
	}
	if refs := strings.TrimSpace(w.git(clone, "rev-list", "--all")); refs != "" {
		t.Fatalf("clone of a missing folder is not empty: %s", refs)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("reading created %s", missing)
	}

	// A dry-run first push creates nothing either.
	dry := filepath.Join(w.root, "a", "dry")
	w.commit(a, "x")
	w.git(a.work, "remote", "set-url", "origin", "syncfolder::"+dry)
	w.git(a.work, "push", "--dry-run", "origin", "main")
	if _, err := os.Stat(dry); !os.IsNotExist(err) {
		t.Fatal("dry-run created the folder")
	}

	// A push creates the folder, including missing parents, and sets HEAD.
	dir := filepath.Join(w.root, "a", "missing", "parents")
	w.git(a.work, "remote", "set-url", "origin", "syncfolder::"+dir)
	x := w.pushCommit(a, "y")
	if _, err := os.Stat(filepath.Join(dir, versionDir(sha1))); err != nil {
		t.Fatalf("push did not create the folder: %v", err)
	}
	id := w.id(a)
	head, err := os.ReadFile(dataPath(t, dir, id+".git", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(head)) != "ref: refs/heads/main" {
		t.Fatalf("HEAD = %q, want ref: refs/heads/main", head)
	}

	// Another machine clones once the folder has synced.
	c := w.machine("c")
	w.sync(dir, c.folder)
	c.clone(w)
	if got := w.revParse(c.work, "HEAD"); got != x {
		t.Fatalf("HEAD = %s, want %s", got, x)
	}
	if got := strings.TrimSpace(w.git(c.work, "symbolic-ref", "HEAD")); got != "refs/heads/main" {
		t.Fatalf("HEAD symref = %q, want refs/heads/main", got)
	}

	// A folder deleted after earlier pushes reads as an empty remote too, with
	// the warning; the fetch prunes the remote-tracking refs. The push still
	// recreates the folder.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err = w.gitSplit(a.work, "fetch", "origin")
	if err != nil {
		t.Fatalf("fetch of a missing folder: %v\n%s", err, stderr)
	}
	if !strings.Contains(stderr, "git-remote-syncfolder: "+dir+" does not exist yet; the first push creates it\n") || strings.Contains(stderr, "error:") {
		t.Fatalf("fetch of a missing folder: %s", stderr)
	}
	if refs := strings.TrimSpace(w.git(a.work, "for-each-ref", "--format=%(refname)", "refs/remotes/origin/")); refs != "" {
		t.Fatalf("origin refs after fetch of a missing folder: %s", refs)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("reading recreated %s", dir)
	}
	z := w.pushCommit(a, "z")
	if _, err := os.Stat(filepath.Join(dir, versionDir(sha1))); err != nil {
		t.Fatalf("push did not recreate the folder: %v", err)
	}
	d := w.machine("d")
	w.sync(dir, d.folder)
	d.clone(w)
	if got := w.revParse(d.work, "HEAD"); got != z {
		t.Fatalf("clone of the recreated folder: HEAD = %s, want %s", got, z)
	}
	if out, err := w.run(d.work, "git", "cat-file", "-e", x+"^{commit}"); err != nil {
		t.Fatalf("earlier history missing from the recreated folder: %s", out)
	}

}

func TestFormatMismatch(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)

	b.init(w, sha256)
	w.commit(b, "y")
	before := folderSnapshot(t, b.folder)
	if out, err := w.run(b.work, "git", "push", "origin", "main"); err == nil {
		t.Fatalf("push with mismatched format succeeded: %s", out)
	}
	if after := folderSnapshot(t, b.folder); !maps.Equal(before, after) {
		t.Fatal("mismatched push wrote to the folder")
	}
	if out, err := w.run(b.work, "git", "fetch", "origin"); err == nil {
		t.Fatalf("fetch with mismatched format succeeded: %s", out)
	}

	// A folder replaced by one of another format is refused, not served from
	// the stale cache.
	if err := os.RemoveAll(a.folder); err != nil {
		t.Fatal(err)
	}
	c := w.machine("c")
	c.init(w, sha256)
	w.git(c.work, "remote", "set-url", "origin", "syncfolder::"+a.folder)
	w.pushCommit(c, "z")
	if out, err := w.run(a.work, "git", "fetch", "origin"); err == nil {
		t.Fatalf("fetch of a replaced folder succeeded: %s", out)
	}
	if out, err := w.run(a.work, "git", "push", "origin", "main"); err == nil ||
		!strings.Contains(out, "the folder holds sha256 objects, this repository sha1") {
		t.Fatalf("push of a replaced folder: %v, %s", err, out)
	}
}

// TestCacheFormatFollowsFolder: a cache created for a folder of another format
// is rebuilt when that folder goes away, so the checkout can push again.
// TestRecreatedFolderWithStalePeer: a cached log of the old folder is not used
// once the folder has a new log for that checkout, even before its pack arrives.
func TestRecreatedFolderWithStalePeer(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	w.git(a.work, "checkout", "-b", "lost")
	lost := w.commit(a, "lost")
	w.git(a.work, "push", "origin", "lost")
	w.git(a.work, "checkout", "main")

	b := w.machine("b")
	w.sync(a.folder, b.folder)
	b.clone(w)
	w.git(b.work, "checkout", "-b", "feat", "origin/lost")
	w.commit(b, "feat1")
	w.git(b.work, "push", "origin", "feat")

	// The folder vanishes; A recreates it without the lost branch.
	for _, f := range []string{a.folder, b.folder} {
		if err := os.RemoveAll(f); err != nil {
			t.Fatal(err)
		}
	}
	w.pushCommit(a, "y")

	// A's new log arrives at B, but its pack does not.
	syncTree(t, a.folder, b.folder, func(rel string) bool {
		return !strings.Contains(rel, "objects/pack/")
	}, nil)
	w.commit(b, "feat2")
	w.git(b.work, "push", "origin", "feat")

	w.sync(a.folder, b.folder)
	c := w.machine("c")
	w.sync(b.folder, c.folder)
	c.clone(w)
	if out, err := w.run(c.work, "git", "cat-file", "-e", lost+"^{commit}"); err != nil {
		t.Fatalf("lost commit missing from the recreated folder: %s", out)
	}
}

// TestFolderRestoredFromBackup: a folder restored from an older copy holds a
// peer log older than the cached one, so the cache follows the folder.
func TestFolderRestoredFromBackup(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	old := w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)
	w.git(b.work, "checkout", "-b", "feat")
	w.commit(b, "feat")
	w.git(b.work, "push", "origin", "feat")
	backup := filepath.Join(t.TempDir(), "backup")
	if err := os.CopyFS(backup, os.DirFS(b.folder)); err != nil {
		t.Fatal(err)
	}

	w.sync(b.folder, a.folder)
	w.pushCommit(a, "y")
	w.sync(a.folder, b.folder)
	w.git(b.work, "fetch", "origin")

	if err := os.RemoveAll(b.folder); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(b.folder, os.DirFS(backup)); err != nil {
		t.Fatal(err)
	}
	w.git(b.work, "fetch", "origin")
	if got := w.revParse(b.work, "origin/main"); got != old {
		t.Fatalf("origin/main = %s, want the backup's %s", got, old)
	}
}

// TestFolderRecreatedByPeer: a machine that still caches logs of the old
// folder pushes into a recreated one without leaving it incomplete.
func TestFolderRecreatedByPeer(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	main := w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)
	w.git(b.work, "checkout", "-b", "feat")
	onlyOld := w.commit(b, "feat1")
	w.git(b.work, "push", "origin", "feat")

	// The folder vanishes for both machines; only A recreates it.
	for _, f := range []string{a.folder, b.folder} {
		if err := os.RemoveAll(f); err != nil {
			t.Fatal(err)
		}
	}
	main2 := w.pushCommit(a, "y")
	w.sync(a.folder, b.folder)

	// B pushes its branch with the cache of the old folder.
	w.commit(b, "z")
	w.git(b.work, "push", "origin", "feat")
	feat := w.revParse(b.work, "HEAD")

	c := w.machine("c")
	w.sync(b.folder, c.folder)
	c.clone(w)
	if got := w.revParse(c.work, "HEAD"); got != main2 {
		t.Fatalf("HEAD = %s, want %s", got, main2)
	}
	if got := w.revParse(c.work, "origin/feat"); got != feat {
		t.Fatalf("origin/feat = %q, want %s", got, feat)
	}
	for _, o := range []string{main, onlyOld} {
		if out, err := w.run(c.work, "git", "cat-file", "-e", o+"^{commit}"); err != nil {
			t.Fatalf("object %s missing from the recreated folder: %s", o, out)
		}
	}
}

func TestCacheFormatFollowsFolder(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	b.init(w, sha256)
	w.pushCommit(b, "x")
	a.init(w, sha1)
	dir := b.folder
	w.git(a.work, "remote", "set-url", "origin", "syncfolder::"+dir)

	// A sha1 checkout cannot use a sha256 folder; Git rejects it.
	if out, err := w.run(a.work, "git", "fetch", "origin"); err == nil {
		t.Fatalf("fetch of a sha256 folder by a sha1 checkout succeeded: %s", out)
	}

	// The folder is gone: the push creates it in the checkout's format.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	y := w.pushCommit(a, "y")
	if _, err := os.Stat(filepath.Join(dir, versionDir(sha1))); err != nil {
		t.Fatalf("push did not create a sha1 folder: %v", err)
	}
	c := w.machine("c")
	w.sync(dir, c.folder)
	c.clone(w)
	if got := w.revParse(c.work, "HEAD"); got != y {
		t.Fatalf("HEAD = %s, want %s", got, y)
	}
}

func TestConflictingMarkers(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	b.init(w, sha256)
	w.pushCommit(b, "y")
	w.syncBoth(a.folder, b.folder)

	// Both formats' folders present: ambiguous.
	w.commit(a, "z")
	if out, err := w.run(a.work, "git", "fetch", "origin"); err == nil ||
		!strings.Contains(out, "several version folders") || !strings.Contains(out, "different object formats") {
		t.Fatalf("fetch with two version folders: %v, %s", err, out)
	}
	if out, err := w.run(a.work, "git", "push", "origin", "main"); err == nil {
		t.Fatalf("push with two version folders succeeded: %s", out)
	}

	// A v2 folder is a newer version's: fetch, push and status refuse it.
	c := w.machine("c")
	c.init(w, sha1)
	if err := os.MkdirAll(filepath.Join(c.folder, "v2-sha1"), 0o755); err != nil {
		t.Fatal(err)
	}
	w.git(c.work, "config", "remote.origin.syncfolderid", strings.Repeat("a", 32))
	for _, args := range [][]string{{"fetch", "origin"}, {"push", "origin", "main"}, {"--status"}} {
		name, rest := "git", args
		if args[0] == "--status" {
			name, rest = "git-remote-syncfolder", args
		}
		out, err := w.run(c.work, name, rest...)
		if err == nil || !strings.Contains(out, "created by a newer version") {
			t.Fatalf("%v of a v2 folder: %v, %s", args, err, out)
		}
	}
}

func TestConcurrentInitSameFormat(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	b.init(w, sha1)
	w.pushCommit(a, "x")
	w.pushCommit(b, "y")

	w.syncBoth(a.folder, b.folder)

	if ad, _ := os.ReadFile(filepath.Join(a.folder, "README.txt")); !bytes.Equal(ad, []byte(readmeText)) {
		t.Fatalf("README.txt changed: %q", ad)
	}
	if _, err := os.Stat(filepath.Join(a.folder, versionDir(sha1))); err != nil {
		t.Fatal(err)
	}
	assertNoConflictFiles(t, a.folder)
	assertNoConflictFiles(t, b.folder)
}

func TestUnknownRootFilesIgnored(t *testing.T) {
	t.Parallel()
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

// TestPeerHooksDoNotRun: a hook planted in a folder repo must never run on the
// victim's push.
func TestPeerHooksDoNotRun(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	w.pushCommit(a, "x")

	marker := filepath.Join(w.root, "peer-hook-ran")
	id := w.id(a)
	hook := dataPath(t, a.folder, id+".git", "hooks", "reference-transaction")
	w.write(hook, "#!/bin/sh\ntouch "+filepath.ToSlash(marker)+"\nexit 1\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}

	y := w.pushCommit(a, "y")
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a hook in the folder ran")
	}
	if got := w.revParse(a.work, "origin/main"); got != y {
		t.Fatalf("origin/main = %s, want %s", got, y)
	}
}

// TestInvalidEventKeepsEarlierState: an event with a ref Git must not see is
// rejected with a warning, and the checkout keeps its earlier state.
func TestInvalidEventKeepsEarlierState(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)

	y := w.pushCommit(a, "y")
	id := w.id(a)
	repo := dataPath(t, a.folder, id+".git")
	head := strings.TrimSpace(w.git("", "--git-dir="+repo, "rev-parse", "refs/syncfolder/log"))
	tree := strings.TrimSpace(w.git("", "--git-dir="+repo, "rev-parse", head+"^{tree}"))
	bad := strings.TrimSpace(w.git("", "--git-dir="+repo, "commit-tree", tree, "-p", head, "-m", "packed-refs updated to "+y))
	w.git("", "--git-dir="+repo, "update-ref", "refs/syncfolder/log", bad)

	w.sync(a.folder, b.folder)
	_, stderr, err := w.gitSplit(b.work, "fetch", "origin")
	if err != nil {
		t.Fatalf("fetch should exit 0: %v\n%s", err, stderr)
	}
	if stderr == "" {
		t.Fatal("expected a warning about the invalid event")
	}
	if got := w.revParse(b.work, "origin/main"); got != x {
		t.Fatalf("origin/main = %s, want earlier state %s", got, x)
	}
}

// TestRefCollisionsDoNotBrickCache: clashing refs become conflict refs, and
// later fetches keep working.
func TestRefCollisionsDoNotBrickCache(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)

	for _, pair := range [][2]string{{"feature", "feature/x"}, {"Topic", "topic"}} {
		for i, m := range []*machine{a, b} {
			commit := x
			if pair[0] == "Topic" {
				commit = w.commit(m, "topic-"+m.name)
			}
			w.git(m.work, "branch", pair[i], commit)
			w.git(m.work, "push", "origin", pair[i])
		}
	}
	w.syncBoth(a.folder, b.folder)

	for range 2 {
		_, stderr, err := w.gitSplit(a.work, "fetch", "origin")
		if err != nil {
			t.Fatalf("fetch: %v\n%s", err, stderr)
		}
		// Fetch warns with the sentence --status shows below the conflict ref.
		if !regexp.MustCompile(`(?m)^git-remote-syncfolder: (sync-conflict/[0-9a-f]{8}/feature/x: conflict ref of feature/x, which clashes with feature|sync-conflict/[0-9a-f]{8}/feature: conflict ref of feature, which clashes with feature/x)$`).MatchString(stderr) ||
			!regexp.MustCompile(`(?m)^git-remote-syncfolder: (sync-conflict/[0-9a-f]{8}/Topic: conflict ref of Topic, which clashes with topic|sync-conflict/[0-9a-f]{8}/topic: conflict ref of topic, which clashes with Topic)$`).MatchString(stderr) {
			t.Errorf("clash warnings missing:\n%s", stderr)
		}
	}
	if got := w.revParse(a.work, "origin/main"); got != x {
		t.Fatalf("origin/main = %s, want %s", got, x)
	}

	refs := w.lsRemote("", "syncfolder::"+a.folder)
	caseConflict := regexp.MustCompile(`^refs/heads/sync-conflict/[0-9a-f]{8}/[Tt]opic$`)
	winner, conflictCase := "", ""
	for ref := range refs {
		switch ref {
		case "refs/heads/Topic", "refs/heads/topic":
			winner = ref
		}
		if caseConflict.MatchString(ref) {
			conflictCase = ref
		}
	}
	if winner == "" || conflictCase == "" {
		t.Fatalf("case variant is not a conflict ref: %v", refs)
	}
	loser := "refs/heads/topic"
	if winner == loser {
		loser = "refs/heads/Topic"
	}
	// Winning would hide the shown winner, which a server rejects.
	if out, err := w.run(a.work, "git", "push", "--force", "origin", x+":"+loser); err == nil || !strings.Contains(out, "'"+winner+"' exists") {
		t.Fatalf("force push hiding %s was not rejected: %v\n%s", winner, err, out)
	}
	if got := w.lsRemote("", "syncfolder::"+a.folder); !maps.Equal(got, refs) {
		t.Fatalf("rejected push changed refs: %v, want %v", got, refs)
	}
	w.git(a.work, "push", "origin", ":"+conflictCase)
	w.git(a.work, "fetch", "origin")
	refs = w.lsRemote("", "syncfolder::"+a.folder)
	if _, ok := refs[conflictCase]; ok {
		t.Fatalf("conflict ref survived delete: %v", refs)
	}
	if _, ok := refs[winner]; !ok {
		t.Fatalf("deleting the conflict ref removed the winner: %v", refs)
	}
}

// TestConflictRefDFDoesNotBrickCache: a conflict ref that would collide
// D/F with a real ref in a log is not shown, so repeated fetches keep working.
func TestConflictRefDFDoesNotBrickCache(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b, c := w.machine("a"), w.machine("b"), w.machine("c")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)
	w.sync(a.folder, c.folder)
	c.clone(w)

	y := w.pushCommit(a, "y")
	z := w.pushCommit(b, "z")
	_, _, _, _, loserID := conflictParts(w, a, b, y, z)

	// c has not seen the conflict ref yet, but the push rule still rejects it.
	time.Sleep(1100 * time.Millisecond)
	real := conflictRef("main", loserID) + "/x"
	if out, err := w.run(c.work, "git", "push", "origin", x+":"+real); err == nil ||
		!strings.Contains(out, "has a sync-conflict part") {
		t.Fatalf("push under a sync-conflict path: %v\n%s", err, out)
	}
	// A log can hold the name anyway: push once so c has a log, then replace
	// it with one that holds the name.
	w.git(c.work, "push", "origin", x+":refs/heads/seed")
	w.replaceLog(c, real+" updated to "+x)
	w.syncBoth(a.folder, c.folder)

	conflict := conflictBranch("main", loserID)
	for range 2 {
		_, stderr, err := w.gitSplit(a.work, "fetch", "origin")
		if err != nil {
			t.Fatalf("fetch: %v\n%s", err, stderr)
		}
		if want := "not shown: " + conflict + ": conflict ref of main, clashes with " + strings.TrimPrefix(real, "refs/heads/"); !strings.Contains(stderr, want) {
			t.Errorf("warning missing %q:\n%s", want, stderr)
		}
	}
	refs := w.lsRemote("", "syncfolder::"+a.folder)
	if _, ok := refs[real]; !ok {
		t.Fatalf("ref %s from the log not fetchable: %v", real, refs)
	}
	if _, ok := refs[conflictRef("main", loserID)]; ok {
		t.Fatalf("conflict ref %s that clashes is shown: %v", conflict, refs)
	}
}

// TestStatus: --status shows the refs of the last fetch, who pushed them and
// why conflict refs exist, finds the remote like --log, and changes nothing.
func TestStatus(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)
	y := w.pushCommit(a, "y")
	z := w.pushCommit(b, "z")
	_, _, winnerCommit, loserCommit, loserID := conflictParts(w, a, b, y, z)

	// A push a has not fetched yet is not shown.
	w.git(b.work, "push", "origin", "main:late")
	w.sync(b.folder, a.folder)

	id := w.id(a)
	conflict := conflictBranch("main", loserID)
	header := "origin  syncfolder::" + a.folder + "  (this checkout: " + shortID(id) + ")\n" +
		"as of the last fetch or push; git fetch origin updates it\n\n"
	before := snapshot(t, a.work) + snapshot(t, a.folder)
	for _, args := range [][]string{{"--status"}, {"--status", "origin"}} {
		out, err := w.run(a.work, "git-remote-syncfolder", args...)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(out, header) {
			t.Fatalf("%v header:\n%q\nwant prefix %q", args, out, header)
		}
		for _, want := range []*regexp.Regexp{
			regexp.MustCompile(`(?m)^HEAD -> main$`),
			regexp.MustCompile(`(?m)^main +` + winnerCommit[:7] + ` `),
			regexp.MustCompile(`(?m)^    diverged: this push wins over ` + conflict + `$`),
			regexp.MustCompile(`(?m)^` + conflict + ` +` + loserCommit[:7] + ` `),
			regexp.MustCompile(`(?m)^    conflict ref of main, which diverged$`),
		} {
			if !want.MatchString(out) {
				t.Errorf("%v: missing %s:\n%s", args, want, out)
			}
		}
		if strings.Contains(out, "late") {
			t.Errorf("%v: shows the unfetched push:\n%s", args, out)
		}
	}
	if after := snapshot(t, a.work) + snapshot(t, a.folder); after != before {
		t.Errorf("--status changed files:\n%s\nvs\n%s", before, after)
	}

	// Only a remote name may follow.
	if out, err := w.run(a.work, "git-remote-syncfolder", "--status", "origin", "x"); err == nil ||
		!strings.Contains(out, "git-remote-syncfolder --status [<remote>]") {
		t.Fatalf("--status with two arguments: %v, %s", err, out)
	}
	w.git(a.work, "remote", "add", "backup", "syncfolder::"+a.folder)
	if out, err := w.run(a.work, "git-remote-syncfolder", "--status"); err == nil ||
		!strings.Contains(out, "several syncfolder remotes: backup, origin") {
		t.Fatalf("--status with two syncfolder remotes: %v, %s", err, out)
	}
	w.git(a.work, "config", "remote.backup.syncfolderid", strings.Repeat("0", 32))
	if out, err := w.run(a.work, "git-remote-syncfolder", "--status", "backup"); err == nil ||
		!strings.Contains(out, "run git fetch backup first") {
		t.Fatalf("--status without a cache: %v, %s", err, out)
	}

	// A remote that is not a syncfolder remote is refused.
	w.git(a.work, "remote", "add", "plain", "https://example.com/repo.git")
	beforePlain := w.localConfig(a.work)
	if out, err := w.run(a.work, "git-remote-syncfolder", "--status", "plain"); err == nil ||
		!strings.Contains(out, "not a syncfolder") {
		t.Fatalf("status of a non-syncfolder remote: %v, %s", err, out)
	}
	if after := w.localConfig(a.work); after != beforePlain {
		t.Errorf("failed --status changed the local config:\n%s\nvs\n%s", beforePlain, after)
	}

	// A checkout without a checkout ID was never fetched or pushed.
	c := w.machine("c")
	c.init(w, sha1)
	beforeMissing := w.localConfig(c.work)
	if out, err := w.run(c.work, "git-remote-syncfolder", "--status", "origin"); err == nil ||
		!strings.Contains(out, "no checkout ID") {
		t.Fatalf("status without a checkout ID: %v, %s", err, out)
	}
	if after := w.localConfig(c.work); after != beforeMissing {
		t.Errorf("failed --status changed the local config:\n%s\nvs\n%s", beforeMissing, after)
	}

	// An invalid syncfolderid is reported and not replaced.
	d := w.machine("d")
	d.init(w, sha1)
	w.git(d.work, "config", "remote.origin.syncfolderid", "bad")
	beforeInvalid := w.localConfig(d.work)
	if out, err := w.run(d.work, "git-remote-syncfolder", "--status", "origin"); err == nil ||
		!strings.Contains(out, "invalid syncfolderid") {
		t.Fatalf("status with an invalid syncfolderid: %v, %s", err, out)
	}
	if after := w.localConfig(d.work); after != beforeInvalid {
		t.Errorf("failed --status changed the local config:\n%s\nvs\n%s", beforeInvalid, after)
	}
}

// snapshot lists every file under dir with its size and modification time.
func snapshot(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(path) // d.Info can be outdated on Windows
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "%s %d %d\n", path, info.Size(), info.ModTime().UnixNano())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// TestLog: --log runs git log on the cached push logs of all checkouts,
// forwards git log options, and changes nothing.
func TestLog(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.sync(a.folder, b.folder)
	b.clone(w)
	time.Sleep(1100 * time.Millisecond) // push dates have whole seconds
	y := w.pushCommit(b, "y")
	w.sync(b.folder, a.folder)
	w.git(a.work, "fetch", "-q")

	// A push a has not fetched yet stays out of the log.
	z := w.pushCommit(b, "z")
	w.sync(b.folder, a.folder)

	before := snapshot(t, a.work) + snapshot(t, a.folder)
	for _, args := range [][]string{{"--log"}, {"--log", "origin"}} {
		out, err := w.run(a.work, "git-remote-syncfolder", args...)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"refs/heads/main updated to " + x, "refs/heads/main updated to " + y, "Author: "} {
			if !strings.Contains(out, want) {
				t.Errorf("%v: missing %q:\n%s", args, want, out)
			}
		}
		if strings.Contains(out, z) {
			t.Errorf("%v: shows the unfetched push:\n%s", args, out)
		}
		if strings.Index(out, y) > strings.Index(out, x) {
			t.Errorf("%v: not newest first:\n%s", args, out)
		}
	}
	if after := snapshot(t, a.work) + snapshot(t, a.folder); after != before {
		t.Errorf("--log changed files:\n%s\nvs\n%s", before, after)
	}

	// Options go to git log, with or without the remote.
	for _, args := range [][]string{{"--log", "-1", "--format=%s"}, {"--log", "origin", "-1", "--format=%s"}} {
		out, err := w.run(a.work, "git-remote-syncfolder", args...)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(out); !strings.HasPrefix(got, "refs/heads/main updated to "+y+", replaces ") || strings.Contains(got, "\n") {
			t.Errorf("%v = %q", args, got)
		}
	}
	// A failing git log fails the command.
	if out, err := w.run(a.work, "git-remote-syncfolder", "--log", "--no-such-option"); err == nil {
		t.Errorf("bad option accepted:\n%s", out)
	}

	// Several syncfolder remotes need a name; other remotes don't count.
	w.git(a.work, "remote", "add", "plain", "https://example.com/repo.git")
	if _, err := w.run(a.work, "git-remote-syncfolder", "--log"); err != nil {
		t.Errorf("--log with one syncfolder remote among others: %v", err)
	}
	w.git(a.work, "remote", "add", "backup", "syncfolder::"+a.folder+"-backup")
	if out, err := w.run(a.work, "git-remote-syncfolder", "--log"); err == nil ||
		!strings.Contains(out, "several syncfolder remotes: backup, origin") {
		t.Fatalf("--log with two syncfolder remotes: %v, %s", err, out)
	}
	if out, err := w.run(a.work, "git-remote-syncfolder", "--log", "plain"); err == nil ||
		!strings.Contains(out, "not a syncfolder") {
		t.Fatalf("--log of a non-syncfolder remote: %v, %s", err, out)
	}

	// A remote never fetched has no cached log yet.
	w.git(a.work, "config", "remote.backup.syncfolderid", strings.Repeat("0", 32))
	if out, err := w.run(a.work, "git-remote-syncfolder", "--log", "backup"); err == nil ||
		!strings.Contains(out, "run git fetch backup first") {
		t.Fatalf("--log without a cache: %v, %s", err, out)
	}

	// No syncfolder remote at all.
	c := w.machine("c")
	if err := os.MkdirAll(c.work, 0o755); err != nil {
		t.Fatal(err)
	}
	w.git(c.work, "init")
	if out, err := w.run(c.work, "git-remote-syncfolder", "--log"); err == nil ||
		!strings.Contains(out, "no syncfolder remote") {
		t.Fatalf("--log without a syncfolder remote: %v, %s", err, out)
	}
}

// TestStatusRelativeURL: a relative URL resolves against the worktree root,
// even when --status runs from a subdirectory.
func TestStatusRelativeURL(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.git(a.work, "remote", "set-url", "origin", "syncfolder::../folder")

	sub := filepath.Join(a.work, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := w.run(sub, "git-remote-syncfolder", "--status", "origin")
	if err != nil {
		t.Fatal(err)
	}
	id := w.id(a)
	header := "origin  syncfolder::../folder  (this checkout: " + shortID(id) + ")\n" +
		"as of the last fetch or push; git fetch origin updates it\n\n"
	if !strings.HasPrefix(out, header) {
		t.Fatalf("status header:\n%q\nwant prefix %q", out, header)
	}
	if !regexp.MustCompile(`(?m)^main +` + x[:7] + ` `).MatchString(out) {
		t.Errorf("main missing:\n%s", out)
	}
}

// TestStatusInsteadOf: --status resolves the URL like Git, including insteadOf.
func TestStatusInsteadOf(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.git(a.work, "config", "url.syncfolder::"+a.folder+".insteadOf", "mysync")
	w.git(a.work, "remote", "set-url", "origin", "mysync")

	out, err := w.run(a.work, "git-remote-syncfolder", "--status", "origin")
	if err != nil {
		t.Fatal(err)
	}
	id := w.id(a)
	header := "origin  syncfolder::" + a.folder + "  (this checkout: " + shortID(id) + ")\n" +
		"as of the last fetch or push; git fetch origin updates it\n\n"
	if !strings.HasPrefix(out, header) {
		t.Fatalf("status header:\n%q\nwant prefix %q", out, header)
	}
	if !regexp.MustCompile(`(?m)^main +` + x[:7] + ` `).MatchString(out) {
		t.Errorf("main missing:\n%s", out)
	}
}

// TestStatusMissingFolder: a known checkout with a missing folder prints only
// the header and exits 0, like a fetch's empty remote.
func TestStatusMissingFolder(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	id := w.id(a)
	beforeMissingFolder := w.localConfig(a.work)
	if err := os.RemoveAll(a.folder); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, err := w.runSplit(a.work, "git-remote-syncfolder", "--status", "origin")
	if err != nil {
		t.Fatal(err)
	}
	if after := w.localConfig(a.work); after != beforeMissingFolder {
		t.Errorf("--status changed the local config:\n%s\nvs\n%s", beforeMissingFolder, after)
	}
	header := "origin  syncfolder::" + a.folder + "  (this checkout: " + shortID(id) + ")\n" +
		"as of the last fetch or push; git fetch origin updates it\n\n"
	if stdout != header {
		t.Fatalf("stdout = %q, want header only %q", stdout, header)
	}
	if !strings.Contains(stderr, "does not exist yet; the first push creates it") {
		t.Fatalf("missing warning: %q", stderr)
	}

	// A folder that exists without a version folder is refused, as by a fetch, with no partial output.
	if err := os.MkdirAll(a.folder, 0o755); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err = w.runSplit(a.work, "git-remote-syncfolder", "--status", "origin")
	if err == nil || stdout != "" || !strings.Contains(stderr, "is not a git-remote-syncfolder folder") {
		t.Fatalf("--status of a foreign folder: %v, stdout %q, stderr %q", err, stdout, stderr)
	}
}

// TestLegacyMarkerMigrationHint: a pre-version-folder marker explains how to
// migrate.
func TestLegacyMarkerMigrationHint(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	if err := os.MkdirAll(a.folder, 0o755); err != nil {
		t.Fatal(err)
	}
	w.write(filepath.Join(a.folder, "git-remote-syncfolder-marker-v1-sha1"), "")

	_, stderr, err := w.gitSplit(a.work, "fetch", "origin")
	if err == nil {
		t.Fatal("fetch of a v1 folder succeeded")
	}
	for _, want := range []string{
		`"git-remote-syncfolder-marker-v1-sha1"`,
		"before version folders",
		"push to a new folder to migrate",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("message missing %q:\n%s", want, stderr)
		}
	}
}

func TestUserHooksDoNotReachInternalRepos(t *testing.T) {
	t.Parallel()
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
	fmt.Fprintf(f, "[core]\n\thooksPath = %s\n", filepath.ToSlash(hooks))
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
