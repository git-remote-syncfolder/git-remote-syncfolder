package helper

import (
	"fmt"
	"io"
	"os"
	"strings"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/folder"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
)

// Status prints each checkout's newest push for a syncfolder remote, oldest
// first, starting a helper session as Git would for a fetch.
func Status(remote string) error {
	if err := enterCheckout(); err != nil {
		return err
	}
	url, err := git.Working.Run("remote", "get-url", remote)
	if err != nil {
		return fmt.Errorf("remote %q is not a syncfolder remote", remote)
	}
	rest, ok := strings.CutPrefix(url, "syncfolder::")
	if !ok {
		return fmt.Errorf("remote %q has URL %q, not a syncfolder:: URL", remote, url)
	}
	if id, err := git.Working.Run("config", "remote."+remote+".syncfolderid"); err != nil || id == "" {
		return fmt.Errorf("remote %q has no checkout ID; fetch or push from this checkout first", remote)
	} else if !folder.ValidID(id) {
		return fmt.Errorf("remote %q has an invalid checkout ID; fetch or push from this checkout to replace it", remote)
	}
	h, err := newHelper(remote, rest)
	if err != nil {
		return err
	}
	defer h.close()
	if err := h.refresh(); err != nil {
		return err
	}
	if err := h.warnMissingFolder(); err != nil {
		return err
	}
	fmt.Printf("%s  %s  (this checkout: %s..)\n\n", Sanitize(remote), Sanitize(url), abbrev(h.self))
	return printLog(os.Stdout, h.c)
}

// enterCheckout sets GIT_DIR as Git does and moves to the worktree root; a
// bare repository keeps the current directory.
func enterCheckout() error {
	gitDir, err := git.Working.Run("rev-parse", "--absolute-git-dir")
	if err != nil {
		// Git requires GIT_DIR to use a bare repository from inside it.
		gitDir, err = git.Working.With("GIT_DIR=.").Run("rev-parse", "--absolute-git-dir")
	}
	if err != nil {
		return fmt.Errorf("not in a Git checkout: %w", err)
	}
	if top, err := git.Working.Run("rev-parse", "--show-toplevel"); err == nil {
		if err := os.Chdir(top); err != nil {
			return err
		}
	}
	return os.Setenv("GIT_DIR", gitDir)
}

// printLog writes the cache's newest peer pushes, sanitized line by line.
func printLog(out io.Writer, c *cache) error {
	s, err := c.Run("log", "--no-walk", "--reverse", "--date=format:%Y-%m-%d %H:%M",
		"--format=%ad  %<(9,trunc)%ae  %an%n%w(0,4,4)%B", "--glob=refs/syncfolder/peers/*")
	if err != nil {
		return err
	}
	for line := range strings.Lines(s) {
		fmt.Fprintln(out, Sanitize(strings.TrimSuffix(line, "\n")))
	}
	return nil
}
