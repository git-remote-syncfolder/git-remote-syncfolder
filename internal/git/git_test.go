package git

import (
	"os"
	"slices"
	"strings"
	"testing"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/eventlog"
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
	ids := func(values ...string) []eventlog.OID {
		var oids []eventlog.OID
		for _, v := range values {
			id, err := eventlog.ParseOID(v, "")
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
	if got := NewAncestry(g).Independent(nil); got != nil {
		t.Fatalf("independent(nil) = %v", got)
	}
	missing := ids(strings.Repeat("0", 40))
	if got := NewAncestry(g).Independent(missing); !slices.Equal(got, missing) {
		t.Fatalf("missing object not independent: %v", got)
	}
}
