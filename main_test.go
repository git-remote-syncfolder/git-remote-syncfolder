package main

import (
	"os"
	"strings"
	"testing"
)

// TestHelpMatchesReadme: every command synopsis in the README appears in the
// help, with its {placeholders} written <placeholders>.
func TestHelpMatchesReadme(t *testing.T) {
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for line := range strings.Lines(string(readme)) {
		if cmd, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "    git-remote-syncfolder "); ok {
			n++
			cmd = "git-remote-syncfolder " + strings.NewReplacer("{", "<", "}", ">").Replace(cmd)
			if !strings.Contains(help, cmd) {
				t.Errorf("help lacks %q", cmd)
			}
		}
	}
	if n == 0 {
		t.Fatal("no command synopsis found in README.md")
	}
}
