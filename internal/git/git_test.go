package git

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/object"
)

func TestBareIgnoresReplaceRefs(t *testing.T) {
	repo := t.TempDir()
	if _, err := Bare("").Run("init", "-q", "--bare", repo); err != nil {
		t.Fatal(err)
	}
	g := Bare(repo)
	one, err := g.Pipe("one\n", "hash-object", "-w", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	two, err := g.Pipe("two\n", "hash-object", "-w", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run("update-ref", "refs/replace/"+one, two); err != nil {
		t.Fatal(err)
	}
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return name == "GIT_NO_REPLACE_OBJECTS"
	})
	plain := Repo{repo, env}
	if got, err := plain.Run("cat-file", "-p", one); err != nil || got != "two" {
		t.Fatalf("plain cat-file = %q, %v; replace ref not active", got, err)
	}
	if got, err := g.Run("cat-file", "-p", one); err != nil || got != "one" {
		t.Fatalf("bare cat-file = %q, %v; replace ref applied", got, err)
	}
}

func TestIndependent(t *testing.T) {
	repo := t.TempDir()
	if _, err := Bare("").Run("init", "-q", "--bare", repo); err != nil {
		t.Fatal(err)
	}
	g := Bare(repo).With("GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@e",
		"GIT_AUTHOR_DATE=1760000000 +0000", "GIT_COMMITTER_NAME=T",
		"GIT_COMMITTER_EMAIL=t@e", "GIT_COMMITTER_DATE=1760000000 +0000")
	tree, err := g.Run("mktree")
	if err != nil {
		t.Fatal(err)
	}
	parent := ""
	var commits []string
	for range 3 {
		args := []string{"commit-tree", tree}
		if parent != "" {
			args = append(args, "-p", parent)
		}
		if parent, err = g.Pipe("x\n", args...); err != nil {
			t.Fatal(err)
		}
		commits = append(commits, parent)
	}
	if _, err := g.Run("tag", "-a", "t1", "-m", "t1", commits[0]); err != nil {
		t.Fatal(err)
	}
	tag, err := g.Run("rev-parse", "t1")
	if err != nil {
		t.Fatal(err)
	}
	otherTree, err := g.Run("rev-parse", commits[1]+"^{tree}")
	if err != nil {
		t.Fatal(err)
	}
	ids := func(values ...string) []object.ID {
		var oids []object.ID
		for _, v := range values {
			id, err := object.Parse(v, "")
			if err != nil {
				t.Fatal(err)
			}
			oids = append(oids, id)
		}
		return oids
	}
	values := ids(commits[0], commits[1], commits[2], tag, otherTree, commits[0])
	if got, want := NewAncestry(g).Independent(values), ids(commits[2], otherTree); !slices.Equal(got, want) {
		t.Fatalf("independent = %v, want %v", got, want)
	}
	missing := ids(strings.Repeat("0", 40))
	if got := NewAncestry(g).Independent(nil); got != nil {
		t.Fatalf("independent(nil) = %v", got)
	}
	if got := NewAncestry(g).Independent(missing); !slices.Equal(got, missing) {
		t.Fatalf("missing object not independent: %v", got)
	}
}

func TestParseVersion(t *testing.T) {
	for _, tc := range []struct {
		name, out string
		version   string
		major     int
		minor     int
		ok        bool
	}{
		{"old", "git version 2.30.1", "2.30.1", 2, 30, true},
		{"minimum", "git version 2.43.0", "2.43.0", 2, 43, true},
		{"apple", "git version 2.39.5 (Apple Git-154)", "2.39.5", 2, 39, true},
		{"windows", "git version 2.32.0.windows.1", "2.32.0.windows.1", 2, 32, true},
		{"unparseable", "", "", 0, 0, false},
		{"garbage", "git version nope", "", 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			version, major, minor, err := parseVersion(tc.out)
			if tc.ok != (err == nil) {
				t.Fatalf("parseVersion(%q) error = %v, want ok %v", tc.out, err, tc.ok)
			}
			if tc.ok && (version != tc.version || major != tc.major || minor != tc.minor) {
				t.Fatalf("parseVersion(%q) = %q %d.%d, want %q %d.%d", tc.out, version, major, minor, tc.version, tc.major, tc.minor)
			}
		})
	}
}

// TestRepoGetenv: a repo reads its own environment, the last value winning,
// or the process environment without one.
func TestRepoGetenv(t *testing.T) {
	t.Setenv("GIT_REPO_GETENV_TEST", "process")
	if got := Working.Getenv("GIT_REPO_GETENV_TEST"); got != "process" {
		t.Errorf("Working = %q, want process", got)
	}
	r := Working.With("GIT_REPO_GETENV_TEST=a", "GIT_REPO_GETENV_TEST=b")
	if got := r.Getenv("GIT_REPO_GETENV_TEST"); got != "b" {
		t.Errorf("With = %q, want b", got)
	}
	if got := Bare(t.TempDir()).Getenv("GIT_DIR"); got != "" {
		t.Errorf("Bare GIT_DIR = %q, want none", got)
	}
}

// TestLayout: Layout finds what git rev-parse does, even if the path has a line
// break, which Windows does not allow.
func TestLayout(t *testing.T) {
	names := []string{"plain"}
	if runtime.GOOS != "windows" {
		names = append(names, "line\nbreak")
	}
	for _, name := range names {
		dir := filepath.Join(t.TempDir(), name)
		r := Bare(dir)
		if _, err := r.Run("init", "-q", "--bare", "--object-format=sha256"); err != nil {
			t.Fatal(err)
		}
		want, err := r.Run("rev-parse", "--path-format=absolute", "--git-common-dir")
		if err != nil {
			t.Fatal(err)
		}
		commonDir, objects, format, err := r.Layout()
		if err != nil || commonDir != want || objects != want+"/objects" || format != "sha256" {
			t.Errorf("%q: Layout = %q, %q, %q, %v", name, commonDir, objects, format, err)
		}
	}
}

// TestEmptyTree: object.EmptyTree knows what Git writes.
func TestEmptyTree(t *testing.T) {
	for _, format := range []string{"sha1", "sha256"} {
		r := Bare(filepath.Join(t.TempDir(), "x.git"))
		if _, err := r.Run("init", "-q", "--bare", "--object-format="+format); err != nil {
			t.Fatal(err)
		}
		if want, err := r.Run("mktree"); err != nil || object.EmptyTree(format) != want {
			t.Errorf("EmptyTree(%s) = %s, want %s, %v", format, object.EmptyTree(format), want, err)
		}
	}
}
