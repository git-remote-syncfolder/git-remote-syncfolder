package folder

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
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
		{[]string{"format-v1-sha1"}, "sha1", false},
		{[]string{"format-v1-sha256"}, "sha256", false},
		{[]string{"format-v1-sha1", "format-v1-sha256"}, "", true},
		{[]string{"format-v2"}, "", true},
		{[]string{"format-v1-sha1", "format-v2-sha1"}, "", true},
		{[]string{"format-v1-md5"}, "", true},
	} {
		f := Folder(t.TempDir())
		for _, m := range tc.markers {
			os.WriteFile(f.Path(m), nil, 0o666)
		}
		os.WriteFile(f.Path(".format-v1-sha1.icloud"), nil, 0o666)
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
	if b, err := os.ReadFile(f.Path("format-v1-sha256")); err != nil || len(b) != 0 {
		t.Fatalf("marker = %q, %v", b, err)
	}
	if fi, err := os.Stat(f.Path("objects", "pack")); err != nil || !fi.IsDir() {
		t.Fatalf("objects/pack: %v", err)
	}
	if got, err := f.Format(); got != "sha256" || err != nil {
		t.Fatalf("format = %q, %v", got, err)
	}
}

func TestFolderCreateKeepsExistingReadme(t *testing.T) {
	f := Folder(t.TempDir())
	os.WriteFile(f.Path("README.txt"), []byte("mine"), 0o666)
	if err := f.Create("sha1"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(f.Path("README.txt")); string(b) != "mine" {
		t.Fatalf("README.txt rewritten: %q", b)
	}
}

func TestIcloudPending(t *testing.T) {
	f := Folder(t.TempDir())
	os.MkdirAll(f.Path("objects", "pack"), 0o777)
	if f.ICloudPending() {
		t.Fatal("no placeholders yet")
	}
	os.WriteFile(f.Path("objects", "pack", ".pack-1.pack.icloud"), nil, 0o666)
	if !f.ICloudPending() {
		t.Fatal("placeholder not detected")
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
