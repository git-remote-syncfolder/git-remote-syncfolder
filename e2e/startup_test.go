package e2e_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestStartupRequiresGit243: an old Git aborts before any session work.
func TestStartupRequiresGit243(t *testing.T) {
	t.Parallel()
	bin, err := exec.LookPath("git-remote-syncfolder")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, script := range map[string]string{
		"git":     "#!/bin/sh\necho 'git version 2.42.0'\n",
		"git.bat": "@echo git version 2.42.0\r\n", // on Windows
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env := append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	cmd := exec.Command(bin, "origin", filepath.Join(dir, "folder"))
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("old Git did not abort: %s", out)
	}
	if !strings.Contains(string(out), "needs Git 2.43 or newer; found 2.42.0") {
		t.Fatalf("old Git error = %q", out)
	}

	// --version must not need Git, even with no git on PATH.
	cmd = exec.Command(bin, "--version")
	cmd.Env = append(os.Environ(), "PATH="+t.TempDir())
	out, err = cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "git-remote-syncfolder") {
		t.Fatalf("--version = %q, %v", out, err)
	}
}

// TestHelp: --help and -h print the help, and invalid arguments print it as
// an error; neither needs Git.
func TestHelp(t *testing.T) {
	t.Parallel()
	bin, err := exec.LookPath("git-remote-syncfolder")
	if err != nil {
		t.Fatal(err)
	}
	const synopsis = "git-remote-syncfolder --gc [--expire=<time>] [--dry-run] [<remote>]"
	run := func(args ...string) (string, string, error) {
		var stdout, stderr strings.Builder
		cmd := exec.Command(bin, args...)
		cmd.Env = append(os.Environ(), "PATH="+t.TempDir())
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		return stdout.String(), stderr.String(), err
	}
	for _, args := range [][]string{{"--help"}, {"-h"}} {
		if out, _, err := run(args...); err != nil || !strings.Contains(out, synopsis) {
			t.Errorf("%v = %q, %v", args, out, err)
		}
	}
	for _, args := range [][]string{{}, {"origin"}, {"--bogus"}, {"--help", "x"}, {"-v", "x"}, {"a", "b", "c"}} {
		if _, out, err := run(args...); err == nil || !strings.Contains(out, synopsis) {
			t.Errorf("%v = %q, %v", args, out, err)
		}
	}

	// Direct commands check their arguments before looking for a checkout.
	for _, args := range [][]string{{"--status", "a", "b"}, {"--status", "-x"}, {"--gc", "a", "b"},
		{"--cleanup-assume-uploads-done", "a", "b"}, {"--cleanup-assume-uploads-done", "--expire=now"}} {
		cmd := exec.Command(bin, args...)
		cmd.Dir = t.TempDir()
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), synopsis) {
			t.Errorf("%v = %q, %v", args, out, err)
		}
	}
}
