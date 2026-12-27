package git

import (
	"os"
	"path/filepath"
	"testing"
)

// TestNoHooksFromDevNull: any user may create C:\dev\null, which is what Git
// makes of the hooks path /dev/null, so no hook in it may run.
func TestNoHooksFromDevNull(t *testing.T) {
	root := t.TempDir()
	dev := filepath.VolumeName(root) + `\dev`
	if _, err := os.Stat(dev); err == nil {
		t.Skipf("%s exists", dev)
	}
	t.Cleanup(func() { os.RemoveAll(dev) })
	if err := os.MkdirAll(filepath.Join(dev, "null"), 0o777); err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(dev, "null", "reference-transaction")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o777); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	g := Bare(filepath.Join(root, "x.git"))
	if _, err := g.Run("init", "-q", "--bare"); err != nil {
		t.Fatal(err)
	}
	id, err := g.Pipe("x", "hash-object", "-w", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run("update-ref", "refs/x", id); err != nil {
		t.Fatalf("a hook in %s ran: %v", dev, err)
	}
}
