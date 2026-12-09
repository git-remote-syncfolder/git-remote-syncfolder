// Command git-remote-syncfolder is a Git remote helper for syncfolder:: URLs.
package main

import (
	"fmt"
	"os"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/helper"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/version"
)

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "-v" || os.Args[1] == "--version") {
		fmt.Println("git-remote-syncfolder", version.Display())
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "--status" {
		if len(os.Args) != 3 {
			fmt.Fprintln(os.Stderr, "usage: git-remote-syncfolder --status <remote>")
			os.Exit(1)
		}
		if err := helper.Status(os.Args[2]); err != nil {
			fatal(err)
		}
		return
	}
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: git-remote-syncfolder <remote> <path>; Git runs it for syncfolder::<path> URLs")
		os.Exit(1)
	}
	if err := helper.Run(os.Args[1], os.Args[2]); err != nil {
		fatal(err)
	}
}

// fatal reports err like Git's helper protocol does.
func fatal(err error) {
	fmt.Fprintln(os.Stderr, "git-remote-syncfolder:", helper.Sanitize(err.Error()))
	os.Exit(1)
}
