package helper

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/eventlog"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/folder"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
)

// gcUsage is the command's usage error.
const gcUsage = "usage: git-remote-syncfolder --gc [--expire=<time>] [--confirm-uploads-done] [{remote}]"

// GC deletes objects no accepted entry needs any more from a remote's folder.
func GC(args []string) error {
	if !git.AtLeast(2, 43) {
		return errors.New("--gc needs Git 2.43 or newer")
	}
	expire := "2.weeks.ago"
	confirm := false
	var rest []string
	for _, arg := range args {
		switch {
		case arg == "--confirm-uploads-done":
			confirm = true
		case strings.HasPrefix(arg, "--expire="):
			expire = strings.TrimPrefix(arg, "--expire=")
		case strings.HasPrefix(arg, "-"):
			return errors.New(gcUsage)
		default:
			rest = append(rest, arg)
		}
	}
	r, extra, err := findRemote(rest)
	if err != nil {
		return err
	}
	if len(extra) > 0 {
		return errors.New(gcUsage)
	}
	repo, _, err := findCheckout()
	if err != nil {
		return err
	}
	cutoff, err := expireTime(repo, expire)
	if err != nil {
		return err
	}
	path, err := folderPath(r.base, strings.TrimPrefix(r.url, "syncfolder::"))
	if err != nil {
		return err
	}
	h, err := newHelper(repo, nil, r.name, path)
	if err != nil {
		return err
	}
	defer h.close()
	if h.self == "" {
		return fmt.Errorf("remote %q has no checkout ID; fetch or push from this checkout first", r.name)
	}
	format, err := h.f.Format()
	if err != nil {
		return err
	}
	if format == "" {
		return fmt.Errorf("%s does not exist yet; push first", h.f)
	}
	if _, err := os.Stat(h.f.Path("objects")); err != nil {
		return fmt.Errorf("%s has no objects yet; try again once the sync tool has delivered them", h.f)
	}
	if err := h.refresh(); err != nil {
		return err
	}
	if err := h.repair(); err != nil {
		return fmt.Errorf("restoring lost objects failed: %w", err)
	}
	keep, before, err := h.gcGroups(cutoff)
	if err != nil {
		return err
	}
	store := h.store()
	keptObjects, err := gcWalk(store, keep)
	if err != nil {
		return err
	}
	gone, err := gcWalk(store, before)
	if err != nil {
		return err
	}
	var garbage []string
	for id := range gone {
		if !keptObjects[id] {
			garbage = append(garbage, id)
		}
	}
	slices.Sort(garbage)
	if err := h.f.InitCheckout(h.self, format); err != nil {
		return err
	}
	res, err := h.f.DropGarbage(h.self, format, garbage, time.Unix(cutoff, 0), confirm)
	if err != nil {
		return err
	}
	printResult(os.Stdout, res)
	return nil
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
// entries replaced at or after cutoff, and present values replaced before it.
func (h *helper) gcGroups(cutoff int64) (keep, before []string, err error) {
	store := h.store()
	group1 := kept(h.st.events)
	if _, err := store.Pipe(asLines(group1), "rev-list", "--objects", "--quiet", "--stdin"); err != nil {
		return nil, nil, h.incompleteAccepted(store)
	}
	replaced := eventlog.Replaced(h.st.events)
	var recent, old []string
	eachEntry(h.st.events, replaced, func(ch eventlog.Change, date int64, isReplaced bool) {
		if !isReplaced {
			return
		}
		if oid, ok := ch.Value.OID(); ok {
			if date >= cutoff {
				recent = append(recent, oid.String())
			} else {
				old = append(old, oid.String())
			}
		}
	})
	group2, err := present(store, recent)
	if err != nil {
		return nil, nil, err
	}
	if before, err = present(store, old); err != nil {
		return nil, nil, err
	}
	return slices.Concat(group1, group2), before, nil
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

// printResult writes what a run did and what a later run will delete.
func printResult(out io.Writer, res folder.CombineResult) {
	if res.DeletedPacks == 0 && res.PendingPacks == 0 && !res.WrotePack {
		fmt.Fprintln(out, "nothing to delete")
		return
	}
	if res.DeletedPacks > 0 {
		fmt.Fprintf(out, "deleted %d pack(s), %d bytes\n", res.DeletedPacks, res.DeletedBytes)
	}
	if res.WrotePack {
		fmt.Fprint(out, "wrote a new pack")
		if res.PendingPacks == 0 {
			fmt.Fprintln(out)
			return
		}
		fmt.Fprint(out, "; ")
	}
	if res.PendingPacks > 0 {
		fmt.Fprintf(out, "a later run can delete %d pack(s), %d bytes, after %s; --gc --confirm-uploads-done deletes them now if the sync tool has uploaded everything\n",
			res.PendingPacks, res.PendingBytes, res.DeleteAfter.Local().Format("2006-01-02 15:04"))
	}
}
