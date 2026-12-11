package folder

import (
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

func TestFolderFormat(t *testing.T) {
	for _, tc := range []struct {
		markers []string
		want    string
		fails   bool
	}{
		{nil, "", false},
		{[]string{MarkerPrefix + "v3-sha1"}, "sha1", false},
		{[]string{MarkerPrefix + "v3-sha256"}, "sha256", false},
		{[]string{MarkerPrefix + "v3-sha1", MarkerPrefix + "v3-sha256"}, "", true},
		{[]string{MarkerPrefix + "v3"}, "", true},
		{[]string{MarkerPrefix + "v1-sha1"}, "", true},
		{[]string{MarkerPrefix + "v2-sha1"}, "", true},
		{[]string{MarkerPrefix + "v1-sha1", MarkerPrefix + "v3-sha1"}, "sha1", false},
		{[]string{MarkerPrefix + "v3-sha1", MarkerPrefix + "v3-sha1.sync-conflict-20261203-010101"}, "sha1", false},
		{[]string{MarkerPrefix + "v3-md5"}, "", true},
	} {
		f := Folder(t.TempDir())
		for _, m := range tc.markers {
			os.WriteFile(f.Path(m), nil, 0o666)
		}
		got, err := f.Format()
		if got != tc.want || (err != nil) != tc.fails {
			t.Errorf("markers %v: format = %q, %v", tc.markers, got, err)
		}
	}
}

func TestFolderCreate(t *testing.T) {
	f := Folder(filepath.Join(t.TempDir(), "new"))
	for range 2 {
		if err := f.Create("sha256"); err != nil {
			t.Fatal(err)
		}
	}
	if b, _ := os.ReadFile(f.Path("README.txt")); string(b) != readme {
		t.Fatalf("README.txt = %q", b)
	}
	if b, err := os.ReadFile(f.Path(MarkerPrefix + "v3-sha256")); err != nil || len(b) != 0 {
		t.Fatalf("marker = %q, %v", b, err)
	}
	if fi, err := os.Stat(f.Path("objects", "pack")); err != nil || !fi.IsDir() {
		t.Fatalf("objects/pack: %v", err)
	}
	if got, err := f.Format(); got != "sha256" || err != nil {
		t.Fatalf("format = %q, %v", got, err)
	}
}

func TestFolderUsable(t *testing.T) {
	root := t.TempDir()
	existing := Folder(filepath.Join(root, "existing"))
	os.MkdirAll(existing.Path(), 0o777)
	os.WriteFile(existing.Path("README.txt"), []byte("mine"), 0o666)
	if err := existing.Usable(); err == nil {
		t.Fatal("folder without a marker is usable")
	}
	if err := existing.Create("sha1"); err == nil {
		t.Fatal("Create initialized a folder without a marker")
	}
	if b, _ := os.ReadFile(existing.Path("README.txt")); string(b) != "mine" {
		t.Fatalf("README.txt rewritten: %q", b)
	}

	f := Folder(filepath.Join(root, "new"))
	if err := f.Usable(); err != nil {
		t.Fatalf("missing folder: %v", err)
	}
	if err := f.Create("sha1"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(f.Path(MarkerPrefix + "v3-sha1")); len(b) != 0 {
		t.Fatalf("marker = %q", b)
	}
	if err := f.Usable(); err != nil {
		t.Fatalf("initialized folder: %v", err)
	}

	// The folder's own files without the marker mean an incomplete sync, not a
	// foreign folder: its README.txt, or checkout repos. A bare repo's objects/
	// does not count.
	os.Remove(f.Path(MarkerPrefix + "v3-sha1"))
	incomplete := "has git-remote-syncfolder files but no marker; the sync may be incomplete"
	if err := f.Usable(); err == nil || !strings.Contains(err.Error(), incomplete) {
		t.Fatalf("folder with README.txt but no marker: %v", err)
	}
	os.Remove(f.Path("README.txt"))
	if err := f.Usable(); err == nil || strings.Contains(err.Error(), incomplete) {
		t.Fatalf("folder with only objects/: %v", err)
	}
	os.MkdirAll(f.Path(strings.Repeat("a", 32)+".git"), 0o777)
	if err := f.Usable(); err == nil || !strings.Contains(err.Error(), incomplete) {
		t.Fatalf("folder with checkout repos but no marker: %v", err)
	}
}

// TestRobustCreateFailsAfterMarker: the marker is the folder's identity, so a
// Create that fails at a later step leaves a folder that Usable accepts.
func TestRobustCreateFailsAfterMarker(t *testing.T) {
	f := Folder(filepath.Join(t.TempDir(), "new"))
	mkdirAll = func(path string, perm os.FileMode) error {
		if strings.HasSuffix(path, filepath.Join("objects", "pack")) {
			return os.ErrPermission
		}
		return os.MkdirAll(path, perm)
	}
	defer func() { mkdirAll = os.MkdirAll }()
	if err := f.Create("sha1"); err == nil {
		t.Fatal("Create succeeded with a blocked objects directory")
	}
	if _, err := os.Stat(f.Path(markerName("sha1"))); err != nil {
		t.Fatalf("marker missing after a failed Create: %v", err)
	}
	if err := f.Usable(); err != nil {
		t.Fatalf("folder after a failed Create is unusable: %v", err)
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
	f := Folder(filepath.Join(root, "folder"))
	if err := f.Create("sha1"); err != nil {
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
	if names, err := os.ReadDir(f.Path("objects", "pack")); err != nil || len(names) != 3 {
		t.Fatalf("objects wrote %v, %v; want a pack, index and reverse index", names, err)
	}
}

func TestInitCheckoutRewritesAlternates(t *testing.T) {
	id := "0123456789abcdef0123456789abcdef"
	f := Folder(filepath.Join(t.TempDir(), "folder"))
	if err := f.Create("sha1"); err != nil {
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

func TestRemoveLocks(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "refs", "heads"), 0o777)
	for _, name := range []string{"packed-refs.lock", "refs/heads/main.lock", "refs/heads/main"} {
		os.WriteFile(filepath.Join(dir, name), nil, 0o666)
	}
	if err := RemoveLocks(dir); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"packed-refs.lock": false, "refs/heads/main.lock": false, "refs/heads/main": true} {
		if _, err := os.Stat(filepath.Join(dir, name)); (err == nil) != want {
			t.Errorf("%s exists = %v", name, err == nil)
		}
	}
}
