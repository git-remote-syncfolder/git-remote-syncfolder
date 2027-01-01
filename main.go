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

// help follows the README's usage, in Git's format.
const help = `usage: git-remote-syncfolder <remote> <path>
   or: git-remote-syncfolder --status [<remote>]
   or: git-remote-syncfolder --log [<remote>] [<git log options>]
   or: git-remote-syncfolder --gc [--expire=<time>] [--dry-run] [<remote>]
   or: git-remote-syncfolder --cleanup-assume-uploads-done [--dry-run] [<remote>]
   or: git-remote-syncfolder --version
   or: git-remote-syncfolder --help

Use a synced folder as a Git remote.
https://gitlab.com/git-remote-syncfolder/git-remote-syncfolder

Remote helper: Git runs the first form for syncfolder::<path> URLs
    git remote add origin syncfolder::~/sync/project
    git push -u origin main                 # the first push creates the folder
    git clone syncfolder::~/sync/project    # on another machine, once the folder has synced

Inspect, in a checkout, as of its last fetch or push; changes nothing
    --status                  list the refs, who pushed them and when, and why conflict refs exist
    --log                     show the pushes of all checkouts with git log, newest first

Garbage collection, in a checkout
    --gc                      delete content that no branch or tag needs any more
    --expire=<time>           only what became unneeded before <time> (default: 2.weeks.ago)
    --dry-run                 only show what it would do
    <time> format: https://git-scm.com/docs/git-gc#Documentation/git-gc.txt-gcpruneExpire

Manual cleanup, in a checkout; the automatic one after each push and --gc waits one day
    --cleanup-assume-uploads-done
                              delete redundant packs now, without the one-day wait; only run
                              this if you are sure that all files have uploaded
    --dry-run                 only show what it would do

Settings, with git config
    syncfolder.automerge      show diverged branches merged if they do not conflict (default: false)

Other
    -v, --version             print the version
    -h, --help                print this help

Direct commands need <remote> only if the checkout has several syncfolder remotes.
`

func main() {
	args := os.Args[1:]
	cmd := ""
	if len(args) > 0 {
		cmd = args[0]
	}
	switch cmd {
	case "-v", "--version":
		if len(args) != 1 {
			usageError()
		}
		fmt.Println("git-remote-syncfolder", version.Display())
		return
	case "-h", "--help":
		if len(args) != 1 {
			usageError()
		}
		fmt.Print(help)
		return
	case "--status", "--log", "--gc", "--cleanup-assume-uploads-done":
	default:
		// Git's call; a remote name may start with "-".
		if len(args) != 2 {
			usageError()
		}
	}
	if err := requireGit(); err != nil {
		fatal(err)
	}
	var err error
	switch cmd {
	case "--status":
		err = helper.Status(args[1:])
	case "--gc":
		err = helper.GC(args[1:])
	case "--cleanup-assume-uploads-done":
		err = helper.CleanupAssumeUploadsDone(args[1:])
	case "--log":
		// git log has reported its own failure.
		var exit *exec.ExitError
		if err = helper.Log(args[1:]); errors.As(err, &exit) {
			os.Exit(exit.ExitCode())
		}
	default:
		err = helper.Run(args[0], args[1])
	}
	if errors.Is(err, helper.ErrUsage) {
		usageError()
	}
	if err != nil {
		fatal(err)
	}
}

// usageError prints the help as an error.
func usageError() {
	fmt.Fprint(os.Stderr, help)
	os.Exit(1)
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
