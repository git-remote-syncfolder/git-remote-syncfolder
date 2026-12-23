package folder

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
)

func TestFolderIDsIgnoreUnknownEntries(t *testing.T) {
	f := Folder(t.TempDir())
	id := "0123456789abcdef0123456789abcdef"
	for _, dir := range []string{id + ".git", ".stfolder", "objects", "notes.git", "0123456789ABCDEF0123456789ABCDEF.git", id + ".sync-conflict-20261203.git"} {
		os.Mkdir(f.Path(dir), 0o777)
	}
	for _, file := range []string{"README.txt", ".DS_Store", "fedcba9876543210fedcba9876543210.git"} {
		os.WriteFile(f.Path(file), nil, 0o666)
	}
	ids, err := f.IDs()
	if err != nil || !slices.Equal(ids, []string{id}) {
		t.Fatalf("ids = %v, %v", ids, err)
	}
	if ids, err := Folder(f.Path("missing")).IDs(); err != nil || ids != nil {
		t.Fatalf("missing folder: %v, %v", ids, err)
	}
}

func TestResolve(t *testing.T) {
	for _, tc := range []struct {
		name       string
		missing    bool
		entries    []string
		wantFolder string
		wantFormat string
		wantErr    string
	}{
		{"missing root", true, nil, "", "", ""},
		{"empty root", false, nil, "", "", "not a git-remote-syncfolder folder"},
		{"only README", false, []string{"README.txt"}, "", "", "no version folder"},
		{"v1-sha1", false, []string{"v1-sha1/"}, "v1-sha1", "sha1", ""},
		{"v1-sha256", false, []string{"v1-sha256/"}, "v1-sha256", "sha256", ""},
		{"both formats", false, []string{"v1-sha1/", "v1-sha256/"}, "", "", "different object formats"},
		{"newer", false, []string{"v2-sha1/"}, "", "", "created by a newer version"},
		{"newer beside own", false, []string{"v1-sha1/", "v2-sha1/"}, "", "", "created by a newer version"},
		{"huge newer", false, []string{"v99999999999999999999-x/"}, "", "", "created by a newer version"},
		{"v0", false, []string{"v0-sha1/"}, "", "", "unsupported version folder"},
		{"leading zero", false, []string{"v01-sha1/"}, "", "", "unsupported version folder"},
		{"other suffix", false, []string{"v1-blake3/"}, "", "", "unsupported version folder"},
		{"conflicted copy", false, []string{"v1-sha1/", "v1-sha1 (conflicted copy)/"}, "", "", "conflicted copy"},
		{"legacy marker", false, []string{legacyMarkerPrefix + "v3-sha1"}, "", "", "before version folders"},
		{"legacy beside own", false, []string{"v1-sha1/", legacyMarkerPrefix + "v3-sha1"}, "", "", "before version folders"},
		{"newer beside legacy", false, []string{"v2-sha1/", legacyMarkerPrefix + "v3-sha1"}, "", "", "created by a newer version"},
		{"ignored beside own", false, []string{
			"v1-sha1/", ".DS_Store", "video.mp4", "vacation/", "v1",
		}, "v1-sha1", "sha1", ""},
		// V1-sha1 cannot coexist with v1-sha1 on a case-insensitive filesystem.
		{"ignored only", false, []string{".DS_Store", "video.mp4", "vacation/", "v1", "V1-sha1"}, "", "", "not a git-remote-syncfolder folder"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "folder")
			if !tc.missing {
				if err := os.MkdirAll(root, 0o777); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range tc.entries {
				path := filepath.Join(root, strings.TrimSuffix(name, "/"))
				if strings.HasSuffix(name, "/") {
					if err := os.MkdirAll(path, 0o777); err != nil {
						t.Fatal(err)
					}
				} else if err := os.WriteFile(path, nil, 0o666); err != nil {
					t.Fatal(err)
				}
			}
			f, err := Resolve(root, nil)
			format := f.Format()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Resolve: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Resolve error = %v, want %q", err, tc.wantErr)
			}
			want := Folder("")
			if tc.wantFolder != "" {
				want = Folder(filepath.Join(root, tc.wantFolder))
			}
			if f != want || format != tc.wantFormat {
				t.Fatalf("Resolve = %q, %q; want %q, %q", f, format, want, tc.wantFormat)
			}
		})
	}
}

// TestZeroFolderHasNoPaths: a missing root's paths never reach the cwd.
func TestZeroFolderHasNoPaths(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("objects", 0o777); err != nil {
		t.Fatal(err)
	}
	var f Folder
	if _, err := os.Stat(f.Path("objects")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Stat(zero Folder objects) = %v, want not exist", err)
	}
	if ids, err := f.IDs(); ids != nil || err != nil {
		t.Fatalf("IDs = %v, %v", ids, err)
	}
}

func TestReadmeText(t *testing.T) {
	want := "This folder is a Git remote managed by git-remote-syncfolder.\n" +
		"Do not edit, move or delete files in it; use Git with a syncfolder:: URL.\n" +
		"https://gitlab.com/git-remote-syncfolder/git-remote-syncfolder\n"
	if readme != want {
		t.Fatalf("README.txt text changed:\n%q", readme)
	}
}

func TestFolderCreate(t *testing.T) {
	root := filepath.Join(t.TempDir(), "new")
	f, err := Create(root, "sha256")
	if err != nil {
		t.Fatal(err)
	}
	if want := Folder(filepath.Join(root, "v1-sha256")); f != want {
		t.Fatalf("folder = %q, want %q", f, want)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "README.txt")); string(b) != readme {
		t.Fatalf("README.txt = %q", b)
	}
	if fi, err := os.Stat(f.Path("objects", "pack")); err != nil || !fi.IsDir() {
		t.Fatalf("objects/pack: %v", err)
	}
	if got := f.Format(); got != "sha256" {
		t.Fatalf("format = %q", got)
	}
	again, err := Create(root, "sha256")
	if err != nil || again != f {
		t.Fatalf("second Create = %q, %v", again, err)
	}
}

// TestRobustCreateFailsBeforeReadme: the version folder comes before README.txt,
// so an interrupted create is still resolvable.
func TestRobustCreateFailsBeforeReadme(t *testing.T) {
	root := filepath.Join(t.TempDir(), "new")
	mkdirAll = func(path string, perm os.FileMode) error {
		if strings.HasSuffix(path, filepath.Join("objects", "pack")) {
			_ = os.MkdirAll(filepath.Dir(filepath.Dir(path)), 0o777)
			return os.ErrPermission
		}
		return os.MkdirAll(path, perm)
	}
	defer func() { mkdirAll = os.MkdirAll }()
	if _, err := Create(root, "sha1"); err == nil {
		t.Fatal("Create succeeded with a blocked objects directory")
	}
	if _, err := os.Stat(filepath.Join(root, "v1-sha1")); err != nil {
		t.Fatalf("version folder missing after a failed Create: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "README.txt")); !os.IsNotExist(err) {
		t.Fatalf("README.txt written before the version folder: %v", err)
	}
}

// TestRobustWritePackSkipsEmptyPack: a push without new objects (a delete, or a
// value already in the store) must not leave an empty pack behind.
func TestRobustWritePackSkipsEmptyPack(t *testing.T) {
	root := t.TempDir()
	g := git.Bare("")
	if _, err := g.Run("init", "-q", "--bare", filepath.Join(root, "repo")); err != nil {
		t.Fatal(err)
	}
	g = git.Bare(filepath.Join(root, "repo"))
	f, err := Create(filepath.Join(root, "folder"), "sha1")
	if err != nil {
		t.Fatal(err)
	}
	tree, err := g.Run("mktree")
	if err != nil {
		t.Fatal(err)
	}
	commit, err := g.With("GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@e",
		"GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@e").Pipe("x\n", "commit-tree", tree)
	if err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(root, "stage")
	for _, revs := range []string{"", commit + "\n^" + commit} {
		if err := f.WritePack(g, stage, revs); err != nil {
			t.Fatal(err)
		}
		if names, err := os.ReadDir(f.Path("objects", "pack")); err != nil || len(names) != 0 {
			t.Fatalf("revs %q wrote packs: %v, %v", revs, names, err)
		}
	}
	if err := f.WritePack(g, stage, commit); err != nil {
		t.Fatal(err)
	}
	if names, err := os.ReadDir(f.Path("objects", "pack")); err != nil || len(names) != 2 {
		t.Fatalf("objects wrote %v, %v; want a pack and its index", names, err)
	}
}

func TestInitCheckoutRewritesAlternates(t *testing.T) {
	id := "0123456789abcdef0123456789abcdef"
	f, err := Create(filepath.Join(t.TempDir(), "folder"), "sha1")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.InitCheckout(id, "sha1"); err != nil {
		t.Fatal(err)
	}
	alternates := f.Path(id+".git", "objects", "info", "alternates")
	for _, content := range []string{"", "../../elsewhere\n", "../../objects"} {
		if err := os.WriteFile(alternates, []byte(content), 0o666); err != nil {
			t.Fatal(err)
		}
		if err := f.InitCheckout(id, "sha1"); err != nil {
			t.Fatalf("content %q: %v", content, err)
		}
		if b, err := os.ReadFile(alternates); err != nil || string(b) != "../../objects\n" {
			t.Fatalf("content %q: alternates = %q, %v", content, b, err)
		}
	}
}

// TestPackRefs: refs are packed from packRefsAt loose ones on, not counting the
// log and Git's per-worktree refs, which always stay loose.
func TestPackRefs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo.git")
	g := git.Bare(dir)
	run := func(stdin string, args ...string) string {
		t.Helper()
		out, err := g.Pipe(stdin, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	run("", "init", "-q", "--bare", "--template=")
	blob := run("x", "hash-object", "-w", "--stdin")
	alwaysLoose := []string{"refs/syncfolder/log", "refs/bisect/bad", "refs/worktree/x", "refs/rewritten/x"}
	for _, ref := range alwaysLoose {
		run("", "update-ref", ref, blob)
	}
	for i := 1; i <= packRefsAt; i++ {
		run("", "update-ref", fmt.Sprintf("refs/tags/a/t%d", i), blob)
		if err := PackRefs(g, dir); err != nil {
			t.Fatal(err)
		}
		_, err := os.Stat(filepath.Join(dir, "packed-refs"))
		if packed := err == nil; packed != (i == packRefsAt) {
			t.Fatalf("with %d loose refs, packed = %v", i, packed)
		}
	}
	for _, ref := range alwaysLoose {
		if _, err := os.Stat(filepath.Join(dir, ref)); err != nil {
			t.Fatalf("%s packed: %v", ref, err)
		}
	}
	if out := run("", "for-each-ref", "refs/tags/"); strings.Count(out, "\n")+1 != packRefsAt {
		t.Fatalf("tags after packing: %q", out)
	}
}

func TestRemoveLocks(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "refs", "heads"), 0o777)
	for _, name := range []string{"packed-refs.lock", "packed-refs.new", "refs/heads/main.lock", "refs/heads/main", "refs/heads/packed-refs.new"} {
		os.WriteFile(filepath.Join(dir, name), nil, 0o666)
	}
	if err := RemoveLocks(dir); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"packed-refs.lock": false, "packed-refs.new": false, "refs/heads/main.lock": false,
		"refs/heads/main": true, "refs/heads/packed-refs.new": true} {
		if _, err := os.Stat(filepath.Join(dir, name)); (err == nil) != want {
			t.Errorf("%s exists = %v", name, err == nil)
		}
	}
}

// TestCreateRefusesOtherFormat: Create never writes into a version folder of
// another object format.
func TestCreateRefusesOtherFormat(t *testing.T) {
	root := filepath.Join(t.TempDir(), "folder")
	if err := os.MkdirAll(filepath.Join(root, "v1-sha256"), 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(root, "sha1"); err == nil || !strings.Contains(err.Error(), "holds sha256 objects") {
		t.Fatalf("Create = %v, want a format refusal", err)
	}
	if _, err := os.Stat(filepath.Join(root, "v1-sha1")); !os.IsNotExist(err) {
		t.Fatalf("Create made v1-sha1: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "README.txt")); !os.IsNotExist(err) {
		t.Fatalf("Create wrote README.txt: %v", err)
	}
}

// TestCreateRepairsExistingVersionFolder: Create fills in objects/pack and
// README.txt for an existing version folder.
func TestCreateRepairsExistingVersionFolder(t *testing.T) {
	root := filepath.Join(t.TempDir(), "folder")
	if err := os.MkdirAll(filepath.Join(root, "v1-sha1"), 0o777); err != nil {
		t.Fatal(err)
	}
	f, err := Create(root, "sha1")
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(f.Path("objects", "pack")); err != nil || !fi.IsDir() {
		t.Fatalf("objects/pack: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "README.txt")); err != nil {
		t.Fatal(err)
	}
}

// TestResolveFileRoot: a file at the root is not a syncfolder folder.
func TestResolveFileRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(root, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := Resolve(root, nil); err == nil || !strings.Contains(err.Error(), "is not a git-remote-syncfolder folder") {
		t.Fatalf("Resolve(file) = %v, want the friendly error", err)
	}
}
