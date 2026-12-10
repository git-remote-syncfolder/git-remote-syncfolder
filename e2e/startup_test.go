package e2e_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestStartupRequiresGit232: an old Git aborts before any session work.
func TestStartupRequiresGit232(t *testing.T) {
	t.Parallel()
	bin, err := exec.LookPath("git-remote-syncfolder")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\necho 'git version 2.30.1'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	cmd := exec.Command(bin, "origin", filepath.Join(dir, "folder"))
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("old Git did not abort: %s", out)
	}
	if !strings.Contains(string(out), "needs Git 2.32 or newer; found 2.30.1") {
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
