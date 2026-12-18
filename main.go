// Command git-remote-syncfolder is a Git remote helper for syncfolder:: URLs.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/helper"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/version"
)

// minGitMajor and minGitMinor are the oldest Git whose rev-list --missing
// passes missing commits, which repair and --gc need.
const minGitMajor, minGitMinor = 2, 43

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "-v" || os.Args[1] == "--version") {
		fmt.Println("git-remote-syncfolder", version.Display())
		return
	}
	if err := requireGit(); err != nil {
		fatal(err)
	}
	if len(os.Args) >= 2 && os.Args[1] == "--status" {
		if err := helper.Status(os.Args[2:]); err != nil {
			fatal(err)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "--gc" {
		if err := helper.GC(os.Args[2:]); err != nil {
			fatal(err)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "--log" {
		if err := helper.Log(os.Args[2:]); err != nil {
			// git log has reported its own failure.
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				os.Exit(exit.ExitCode())
			}
			fatal(err)
		}
		return
	}
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: git-remote-syncfolder {remote} {path}; Git runs it for syncfolder::{path} URLs")
		os.Exit(1)
	}
	if err := helper.Run(os.Args[1], os.Args[2]); err != nil {
		fatal(err)
	}
}

// requireGit aborts on a Git older than the minimum or an unreadable version.
func requireGit() error {
	v, major, minor, err := git.Version()
	if err != nil {
		return fmt.Errorf("needs Git %d.%d or newer: %w", minGitMajor, minGitMinor, err)
	}
	if major < minGitMajor || major == minGitMajor && minor < minGitMinor {
		return fmt.Errorf("needs Git %d.%d or newer; found %s", minGitMajor, minGitMinor, v)
	}
	return nil
}

// fatal reports err like Git's helper protocol does, one prefixed line per
// error line.
func fatal(err error) {
	for line := range strings.Lines(err.Error()) {
		fmt.Fprintln(os.Stderr, "git-remote-syncfolder:", helper.Sanitize(strings.TrimSuffix(line, "\n")))
	}
	os.Exit(1)
}
