package helper

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/eventlog"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/folder"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
)

// pushSpec is one "push [+]<src>:<dst>" command; src is empty for a delete.
type pushSpec struct{ src, dst string }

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
	for _, s := range specs {
		writePushResult(out, s.dst, err)
	}
	fmt.Fprintln(out)
	return nil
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
	format, err := git.Working.Run("rev-parse", "--show-object-format")
	if err != nil {
		return err
	}
	if f, err := h.f.Format(); err != nil {
		return err
	} else if f != "" && f != format {
		return fmt.Errorf("the folder holds %s objects, this repository %s", f, format)
	}
	objects, err := git.Working.Run("rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return err
	}
	c := h.c.With("GIT_ALTERNATE_OBJECT_DIRECTORIES=" + objects)
	anc, v := git.NewAncestry(c), h.st.view
	head, _ := git.Working.Run("symbolic-ref", "-q", "HEAD")
	_, hasHead := v.Refs[eventlog.Head]
	changes := map[eventlog.RefName]*eventlog.Change{}
	get := func(ref eventlog.RefName) *eventlog.Change {
		if changes[ref] == nil {
			changes[ref] = &eventlog.Change{Ref: ref, Value: eventlog.DeleteValue()}
		}
		return changes[ref]
	}
	for _, s := range specs {
		dst, err := eventlog.ParseRef(s.dst)
		if err != nil {
			return fmt.Errorf("%q is not a valid ref", s.dst)
		}
		if e, ok := v.Names[dst]; ok {
			if s.src != "" {
				return fmt.Errorf("%s is a conflict branch and accepts only deletes; merge it into %s", s.dst, e.Ref)
			}
			ch := get(e.Ref)
			ch.Replaces = append(ch.Replaces, e.ID)
			continue
		}
		ch := get(dst)
		if s.src != "" {
			raw, err := git.Working.Run("rev-parse", "--verify", s.src)
			if err != nil {
				return err
			}
			if ch.Value, err = eventlog.ParseValue(raw, format); err != nil {
				return err
			}
			name, _ := git.Working.Run("rev-parse", "--symbolic-full-name", s.src)
			if head != "" && name == head && dst.IsBranch() && !hasHead {
				if value, err := eventlog.ParseValue(dst.String(), format); err == nil {
					get(eventlog.Head).Value = value
				}
			}
		}
		rv := v.Ref(dst)
		ch.Rewrite = rv.Rewrite(ch.Value, anc)
		ch.Replaces = append(ch.Replaces, rv.Replaces(ch.Value, h.self, anc)...)
	}
	if h.dryRun {
		return nil
	}
	ownTip := h.st.ownTip
	if h.st.split {
		lost, err := h.c.log(h.self, "refs/syncfolder/self", "^refs/syncfolder/peers/"+h.self)
		if err != nil {
			return err
		}
		for _, ev := range lost {
			for _, ch := range ev.Changes {
				if changes[ch.Ref] == nil {
					changes[ch.Ref] = &ch
				}
			}
		}
		if err := h.newID(); err != nil {
			return err
		}
		ownTip = ""
	}
	ev := eventlog.Event{Checkout: h.self, Date: time.Now().Unix()}
	for _, ch := range changes {
		ev.Changes = append(ev.Changes, *ch)
	}
	if err := h.write(c, format, ownTip, ev, anc); err != nil {
		return err
	}
	if h.st.split {
		h.c.lock.Close()
		os.RemoveAll(h.c.dir)
		h.c = nil
	}
	return h.refresh()
}

// write stores the objects of ev, commits it on ownTip and sets the own
// checkout repo's log and plain refs in one transaction; if that fails, the
// log alone, then each plain ref that can be stored.
func (h *helper) write(c git.Repo, format, ownTip string, ev eventlog.Event, anc eventlog.Ancestry) error {
	if err := h.f.Create(format); err != nil {
		return err
	}
	if err := h.f.InitCheckout(h.self, format); err != nil {
		return err
	}
	own := h.f.Path(h.self + ".git")
	if err := folder.RemoveLocks(own); err != nil {
		return err
	}
	if err := h.f.WritePack(c, filepath.Join(own, "syncfolder"), revs("", []eventlog.Event{ev})+revs("^", h.st.events)); err != nil {
		return err
	}
	date := fmt.Sprintf("%d +0000", ev.Date)
	g := h.f.Repo(h.self).With("GIT_AUTHOR_NAME="+h.name(), "GIT_AUTHOR_EMAIL="+h.self, "GIT_AUTHOR_DATE="+date,
		"GIT_COMMITTER_NAME=git-remote-syncfolder", "GIT_COMMITTER_EMAIL="+h.self, "GIT_COMMITTER_DATE="+date)
	tree, err := g.Run("hash-object", "-t", "tree", "--stdin")
	if err != nil {
		return err
	}
	args := []string{"commit-tree", tree}
	if ownTip != "" {
		args = append(args, "-p", ownTip)
	}
	if ev.ID, err = g.Pipe(eventlog.Format(ev.Changes), args...); err != nil {
		return err
	}
	post := eventlog.Combine(append(slices.Clip(h.st.events), ev), anc)
	want := post.Values()
	for name := range post.Names {
		delete(want, name)
	}
	logRef := "refs/syncfolder/log"
	old := cmp.Or(ownTip, strings.Repeat("0", len(ev.ID)))
	if _, err = syncRefs(g, want, "update "+logRef+" "+ev.ID+" "+old); err == nil {
		return nil
	}
	// The event log is mandatory; plain refs are only a recovery snapshot.
	if cur, _ := g.Run("for-each-ref", "--format=%(objectname)", logRef); cur != ev.ID {
		if _, err := g.Run("update-ref", logRef, ev.ID, old); err != nil {
			return err
		}
	}
	_, err = syncRefsEach(g, want)
	return err
}
