package helper

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/eventlog"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/folder"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
)

// cache is the private bare repo with the last-good peer logs and the
// combined view; it is locked while open.
type cache struct {
	git.Repo
	dir   string
	f     folder.Folder
	self  string
	quiet bool
	lock  *os.File
}

// state is a refreshed cache: all accepted events, their view, the folder tip
// of the own log, and whether this checkout was copied.
type state struct {
	events []eventlog.Event
	view   eventlog.View
	ownTip string
	split  bool
}

// openCache locks the cache at dir, creating or resetting it to format.
// The cache always has the folder's format, so an existing one of another
// format is worthless.
func openCache(dir string, f folder.Folder, self, format string) (*cache, error) {
	l, err := lock(dir)
	if err != nil {
		return nil, err
	}
	c := &cache{Repo: git.Bare(dir), dir: dir, f: f, self: self, lock: l}
	own, err := c.Run("rev-parse", "--show-object-format")
	if err == nil && (format == "" || own == format) {
		return c, nil
	}
	if err := c.reset(format); err != nil {
		l.Close()
		return nil, err
	}
	return c, nil
}

// reset empties the cache and re-inits it in the given object format.
func (c *cache) reset(format string) error {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(c.dir, e.Name())); err != nil {
			return err
		}
	}
	args := []string{"init", "-q", "--bare", "--template="}
	if format != "" {
		args = append(args, "--object-format="+format)
	}
	_, err = c.Run(args...)
	return err
}

// stale reports whether the folder lacks a log the cache holds, so the folder
// was replaced and the cache's refs may name objects that are gone.
func (c *cache) stale() bool {
	out, _ := c.Run("for-each-ref", "--format=%(refname) %(objectname)", "refs/syncfolder/peers/", "refs/syncfolder/self")
	for line := range strings.Lines(out) {
		ref, tip, _ := strings.Cut(strings.TrimSpace(line), " ")
		id := strings.TrimPrefix(ref, "refs/syncfolder/peers/")
		if ref == "refs/syncfolder/self" {
			id = c.self
		}
		if id == c.self {
			// A copy may have replaced the own log (see checkSelf); only a missing repo is stale.
			if _, err := os.Stat(c.f.Path(id + ".git")); err != nil {
				return true
			}
			continue
		}
		if _, err := c.f.Repo(id).Run("cat-file", "-e", tip+"^{commit}"); err != nil {
			return true
		}
	}
	return false
}

// refresh takes each changed peer log whose objects are all present, then
// computes and writes the combined view. A folder without a marker is new or
// was gone, so its cache is forgotten: the next push starts from scratch.
func (c *cache) refresh() (*state, error) {
	format, err := c.f.Format()
	if err != nil {
		return nil, err
	}
	if format == "" || c.stale() {
		own, err := c.Run("rev-parse", "--show-object-format")
		if err != nil {
			return nil, err
		}
		if err := c.reset(own); err != nil {
			return nil, err
		}
	}
	ids, err := c.f.IDs()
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
	st := &state{}
	alternates := filepath.Join(c.dir, "objects", "info", "alternates")
	if err := os.WriteFile(alternates, []byte(c.f.Path("objects")+"\n"), 0o666); err != nil {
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
		}
	}
	if st.split, err = c.checkSelf(tips[c.self]); err != nil {
		return nil, err
	}
	for _, evs := range logs {
		st.events = append(st.events, evs...)
	}
	st.view = eventlog.Combine(st.events, git.NewAncestry(c.Repo))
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
	out, err := c.Run(append([]string{"log", "--format=%H %ct %an%n%B%x00"}, args...)...)
	if err != nil {
		return nil, err
	}
	var evs []eventlog.Event
	for rec := range strings.SplitSeq(out, "\x00") {
		head, msg, _ := strings.Cut(strings.TrimSpace(rec), "\n")
		if head == "" {
			continue
		}
		id, rest, _ := strings.Cut(head, " ")
		date, name, _ := strings.Cut(rest, " ")
		if name == "git-remote-syncfolder" {
			name = ""
		}
		d, err := strconv.ParseInt(date, 10, 64)
		cs, err2 := eventlog.Parse(msg)
		if err := errors.Join(err, err2); err != nil {
			return nil, fmt.Errorf("event %s: %w", id, err)
		}
		evs = append(evs, eventlog.Event{ID: id, Checkout: checkout, Name: name, Date: d, Changes: cs})
	}
	return evs, nil
}

// writeView sets the cache refs to the view and reports newly diverged refs.
func (c *cache) writeView(v eventlog.View) error {
	created, err := syncRefs(c.Repo, v.Values())
	var diverged []string
	for _, ref := range created {
		if e, ok := v.Names[ref]; ok && !slices.Contains(diverged, e.Ref) {
			diverged = append(diverged, e.Ref)
		}
	}
	for _, ref := range slices.Sorted(slices.Values(diverged)) {
		c.diverged(v, ref)
	}
	return err
}

// diverged prints one block for a ref whose conflict names just appeared: the
// winner and each entry that actually has a conflict name. Only sessions with a
// persistent cache report it, so anonymous ones (no checkout) stay silent; quiet
// sessions skip it too.
func (c *cache) diverged(v eventlog.View, ref string) {
	if c.quiet || c.self == "" {
		return
	}
	type line struct{ shown, id, date, name string }
	live := v.Refs[ref].Live()
	var lines []line
	var losers []string
	for i, e := range live {
		shown := shortRef(ref)
		if i > 0 {
			if _, ok := v.Names[ref+"-"+e.Checkout]; !ok {
				continue // same value as the winner, no conflict name
			}
			shown = shortRef(ref) + "-" + e.Checkout
			losers = append(losers, shown)
		}
		name := e.Name
		if name == "" {
			name = e.Checkout
		}
		if e.Checkout == c.self {
			name += " (this checkout)"
		}
		lines = append(lines, line{shown, abbrev(e.Value), time.Unix(e.Date, 0).Format("2006-01-02 15:04"), name})
	}
	var b strings.Builder
	fmt.Fprintf(&b, "git-remote-syncfolder: %s diverged; the newest push wins\n", shortRef(ref))
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", l.shown, l.id, l.date, l.name)
	}
	tw.Flush()
	if slices.Contains(losers, shortRef(ref)+"-"+c.self) {
		fmt.Fprintf(&b, "your push of %s is now %s\n", shortRef(ref), shortRef(ref)+"-"+c.self)
	}
	fmt.Fprint(stderr, b.String())
}

// shortRef drops the refs/heads/ prefix so branches read like Git shows them;
// other refs (e.g. tags) stay full.
func shortRef(ref string) string {
	return strings.TrimPrefix(ref, "refs/heads/")
}

// abbrev shortens an object id to its first seven characters.
func abbrev(oid string) string {
	if len(oid) > 7 {
		return oid[:7]
	}
	return oid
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
