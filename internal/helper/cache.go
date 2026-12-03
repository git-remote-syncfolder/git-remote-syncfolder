package helper

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/eventlog"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/folder"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
)

// cache is the private bare repo with the last-good peer logs and the
// combined view; it is locked while open.
type cache struct {
	git.Repo
	dir  string
	f    folder.Folder
	self string
	lock *os.File
}

// state is a refreshed cache: all accepted events, their view, the folder tip
// of the own log, and whether this checkout was copied.
type state struct {
	events []eventlog.Event
	view   eventlog.View
	ownTip string
	split  bool
}

// openCache locks the cache at dir, creating it with the object format if needed.
func openCache(dir string, f folder.Folder, self, format string) (*cache, error) {
	l, err := lock(dir)
	if err != nil {
		return nil, err
	}
	c := &cache{git.Bare(dir), dir, f, self, l}
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err == nil {
		return c, nil
	}
	args := []string{"init", "-q", "--bare", "--template="}
	if format != "" {
		args = append(args, "--object-format="+format)
	}
	if _, err := c.Run(args...); err != nil {
		l.Close()
		return nil, err
	}
	return c, nil
}

// refresh takes each changed peer log whose objects are all present, then
// computes and writes the combined view.
func (c *cache) refresh() (*state, error) {
	format, err := c.f.Format()
	if err != nil {
		return nil, err
	}
	peers, err := c.Run("for-each-ref", "--format=%(refname:lstrip=3) %(objectname)", "refs/syncfolder/peers/")
	if err != nil {
		return nil, err
	}
	logs, tips := map[string][]eventlog.Event{}, map[string]string{}
	for line := range strings.Lines(peers) {
		id, tip, _ := strings.Cut(strings.TrimSpace(line), " ")
		tips[id] = tip
		if logs[id], err = c.log(id, tip); err != nil {
			return nil, err
		}
	}
	st, incomplete := &state{}, format == ""
	if format != "" {
		alternates := filepath.Join(c.dir, "objects", "info", "alternates")
		if err := os.WriteFile(alternates, []byte(c.f.Path("objects")+"\n"), 0o666); err != nil {
			return nil, err
		}
		ids, err := c.f.IDs()
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			tip, err := c.f.Repo(id).Run("for-each-ref", "--format=%(objectname)", "refs/syncfolder/log")
			if id == c.self {
				st.ownTip = tip
			}
			if err == nil && tip != "" && tip != tips[id] {
				if tip, err = c.accept(id, logs); err == nil {
					tips[id] = tip
				}
			}
			if err != nil {
				warn("keeping the earlier state of checkout %s: %v", id, err)
				incomplete = true
			}
		}
	}
	if incomplete && c.f.ICloudPending() {
		warn("iCloud has not downloaded all files of %s yet; download the folder and retry", c.f)
	}
	if st.split, err = c.checkSelf(tips[c.self]); err != nil {
		return nil, err
	}
	for _, evs := range logs {
		st.events = append(st.events, evs...)
	}
	st.view = eventlog.Combine(st.events, c.self, git.NewAncestry(c.Repo))
	return st, c.writeView(st.view)
}

// accept fetches the log of checkout id and takes it once all its values are present.
func (c *cache) accept(id string, logs map[string][]eventlog.Event) (string, error) {
	tmp := "refs/syncfolder/tmp/" + id
	defer c.Run("update-ref", "-d", tmp)
	if _, err := c.Run("-c", "fetch.unpackLimit=1", "fetch", "-q", "--no-tags", "--no-write-fetch-head", c.f.Path(id+".git"), "+refs/syncfolder/log:"+tmp); err != nil {
		return "", err
	}
	tip, err := c.Run("rev-parse", tmp)
	if err != nil {
		return "", err
	}
	evs, err := c.log(id, tip)
	if err != nil {
		return "", err
	}
	in := revs("", evs)
	for _, evs := range logs {
		in += revs("^", evs)
	}
	if _, err := c.Pipe(in, "rev-list", "--objects", "--quiet", "--stdin"); err != nil {
		return "", fmt.Errorf("objects not (yet) complete: %w", err)
	}
	if _, err := c.Run("update-ref", "refs/syncfolder/peers/"+id, tip); err != nil {
		return "", err
	}
	logs[id] = evs
	return tip, nil
}

// checkSelf moves refs/syncfolder/self to the own log if that descends from
// it; otherwise another copy of this checkout pushed, and it reports a split.
func (c *cache) checkSelf(own string) (split bool, err error) {
	if own == "" {
		return false, nil
	}
	self, err := c.Run("for-each-ref", "--format=%(objectname)", "refs/syncfolder/self")
	switch {
	case err != nil || self == own:
		return false, err
	case self == "" || git.NewAncestry(c.Repo).IsAncestor(self, own):
		_, err = c.Run("update-ref", "refs/syncfolder/self", own)
		return false, err
	}
	warn("the log of checkout %s does not descend from this checkout's last push, so the checkout was copied; the next push uses a new checkout ID", c.self)
	return true, nil
}

// log parses the events of checkout that git log selects with args, newest first.
func (c *cache) log(checkout string, args ...string) ([]eventlog.Event, error) {
	out, err := c.Run(append([]string{"log", "--format=%H %ct%n%B%x00"}, args...)...)
	if err != nil {
		return nil, err
	}
	var evs []eventlog.Event
	for rec := range strings.SplitSeq(out, "\x00") {
		head, msg, _ := strings.Cut(strings.TrimSpace(rec), "\n")
		if head == "" {
			continue
		}
		id, date, _ := strings.Cut(head, " ")
		d, err := strconv.ParseInt(date, 10, 64)
		cs, err2 := eventlog.Parse(msg)
		if err := errors.Join(err, err2); err != nil {
			return nil, fmt.Errorf("event %s: %w", id, err)
		}
		evs = append(evs, eventlog.Event{ID: id, Checkout: checkout, Date: d, Changes: cs})
	}
	return evs, nil
}

// writeView sets the cache refs to the view and lists new conflict names.
func (c *cache) writeView(v eventlog.View) error {
	created, err := syncRefs(c.Repo, v.Values())
	for _, ref := range created {
		if _, ok := v.Names[ref]; ok {
			warn("new conflict branch %s", ref)
		}
	}
	return err
}

// revs lists the object values of evs as rev-list input lines with a prefix.
func revs(prefix string, evs []eventlog.Event) string {
	var b strings.Builder
	for _, ev := range evs {
		for _, ch := range ev.Changes {
			if eventlog.IsObject(ch.Value) {
				b.WriteString(prefix + ch.Value + "\n")
			}
		}
	}
	return b.String()
}

// refs returns the refs under refs/ outside refs/syncfolder/, and HEAD's target.
func refs(g git.Repo) (map[string]string, error) {
	out, err := g.Run("for-each-ref", "--format=%(refname) %(objectname)", "refs/")
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	for line := range strings.Lines(out) {
		ref, oid, _ := strings.Cut(strings.TrimSpace(line), " ")
		if !strings.HasPrefix(ref, "refs/syncfolder/") {
			m[ref] = oid
		}
	}
	if head, err := g.Run("symbolic-ref", "-q", "HEAD"); err == nil {
		m["HEAD"] = head
	}
	return m, nil
}

// syncRefs makes a repo's refs equal want (HEAD is never deleted), running
// extra update-ref commands in the same transaction; it returns the refs it created.
func syncRefs(g git.Repo, want map[string]string, extra ...string) ([]string, error) {
	cur, err := refs(g)
	if err != nil {
		return nil, err
	}
	cmds, created, symrefs := extra, []string(nil), map[string]string{}
	for ref, v := range want {
		if _, ok := cur[ref]; !ok {
			created = append(created, ref)
		}
		switch {
		case cur[ref] == v:
		case eventlog.IsObject(v):
			cmds = append(cmds, "update "+ref+" "+v)
		default:
			symrefs[ref] = v
		}
	}
	for ref := range cur {
		if _, ok := want[ref]; !ok && ref != "HEAD" {
			cmds = append(cmds, "delete "+ref)
		}
	}
	if len(cmds) > 0 {
		if _, err := g.Pipe(strings.Join(cmds, "\n")+"\n", "update-ref", "--stdin"); err != nil {
			return nil, err
		}
	}
	for ref, target := range symrefs {
		if _, err := g.Run("symbolic-ref", ref, target); err != nil {
			return nil, err
		}
	}
	return created, nil
}
