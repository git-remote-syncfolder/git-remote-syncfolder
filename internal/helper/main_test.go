package helper

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
)

// TestMain isolates all tests from the user's Git config once, so tests need
// no t.Setenv and can run in parallel.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "git-remote-syncfolder-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	cfg := filepath.Join(dir, "gitconfig")
	if err := os.WriteFile(cfg, []byte("[user]\nname = T\nemail = t@example.com\n[init]\ndefaultBranch = main\n[safe]\nbareRepository = explicit\n"), 0o666); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for _, name := range git.LocalEnvVars() {
		os.Unsetenv(name)
	}
	os.Setenv("HOME", dir)
	os.Setenv("USERPROFILE", dir) // HOME on Windows
	os.Setenv("GIT_CONFIG_GLOBAL", cfg)
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
