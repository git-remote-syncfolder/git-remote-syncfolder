// Command git-remote-syncfolder is a Git remote helper for syncfolder:: URLs.
package main

import (
	"fmt"
	"os"
	"runtime/debug"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/helper"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/version"
)

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "-v" || os.Args[1] == "--version") {
		var v string
		if info, ok := debug.ReadBuildInfo(); ok {
			v = info.Main.Version
		}
		fmt.Println("git-remote-syncfolder", version.Format(v))
		return
	}
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: git-remote-syncfolder <remote> <path>; Git runs it for syncfolder::<path> URLs")
		os.Exit(1)
	}
	if err := helper.Run(os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, "git-remote-syncfolder:", err)
		os.Exit(1)
	}
}
