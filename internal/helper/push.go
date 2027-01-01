package helper

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/eventlog"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/folder"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/object"
)

// pushSpec is one "push [+]<src>:<dst>" command; src is empty for a delete.
type pushSpec struct{ src, dst string }

// Status texts Git's transport-helper.c recognizes; otherRefRejected is ours
// and Git prints it verbatim.
const (
	otherRefRejected = "another ref in this push was rejected"
	funnyRefname     = "funny refname"
	nonCommit        = "invalid new value provided"
	// headPush rejects explicit pushes to HEAD; only the helper sets it.
	headPush = "cannot push to HEAD"
)

// pushRejection is a push rejected before anything is written; statuses holds
// one protocol message per spec, in the same order.
type pushRejection struct {
	statuses []string
}

// Error returns the first specific rejection.
func (r *pushRejection) Error() string {
	if i := slices.IndexFunc(r.statuses, func(s string) bool { return s != otherRefRejected }); i >= 0 {
		return r.statuses[i]
	}
	return otherRefRejected
}

// push reads the batch of push commands starting with arg, applies it as one
// event and reports the result for every ref.
func (h *helper) push(arg string, in *bufio.Reader, out io.Writer) error {
	var specs []pushSpec
	for line := "push " + arg; line != ""; {
		src, dst, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(line, "push "), "+"), ":")
		specs = append(specs, pushSpec{src, dst})
		l, err := in.ReadString('\n')
		if err != nil {
			return err
		}
		line = strings.TrimSuffix(l, "\n")
	}
	err := h.apply(specs)
	for i, s := range specs {
		writePushResult(out, s.dst, specError(err, i))
	}
	fmt.Fprintln(out)
	return nil
}

// specError returns the error to report for spec i of a rejected push.
func specError(err error, i int) error {
	var r *pushRejection
	if errors.As(err, &r) {
		return errors.New(r.statuses[i])
	}
	return err
}

// writePushResult reports one push command on the protocol stream.
func writePushResult(out io.Writer, dst string, err error) {
	if err != nil {
		fmt.Fprintln(out, "error", Sanitize(dst), Sanitize(strings.ReplaceAll(err.Error(), "\n", " ")))
	} else {
		fmt.Fprintln(out, "ok", Sanitize(dst))
	}
}

// apply writes the push as one event: objects to the store, the event to the
// own checkout repo, then the cache; any rejection rejects the whole push.
func (h *helper) apply(specs []pushSpec) error {
	if h.self == "" {
		return errors.New("pushing needs a named remote")
	}
	format := h.workFormat
	if f := h.f.Format(); f != "" && f != format {
		return fmt.Errorf("the folder holds %s objects, this repository %s", f, format)
	}
	c := h.c.withMerges().With("GIT_ALTERNATE_OBJECT_DIRECTORIES=" + h.objects)
	anc, v := git.NewAncestry(c), h.st.view
	changes, statuses, deleted, err := h.changesFor(specs, v, anc, format)
	if err != nil {
		return err
	}
	if _, hasHead := v.Values()[eventlog.Head]; !hasHead {
		head, _ := h.work.Run("symbolic-ref", "-q", "HEAD")
		if value, ok := firstPushHead(head, v, changes, specs, format); ok {
			// Like any pushed ref, it replaces the entries it has seen.
			ch := change(changes, eventlog.Head)
			ch.Value = value
			ch.Replaces = v.Ref(eventlog.Head).Replaces(value, h.self, anc)
		}
	}
	ev := eventlog.Event{Checkout: h.self, Date: time.Now().Unix()}
	for _, ch := range changes {
		ev.Changes = append(ev.Changes, *ch)
	}
	// The event ID is not known yet. It only breaks ties within this checkout:
	// its own entries of a pushed ref are replaced, and a tie between clashing
	// names makes "pending" lose and the push be rejected, so an accepted push
	// has the same view under its real ID.
	pending := ev
	pending.ID = "pending"
	post := eventlog.Combine(append(slices.Clip(h.st.events), pending), anc)
	// A delete change frees its ref only if nothing of it stays live; deleting
	// deleting a conflict ref is recorded as a delete change on its original
	// ref too.
	for _, ch := range ev.Changes {
		if ch.Value.IsDelete() && len(post.Ref(ch.Ref).Live()) == 0 {
			deleted[ch.Ref] = true
		}
	}
	for i, s := range specs {
		if dst, err := eventlog.ParseRef(s.dst); err == nil && s.src != "" && statuses[i] == "" {
			statuses[i] = clashStatus(dst, v, post, deleted)
		}
	}
	if slices.ContainsFunc(statuses, func(s string) bool { return s != "" }) {
		for i, status := range statuses {
			if status == "" {
				statuses[i] = otherRefRejected
			}
		}
		return &pushRejection{statuses: statuses}
	}
	if h.dryRun {
		return nil
	}
	return h.record(c, format, ev, post)
}

// changesFor turns the specs into one change per ref, with each spec's
// rejection status or "", and the names the specs delete. Rejected deletes
// count too, as any rejection rejects the whole push.
func (h *helper) changesFor(specs []pushSpec, v eventlog.View, anc eventlog.Ancestry, format string) (map[eventlog.RefName]*eventlog.Change, []string, map[eventlog.RefName]bool, error) {
	changes := map[eventlog.RefName]*eventlog.Change{}
	statuses := make([]string, len(specs))
	deleted := map[eventlog.RefName]bool{}
	var srcs []string
	for i, s := range specs {
		dst, err := eventlog.ParseRef(s.dst)
		if err != nil {
			statuses[i] = err.Error()
			continue
		}
		if s.src == "" {
			deleted[dst] = true
		}
		if statuses[i] = refuse(s, dst); statuses[i] == "" && s.src != "" {
			srcs = append(srcs, s.src)
		}
	}
	sources := h.resolve(srcs)
	for i, s := range specs {
		if statuses[i] != "" {
			continue
		}
		dst, _ := eventlog.ParseRef(s.dst)
		// Only deletes get here for a conflict ref.
		if c, ok := v.Conflicts[dst]; ok {
			ch := change(changes, c.Ref)
			ch.Replaces = append(ch.Replaces, c.ID)
			continue
		}
		ch := change(changes, dst)
		if s.src != "" {
			src, ok := sources[s.src]
			var err error
			if !ok {
				if src.id, err = h.work.Run("rev-parse", "--verify", s.src); err != nil {
					return nil, nil, nil, err
				}
			}
			if ch.Value, err = eventlog.ParseValue(src.id, format); err != nil {
				return nil, nil, nil, err
			}
			if oid, isObject := ch.Value.OID(); isObject && dst.IsBranch() {
				if !ok {
					if src.kind, err = h.work.Run("cat-file", "-t", oid.String()); err != nil {
						return nil, nil, nil, err
					}
				}
				if src.kind != "commit" {
					statuses[i] = nonCommit
					continue
				}
			}
		}
		rv := v.Ref(dst)
		ch.Rewrite = rv.Rewrite(ch.Value, anc)
		ch.Replaces = append(ch.Replaces, rv.Replaces(ch.Value, h.self, anc)...)
	}
	return changes, statuses, deleted, nil
}

// refuse returns why a push must not name dst, whatever it holds, or "".
func refuse(s pushSpec, dst eventlog.RefName) string {
	switch {
	// HEAD is not advertised for push; Git maps main:HEAD to refs/heads/HEAD.
	case dst.IsHEAD() || s.src != "" && dst.String() == "refs/heads/HEAD":
		return headPush
	// receive-pack allows one-level names such as refs/stash only for deletes.
	case s.src != "" && !strings.Contains(strings.TrimPrefix(dst.String(), "refs/"), "/"):
		return funnyRefname
	case s.src != "" && dst.IsConflict():
		return s.dst + " has a sync-conflict part and accepts only deletes"
	}
	return ""
}

// source is the object that a pushed name stands for.
type source struct{ id, kind string }

// resolve looks up the pushed names srcs in the working repo with one Git
// command. It leaves out those that Git does not find, or all if it fails.
func (h *helper) resolve(srcs []string) map[string]source {
	if len(srcs) == 0 {
		return nil
	}
	out, err := h.work.Pipe(asLines(srcs), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	lines := strings.Split(out, "\n")
	if err != nil || len(lines) != len(srcs) {
		return nil
	}
	sources := map[string]source{}
	for i, line := range lines {
		switch id, kind, _ := strings.Cut(line, " "); kind {
		case "commit", "tree", "blob", "tag":
			sources[srcs[i]] = source{id, kind}
		}
	}
	return sources
}

// change returns the change of ref, a delete until set.
func change(changes map[eventlog.RefName]*eventlog.Change, ref eventlog.RefName) *eventlog.Change {
	if changes[ref] == nil {
		changes[ref] = &eventlog.Change{Ref: ref, Value: eventlog.DeleteValue()}
	}
	return changes[ref]
}

// describe prints report in a verbose session.
func (h *helper) describe(report folder.Report) {
	if h.verbose {
		for _, line := range reportLines(report, false) {
			h.warn("%s", line)
		}
	}
}

// record writes the accepted event with its view post and refreshes the cache.
func (h *helper) record(c git.Repo, format string, ev eventlog.Event, post eventlog.View) error {
	if err := h.write(c, format, ev, post); err != nil {
		return err
	}
	if report, err := h.f.MergePacks(h.self); err != nil {
		h.warn("push recorded, but merging small packs failed: %v", err)
	} else {
		h.describe(report)
	}
	if report, err := h.f.Cleanup(false, false); err != nil {
		h.warn("push recorded, but the cleanup failed: %v", err)
	} else {
		h.describe(report)
	}
	if err := folder.Repack(h.f.Repo(h.self)); err != nil {
		h.warn("push recorded, but repacking the checkout failed: %v", err)
	}
	if err := folder.PackRefs(h.f.Repo(h.self), h.f.Path(h.self+".git")); err != nil {
		h.warn("push recorded, but packing the checkout's refs failed: %v", err)
	}
	if err := h.refresh(); errors.Is(err, errCopied) {
		return err
	} else if err != nil {
		h.warn("push recorded, but refreshing the cache failed: %v", err)
	} else {
		if err := h.st.incomplete(true); err != nil {
			for line := range strings.Lines(err.Error()) {
				h.warn("push recorded; %s", strings.TrimSpace(line))
			}
		}
	}
	return nil
}

// clashStatus returns a server's message if pushing dst would not show it
// under its own name, or would hide a clashing name shown before; deleted
// names may go.
func clashStatus(dst eventlog.RefName, pre, post eventlog.View, deleted map[eventlog.RefName]bool) string {
	msg := func(other eventlog.RefName) string {
		return fmt.Sprintf("cannot lock ref '%s': '%s' exists; cannot create '%s'", dst, other, dst)
	}
	after := post.Values()
	names := slices.SortedFunc(maps.Keys(pre.Values()), func(x, y eventlog.RefName) int { return strings.Compare(x.String(), y.String()) })
	for _, name := range names {
		if _, ok := after[name]; !ok && !deleted[name] && name != dst && eventlog.Clashes(dst, name) {
			return msg(name)
		}
	}
	if clash, ok := post.Clash(dst); ok {
		return msg(clash)
	}
	return ""
}

// firstPushHead picks HEAD for the first push: the local HEAD branch if shown,
// else a deterministic branch, except when that branch is pushed from HEAD.
func firstPushHead(head string, v eventlog.View, changes map[eventlog.RefName]*eventlog.Change, specs []pushSpec, format string) (eventlog.Value, bool) {
	branches := map[eventlog.RefName]bool{}
	for ref := range v.Refs {
		if ref.IsBranch() {
			branches[ref] = true
		}
	}
	for ref, ch := range changes {
		if !ref.IsBranch() {
			continue
		}
		if ch.Value.IsDelete() {
			delete(branches, ref)
		} else {
			branches[ref] = true
		}
	}
	prefer := eventlog.RefName{}
	if ref, err := eventlog.ParseRef(head); err == nil {
		prefer = ref
	}
	chosen, ok := pickHead(slices.Collect(maps.Keys(branches)), prefer)
	if !ok {
		return eventlog.Value{}, false
	}
	for _, s := range specs {
		if s.src != "HEAD" {
			continue
		}
		if dst, err := eventlog.ParseRef(s.dst); err == nil && dst == chosen {
			return eventlog.Value{}, false
		}
	}
	value, err := eventlog.ParseValue(chosen.String(), format)
	return value, err == nil
}

// write stores the objects of ev, commits it on the own log, and then sets the
// plain refs of the own checkout repo to post, each that can be stored.
func (h *helper) write(c git.Repo, format string, ev eventlog.Event, post eventlog.View) error {
	f, err := folder.Create(h.root, format)
	if err != nil {
		return err
	}
	h.f, h.c.f = f, f
	if err := h.f.InitCheckout(h.self); err != nil {
		return err
	}
	own := h.f.Path(h.self + ".git")
	if err := folder.RemoveLocks(own); err != nil {
		return err
	}
	ownTip := h.st.ownTip
	if ownTip == "" {
		// An unreadable log looks like none; only a repo just created has none.
		if _, err := h.f.Repo(h.self).Run("for-each-ref", "refs/syncfolder/log"); err != nil {
			return fmt.Errorf("cannot read this checkout's log in the folder; the sync may be incomplete: %w", err)
		}
	}
	// The pack skips only what the store has, so it never relies on lost objects.
	have, err := present(h.c.Repo, kept(h.st.events))
	if err != nil {
		return err
	}
	if err := h.f.WritePack(c, filepath.Join(own, "syncfolder"), revs([]eventlog.Event{ev})+negated(have)); err != nil {
		return err
	}
	date := fmt.Sprintf("%d +0000", ev.Date)
	g := h.f.Repo(h.self).With("GIT_AUTHOR_NAME="+h.name(), "GIT_AUTHOR_EMAIL="+h.self, "GIT_AUTHOR_DATE="+date,
		"GIT_COMMITTER_NAME=git-remote-syncfolder", "GIT_COMMITTER_EMAIL="+h.self, "GIT_COMMITTER_DATE="+date)
	args := []string{"commit-tree", object.EmptyTree(format)}
	if ownTip != "" {
		args = append(args, "-p", ownTip)
	}
	if ev.ID, err = g.Pipe(eventlog.Format(ev.Changes), args...); err != nil {
		return err
	}
	// The log counts; the plain refs are only a recovery snapshot.
	old := cmp.Or(ownTip, strings.Repeat("0", len(ev.ID)))
	if _, err := g.Run("update-ref", "refs/syncfolder/log", ev.ID, old); err != nil {
		return err
	}
	h.c.pushed = ev.ID
	want := post.Values()
	for name := range post.Conflicts {
		delete(want, name)
	}
	before, err := refs(g)
	if err != nil {
		return err
	}
	_, stored, err := storeRefs(g, before.view, want, h.stderr)
	if err != nil {
		return err
	}
	if _, _, err := setHead(g, post, stored); err != nil {
		h.warn("push recorded, but setting HEAD in the checkout's snapshot failed: %v", err)
	}
	return nil
}
