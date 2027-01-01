package helper

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/eventlog"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/folder"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
)

// GC deletes what no branch or tag needs any more from a remote's folder, then
// cleans up.
func GC(args []string) error {
	expire, dryRun := "2.weeks.ago", false
	h, err := openFolder(args, func(arg string) bool {
		value, ok := strings.CutPrefix(arg, "--expire=")
		if ok {
			expire = value
		}
		dryRun = dryRun || arg == "--dry-run"
		return ok || arg == "--dry-run"
	})
	if err != nil {
		return err
	}
	defer h.close()
	cutoff, err := expireTime(h.work, expire)
	if err != nil {
		return err
	}
	if !dryRun {
		if err := h.repair(); err != nil {
			return fmt.Errorf("restoring lost objects failed: %w", err)
		}
	}
	if ids := h.st.unreadable; len(ids) > 0 {
		// Its newer pushes may need what its accepted ones deleted.
		return fmt.Errorf("cannot read the log of checkout %s in the folder; the sync may be incomplete, try again later", eventlog.ShortID(ids[0]))
	}
	keep, old, err := h.gcGroups(cutoff)
	if err != nil {
		return err
	}
	store := h.store()
	keptObjects, err := gcWalk(store, keep)
	if err != nil {
		return err
	}
	gone, err := gcWalk(store, slices.Collect(maps.Keys(old)))
	if err != nil {
		return err
	}
	var garbage []string
	for id := range gone {
		if !keptObjects[id] {
			garbage = append(garbage, id)
		}
	}
	commits, err := describeCommits(store, old, garbage)
	if err != nil {
		return err
	}
	if !dryRun {
		if err := h.f.InitCheckout(h.self); err != nil {
			return err
		}
	}
	report, err := h.f.DropGarbage(h.self, garbage, time.Unix(cutoff, 0), dryRun)
	if err != nil {
		return err
	}
	commits = slices.DeleteFunc(commits, func(c commit) bool {
		_, dropped := slices.BinarySearch(report.Dropped, c.id)
		return !dropped
	})
	printReport(os.Stdout, commits, report, dryRun)
	return nil
}

// CleanupAssumeUploadsDone runs the cleanup without its one-day wait.
func CleanupAssumeUploadsDone(args []string) error {
	dryRun := false
	h, err := openFolder(args, func(arg string) bool {
		dryRun = dryRun || arg == "--dry-run"
		return arg == "--dry-run"
	})
	if err != nil {
		return err
	}
	defer h.close()
	report, err := h.f.Cleanup(true, dryRun)
	if err != nil {
		return err
	}
	printReport(os.Stdout, nil, report, dryRun)
	for i, name := range report.Uploads {
		if i == 0 {
			fmt.Println("these files must have uploaded:")
		}
		base := path.Join(filepath.Base(string(h.f)), "objects", "pack", strings.TrimSuffix(name, ".pack"))
		fmt.Printf("  %s.pack\n  %s.idx\n", base, base)
	}
	return nil
}

// openFolder opens the folder of the remote in args for a command that changes
// it, and refreshes the cache. option reports whether it knows an option.
func openFolder(args []string, option func(arg string) bool) (*helper, error) {
	var rest []string
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			rest = append(rest, arg)
		} else if !option(arg) {
			return nil, ErrUsage
		}
	}
	if len(rest) > 1 {
		return nil, ErrUsage
	}
	r, _, err := findRemote(rest)
	if err != nil {
		return nil, err
	}
	path, err := folderPath(r.base, strings.TrimPrefix(r.url, "syncfolder::"))
	if err != nil {
		return nil, err
	}
	h, err := newHelper(r.repo, nil, r.name, path)
	if err != nil {
		return nil, err
	}
	if err := h.openStore(); err != nil {
		h.close()
		return nil, err
	}
	return h, nil
}

// openStore refreshes the cache if the folder has a store.
func (h *helper) openStore() error {
	if h.self == "" {
		return fmt.Errorf("remote %q has no checkout ID; fetch or push from this checkout first", h.remote)
	}
	if h.f.Format() == "" {
		return fmt.Errorf("%s does not exist yet; push first", h.root)
	}
	if _, err := os.Stat(h.f.Path("objects")); err != nil {
		return fmt.Errorf("%s has no objects yet; try again once the sync tool has delivered them", h.f)
	}
	return h.refresh()
}

// expireTime resolves a Git expiry date to Unix seconds, capping "now" at now.
func expireTime(repo git.Repo, expire string) (int64, error) {
	out, err := repo.Run("-c", "gc.syncfolderexpire="+expire, "config", "--type=expiry-date", "gc.syncfolderexpire")
	if err != nil {
		return 0, fmt.Errorf("invalid --expire value %q", expire)
	}
	v, err := strconv.ParseUint(out, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid --expire value %q", expire)
	}
	if now := uint64(time.Now().Unix()); v > now {
		v = now
	}
	return int64(v), nil
}

// store returns a repo whose object store is the folder's store only.
func (h *helper) store() git.Repo {
	return h.c.Repo.With("GIT_OBJECT_DIRECTORY=" + h.f.Path("objects"))
}

// gcGroups returns the values GC keeps and walks as old: unreplaced entries plus
// entries replaced at or after cutoff, and present values replaced before it,
// each with a ref that had it.
func (h *helper) gcGroups(cutoff int64) (keep []string, old map[string]string, err error) {
	store := h.store()
	group1 := kept(h.st.events)
	if _, err := store.Pipe(asLines(group1), "rev-list", "--objects", "--quiet", "--stdin"); err != nil {
		return nil, nil, h.incompleteAccepted(store)
	}
	replaced := eventlog.Replaced(h.st.events)
	var recent []string
	old = map[string]string{}
	eachEntry(h.st.events, replaced, func(ch eventlog.Change, date int64, isReplaced bool) {
		if !isReplaced {
			return
		}
		if oid, ok := ch.Value.OID(); ok {
			if date >= cutoff {
				recent = append(recent, oid.String())
			} else {
				old[oid.String()] = shortRef(ch.Ref.String())
			}
		}
	})
	group2, err := present(store, recent)
	if err != nil {
		return nil, nil, err
	}
	gone, err := absent(store, slices.Collect(maps.Keys(old)))
	if err != nil {
		return nil, nil, err
	}
	for _, id := range gone {
		delete(old, id)
	}
	return slices.Concat(group1, group2), old, nil
}

// incompleteAccepted reports the refs whose accepted entries the store does
// not hold completely.
func (h *helper) incompleteAccepted(store git.Repo) error {
	replaced := eventlog.Replaced(h.st.events)
	var lines []string
	eachEntry(h.st.events, replaced, func(ch eventlog.Change, _ int64, isReplaced bool) {
		if isReplaced {
			return
		}
		if oid, ok := ch.Value.OID(); ok {
			if _, err := store.Run("rev-list", "--objects", "--quiet", oid.String()); err != nil {
				lines = append(lines, missingLine(ch.Ref, oid.String()))
			}
		}
	})
	if len(lines) == 0 {
		return errors.New("the store lacks objects of accepted pushes; try again later\n" + lostHint)
	}
	slices.Sort(lines)
	lines = slices.Compact(lines)
	return errors.New(strings.Join(append(lines, lostHint), "\n"))
}

// gcWalk returns the objects reachable from values, reading only the store and
// not failing on missing objects.
func gcWalk(store git.Repo, values []string) (map[string]bool, error) {
	out, err := store.Pipe(asLines(values), "rev-list", "--objects", "--no-object-names", "--missing=allow-any", "--stdin")
	if err != nil {
		return nil, err
	}
	objects := map[string]bool{}
	for _, id := range strings.Fields(out) {
		if !strings.HasPrefix(id, "?") {
			objects[id] = true
		}
	}
	return objects, nil
}

// commit is a commit as GC lists it.
type commit struct{ id, ref, subject string }

// describeCommits returns the commits among garbage, newest first, each with a
// ref of old, the replaced values, that led to it.
func describeCommits(store git.Repo, old map[string]string, garbage []string) ([]commit, error) {
	isGarbage := map[string]bool{}
	for _, id := range garbage {
		isGarbage[id] = true
	}
	values := map[string][]string{}
	for id, ref := range old {
		values[ref] = append(values[ref], id)
	}
	refs := map[string]string{}
	for _, ref := range slices.Sorted(maps.Keys(values)) {
		out, err := store.Pipe(asLines(values[ref]), "rev-list", "--missing=allow-any", "--stdin")
		if err != nil {
			return nil, err
		}
		for _, id := range strings.Fields(out) {
			if isGarbage[id] && refs[id] == "" {
				refs[id] = ref
			}
		}
	}
	if len(refs) == 0 {
		return nil, nil
	}
	out, err := store.Pipe(asLines(slices.Collect(maps.Keys(refs))), "log", "--no-walk", "--format=%H %s", "--stdin")
	if err != nil {
		return nil, err
	}
	var commits []commit
	for line := range strings.Lines(out) {
		id, subject, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		commits = append(commits, commit{id, refs[id], subject})
	}
	return commits, nil
}

// printReport writes what a run did, or that there was nothing to do.
func printReport(out io.Writer, dropped []commit, r folder.Report, dryRun bool) {
	lines := reportLines(r, dryRun)
	for _, c := range dropped {
		fmt.Fprintf(out, "%s %s  %s  \"%s\"\n", verb("dropped", "drop", dryRun), c.id[:7], Sanitize(c.ref), Sanitize(c.subject))
	}
	for _, line := range lines {
		fmt.Fprintln(out, line)
	}
	if len(lines) == 0 {
		fmt.Fprintln(out, "nothing to do")
	}
}

// reportLines describes a run, one line for each thing it did.
func reportLines(r folder.Report, dryRun bool) []string {
	var lines []string
	add := func(past, present string, n folder.Packs, reason string) {
		if n.Count > 0 {
			noun := "packs"
			if n.Count == 1 {
				noun = "pack"
			}
			lines = append(lines, fmt.Sprintf("%s %d %s, %s: %s", verb(past, present, dryRun), n.Count, noun, sizeText(n.Bytes), reason))
		}
	}
	add("deleted", "delete", r.Garbage, "only unneeded content")
	add("rewrote", "rewrite", r.Rewritten, "without unneeded content")
	add("deleted", "delete", r.Replaced, "redundant")
	add("merged", "merge", r.Merged, "into one pack")
	marked := folder.Packs{Count: r.Rewritten.Count + r.Merged.Count, Bytes: r.Rewritten.Bytes + r.Merged.Bytes}
	add("marked", "mark", marked, fmt.Sprintf("for deletion after %s (or immediately with manual --cleanup-assume-uploads-done)",
		r.Until.Local().Format("2006-01-02 15:04")))
	return lines
}

// verb returns past, or "would" and present for a dry run, padded to align.
func verb(past, present string, dryRun bool) string {
	if dryRun {
		return fmt.Sprintf("%-13s", "would "+present)
	}
	return fmt.Sprintf("%-8s", past)
}
