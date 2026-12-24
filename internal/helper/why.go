package helper

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/eventlog"
)

// Each explanation of the view has one sentence here, which both fetch
// warnings and --status use. They state facts; docs/design.md says what to do.

// winsWhy explains a push that wins over losers, named by their conflict refs.
func winsWhy(losers []string) string {
	return "diverged: this push wins over " + strings.Join(losers, ", ")
}

// mergesWhy explains a branch shown as the merge of parts.
func mergesWhy(parts []eventlog.Entry) string {
	var pushes []string
	for _, e := range parts {
		pushes = append(pushes, abbrev(e.Value.String())+" by "+cmp.Or(e.Name, eventlog.ShortID(e.Checkout)))
	}
	return "merges diverged pushes: " + strings.Join(pushes, ", ")
}

// conflictWhy explains a conflict ref: its ref diverged, or clashes.
func conflictWhy(c eventlog.Conflict) string {
	if c.Clash == (eventlog.RefName{}) {
		return fmt.Sprintf("conflict ref of %s, which diverged", shortRef(c.Ref.String()))
	}
	return fmt.Sprintf("conflict ref of %s, which clashes with %s", shortRef(c.Ref.String()), shortRef(c.Clash.String()))
}

// droppedWhy explains a conflict ref that is not shown.
func droppedWhy(d eventlog.Collision) string {
	name, ref := shortRef(d.ConflictRef.String()), shortRef(d.Ref.String())
	if d.ConflictRef == d.Kept {
		return fmt.Sprintf("%s: conflict ref of %s, but another push has this name", name, ref)
	}
	return fmt.Sprintf("%s: conflict ref of %s, clashes with %s", name, ref, shortRef(d.Kept.String()))
}

// viewWarnings lists what a fetch warns about the view on every refresh: each
// conflict ref of a clash and each conflict ref not shown, sorted.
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
