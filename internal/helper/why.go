package helper

import (
	"fmt"
	"slices"
	"strings"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/eventlog"
)

// Each explanation of the view has one sentence here, which both fetch
// warnings and --status use. They state facts; docs/design.md says what to do.

// winsWhy explains a push that wins over the conflict branches losers.
func winsWhy(losers []string) string {
	return "diverged: this push wins over " + strings.Join(losers, ", ")
}

// conflictWhy explains a conflict branch: its ref diverged, or clashes.
func conflictWhy(c eventlog.Conflict) string {
	if c.Clash == (eventlog.RefName{}) {
		return fmt.Sprintf("conflict branch of %s, which diverged", shortRef(c.Ref.String()))
	}
	return fmt.Sprintf("conflict branch of %s, which clashes with %s", shortRef(c.Ref.String()), shortRef(c.Clash.String()))
}

// droppedWhy explains a conflict branch that is not shown.
func droppedWhy(d eventlog.Collision) string {
	branch, ref := shortRef(d.Branch.String()), shortRef(d.Ref.String())
	if d.Branch == d.Kept {
		return fmt.Sprintf("%s: conflict branch of %s, but another push has this name", branch, ref)
	}
	return fmt.Sprintf("%s: conflict branch of %s, clashes with %s", branch, ref, shortRef(d.Kept.String()))
}

// viewWarnings lists what a fetch warns about the view on every refresh: each
// conflict branch of a clash and each conflict branch not shown, sorted.
func viewWarnings(v eventlog.View) []string {
	var lines []string
	for name, c := range v.Conflicts {
		if c.Clash != (eventlog.RefName{}) {
			lines = append(lines, shortRef(name.String())+": "+conflictWhy(c))
		}
	}
	for _, d := range v.Dropped {
		lines = append(lines, "not shown: "+droppedWhy(d))
	}
	slices.Sort(lines)
	return lines
}
