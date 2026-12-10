package helper

import (
	"fmt"
	"slices"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/eventlog"
)

// Each explanation of the view has one sentence here, which both fetch
// warnings and --status use.

// renamedWhy explains a name shown renamed because it clashes.
func renamedWhy(r eventlog.Rename) string {
	return fmt.Sprintf("renamed: %s clashes with %s, which wins; delete it or push it under another name",
		shortRef(r.Name.String()), shortRef(r.Kept.String()))
}

// droppedWhy explains a ref that is not shown because it clashes even when renamed.
func droppedWhy(d eventlog.Collision) string {
	return fmt.Sprintf("%s: clashes with %s, even when renamed", shortRef(d.Dropped.String()), shortRef(d.Kept.String()))
}

// viewWarnings lists what a fetch warns about the view on every refresh: each
// renamed name and each dropped ref, sorted.
func viewWarnings(v eventlog.View) []string {
	var lines []string
	for _, r := range v.Renamed {
		lines = append(lines, shortRef(r.Shown.String())+": "+renamedWhy(r))
	}
	for _, d := range v.Dropped {
		lines = append(lines, "not shown: "+droppedWhy(d))
	}
	slices.Sort(lines)
	return lines
}
