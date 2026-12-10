package e2e_test

// Robustness tests: partial syncs, crashes and concurrent sessions.

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// TestRobustMissingObjectsKeepRemoteBranches: a fetch whose folder has not
// delivered the shared objects yet keeps the remote-tracking branches and fails
// early with one message per affected ref; a value with missing objects must not
// read as a non-commit.
func TestRobustMissingObjectsKeepRemoteBranches(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a, b := w.machine("a"), w.machine("b")
	a.init(w, sha1)
	x := w.pushCommit(a, "x")
	w.git(a.work, "branch", "feature")
	w.git(a.work, "push", "origin", "feature")
	w.sync(a.folder, b.folder)
	b.clone(w)
	y := w.pushCommit(a, "y")
	w.sync(a.folder, b.folder)
	w.git(b.work, "fetch", "origin")
	if got := w.revParse(b.work, "origin/main"); got != y {
		t.Fatalf("origin/main = %s, want %s", got, y)
	}

	// The sync tool has not delivered the shared objects yet.
	objects := filepath.Join(b.folder, "objects")
	aside := filepath.Join(w.root, "objects-aside")
	if err := os.Rename(objects, aside); err != nil {
		t.Fatal(err)
	}
	missing := func(ref, oid string) string {
		return ref + ": the objects of " + oid[:7] + " have not synced yet; try again later"
	}
	checkMissing := func(what, stderr string) {
		t.Helper()
		for _, want := range []string{missing("main", y), missing("feature", x)} {
			if !strings.Contains(stderr, want) {
				t.Fatalf("%s without the shared objects does not report %q:\n%s", what, want, stderr)
			}
			if strings.Count(stderr, want) != 1 {
				t.Fatalf("%s reports %q twice:\n%s", what, want, stderr)
			}
		}
	}

	stdout, stderr, err := w.gitSplit(b.work, "fetch", "origin")
	if err == nil {
		t.Fatalf("fetch without the shared objects succeeded:\n%s\n%s", stdout, stderr)
	}
	checkMissing("fetch", stderr)
	if out, err := w.run(b.work, "git", "rev-parse", "--verify", "origin/main"); err != nil || strings.TrimSpace(out) != y {
		t.Fatalf("origin/main = %q, %v after the fetch, want %s", strings.TrimSpace(out), err, y)
	}
	if out, err := w.run(b.work, "git", "rev-parse", "--verify", "origin/feature"); err != nil || strings.TrimSpace(out) != x {
		t.Fatalf("origin/feature = %q, %v after the fetch, want %s", strings.TrimSpace(out), err, x)
	}

	// All pushes block, even one of an unrelated branch.
	w.git(b.work, "checkout", "-q", "-b", "unrelated")
	z := w.commit(b, "z")
	_, stderr, err = w.gitSplit(b.work, "push", "origin", "unrelated")
	if err == nil {
		t.Fatalf("push without the shared objects succeeded:\n%s", stderr)
	}
	checkMissing("push", stderr)

	// Once the objects arrive, the same push succeeds.
	if err := os.Rename(aside, objects); err != nil {
		t.Fatal(err)
	}
	w.git(b.work, "push", "origin", "unrelated")
	if got := w.lsRemote(b.work, "origin")["refs/heads/unrelated"]; got != z {
		t.Fatalf("unrelated = %q after the push, want %s", got, z)
	}
}

// TestRobustUploadPackHoldsCacheLock: the cache stays locked while
// git-upload-pack serves it, so a concurrent refresh cannot reset it under the
// transfer.
func TestRobustUploadPackHoldsCacheLock(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	cache := filepath.Join(a.work, ".git", "syncfolder", w.cfg(a, "remote.origin.syncfolderid"))

	cmd := exec.Command("git-remote-syncfolder", "origin", "syncfolder::"+a.folder)
	cmd.Dir = a.work
	cmd.Env = append(w.env, "GIT_DIR="+filepath.Join(a.work, ".git"))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stdin.Close()
		cmd.Process.Kill()
		cmd.Wait()
	}()

	fmt.Fprint(stdin, "capabilities\n")
	br := bufio.NewReader(stdout)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("reading capabilities: %v\n%s", err, stderr.String())
		}
		if line == "\n" {
			break
		}
	}
	fmt.Fprint(stdin, "connect git-upload-pack\n")
	// uploadPack writes one empty line once the cache is ready and then serves.
	line, err := br.ReadString('\n')
	if err != nil || line != "\n" {
		t.Fatalf("starting upload-pack: %q, %v\n%s", line, err, stderr.String())
	}

	dir, err := os.Open(cache)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		syscall.Flock(int(dir.Fd()), syscall.LOCK_UN)
		t.Fatal("cache is not locked while upload-pack runs")
	}
}
