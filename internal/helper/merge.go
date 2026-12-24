package helper

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/eventlog"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
)

// mergeIdent is the name and email of the author and committer of computed merges.
// It is fixed, like the date, so that every checkout computes the same commit.
const mergeIdent = "git-remote-syncfolder"

// errConflict reports pushes that do not merge.
var errConflict = errors.New("merge conflict")

// merges is the object directory of the computed merges. It is apart from the
// cache's own objects, so that a computed merge never passes for one that the
// folder holds. It is kept while a stored ref may need it.
func (c *cache) merges() string { return filepath.Join(c.dir, "merges") }

// hasMerges reports whether a stored ref may need a computed merge.
func (c *cache) hasMerges() bool {
	_, err := os.Stat(c.merges())
	return err == nil
}

// withMerges returns the cache's repo with the computed merges, if any.
func (c *cache) withMerges() git.Repo {
	if !c.hasMerges() {
		return c.Repo
	}
	return c.With("GIT_OBJECT_DIRECTORY=" + c.merges())
}

// automerge merges the diverged pushes of each branch in v, the view of events,
// as far as they merge without conflicts. It writes only the merges directory;
// a branch it cannot merge stays as it is.
func (c *cache) automerge(v *eventlog.View, events []eventlog.Event) {
	if !c.merge {
		return
	}
	for ref := range v.Refs {
		if !v.Mergeable(ref) {
			continue
		}
		if err := c.mergeBranch(v, ref, events); err != nil {
			c.warn("cannot merge the diverged pushes of %s: %v", shortRef(ref.String()), err)
		}
	}
}

// mergeBranch merges the diverged pushes of ref unless their objects have not
// all synced, which state.incomplete reports, or that would revive commits.
func (c *cache) mergeBranch(v *eventlog.View, ref eventlog.RefName, events []eventlog.Event) error {
	live := v.Refs[ref].Live()
	var tips []string
	for _, e := range live {
		tips = append(tips, e.Value.String())
	}
	if gone, err := absent(c.Repo, tips); err != nil || len(gone) > 0 {
		return err
	}
	revives, dropped := eventlog.Revives(events, ref, live)
	if revives {
		return nil
	}
	if revives, err := c.revives(tips, dropped); err != nil || revives {
		return err
	}
	if err := c.initMerges(); err != nil {
		return err
	}
	value, parts, err := c.mergeTips(live)
	if err == nil && value != live[0].Value {
		v.Merge(ref, value, parts)
	}
	return err
}

// revives reports whether some but not all tips contain a commit of the
// dropped values. GC may have deleted a part of those.
func (c *cache) revives(tips []string, dropped []eventlog.Value) (bool, error) {
	var ids []string
	for _, v := range dropped {
		if v.IsObject() {
			ids = append(ids, v.String())
		}
	}
	ids, err := present(c.Repo, ids)
	if err != nil || len(ids) == 0 {
		return false, err
	}
	// What all tips contain; without a common commit, Git fails.
	bases, _ := c.Run(append([]string{"merge-base", "--all", "--octopus"}, tips...)...)
	commits := func(ids []string) ([]string, error) {
		out, err := c.Pipe(asLines(ids)+negated(strings.Fields(bases)), "rev-list", "--missing=allow-any", "--stdin")
		return strings.Fields(out), err
	}
	old, err := commits(ids)
	if err != nil || len(old) == 0 {
		return false, err
	}
	some, err := commits(tips)
	seen := map[string]bool{}
	for _, id := range some {
		seen[id] = true
	}
	return slices.ContainsFunc(old, func(id string) bool { return seen[id] }), err
}

// initMerges creates the merges directory, which borrows the cache's objects.
func (c *cache) initMerges() error {
	info := filepath.Join(c.merges(), "info")
	if err := os.MkdirAll(info, 0o777); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(info, "alternates"), []byte(filepath.Join(c.dir, "objects")+"\n"), 0o666)
}

// mergeTips merges the values of live, newest first, into the newest and
// returns the result and the entries it includes. It starts with the oldest, so
// that a later push extends the merge that others already fetched, and drops
// what it has when the next newer value does not merge with it.
func (c *cache) mergeTips(live []eventlog.Entry) (eventlog.Value, []eventlog.Entry, error) {
	// A value pushed twice counts as the newer push.
	var tips []eventlog.Entry
	for _, e := range live {
		if !hasValue(tips, e.Value) {
			tips = append(tips, e)
		}
	}
	last := len(tips) - 1
	value, merged := tips[last].Value, tips[last:]
	for i := last - 1; i >= 0; i-- {
		next, err := c.mergeCommit(tips[i], merged[0], value)
		switch {
		case err == nil:
			value, merged = next, tips[i:i+1+len(merged)]
		case errors.Is(err, errConflict):
			value, merged = tips[i].Value, tips[i:i+1]
		default:
			return eventlog.Value{}, nil, err
		}
	}
	return value, slices.DeleteFunc(slices.Clone(live), func(e eventlog.Entry) bool { return !hasValue(merged, e.Value) }), nil
}

// hasValue reports whether an entry has value.
func hasValue(entries []eventlog.Entry, value eventlog.Value) bool {
	return slices.ContainsFunc(entries, func(e eventlog.Entry) bool { return e.Value == value })
}

// mergeCommit merges value, the merge so far whose newest entry is older, into
// e as a commit that depends only on its arguments.
func (c *cache) mergeCommit(e, older eventlog.Entry, value eventlog.Value) (eventlog.Value, error) {
	date := fmt.Sprintf("%d +0000", e.Date)
	g := c.withMerges().With("GIT_ATTR_NOSYSTEM=1",
		"GIT_AUTHOR_NAME="+mergeIdent, "GIT_AUTHOR_EMAIL="+mergeIdent, "GIT_AUTHOR_DATE="+date,
		"GIT_COMMITTER_NAME="+mergeIdent, "GIT_COMMITTER_EMAIL="+mergeIdent, "GIT_COMMITTER_DATE="+date)
	ours, theirs := e.Value.String(), value.String()
	// Git ignores a missing .gitattributes, which may forbid the merge.
	if _, err := g.Run("rev-list", "--objects", "--quiet", "--no-walk", ours, theirs); err != nil {
		return eventlog.Value{}, err
	}
	cmd := g.Command("-c", "core.attributesFile=/dev/null", "--attr-source="+ours,
		"merge-tree", "--write-tree", "--no-messages", ours, theirs)
	tree, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return eventlog.Value{}, errConflict
	}
	if err != nil {
		if exit != nil {
			err = errors.New(strings.TrimSpace(string(exit.Stderr)))
		}
		return eventlog.Value{}, err
	}
	branch := shortRef(e.Ref.String())
	conflict, err := e.Ref.Conflict(older.Checkout)
	if err != nil {
		return eventlog.Value{}, err
	}
	msg := fmt.Sprintf("Merge branch '%s' into %s\n", shortRef(conflict.String()), branch)
	id, err := g.Pipe(msg, "commit-tree", strings.TrimSpace(string(tree)), "-p", ours, "-p", theirs)
	if err != nil {
		return eventlog.Value{}, err
	}
	return eventlog.ParseValue(id, c.format)
}

// showMerges marks the branches of v whose stored value merges diverged
// pushes, as the last refresh computed it.
func (c *cache) showMerges(v *eventlog.View) error {
	stored, err := refs(c.Repo)
	if err != nil {
		return err
	}
	anc := git.NewAncestry(c.withMerges())
	for ref, rv := range v.Refs {
		value, live := stored[ref], rv.Live()
		oid, ok := value.OID()
		if !ok || !ref.IsBranch() || len(live) < 2 || value == live[0].Value {
			continue
		}
		var parts []eventlog.Entry
		for _, e := range live {
			if tip, ok := e.Value.OID(); ok && anc.IsAncestor(tip, oid) {
				parts = append(parts, e)
			}
		}
		if len(parts) > 0 && parts[0].ID == live[0].ID {
			v.Merge(ref, value, parts)
		}
	}
	return nil
}
