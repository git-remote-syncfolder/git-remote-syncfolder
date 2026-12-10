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

// logsPrefix holds the cache's copy of each checkout's last complete log, by checkout ID.
const logsPrefix = "refs/syncfolder/logs/"

// cache is the private bare repo with the last complete log of each checkout
// and the combined view; it is locked while open.
type cache struct {
	git.Repo
	dir    string
	f      folder.Folder
	self   string
	format string
	quiet  bool
	lock   *os.File
}

// state is a refreshed cache: all accepted events, their view, the folder tip
// of the own log, whether this checkout was copied, and one line per advertised
// ref whose object has not synced yet.
type state struct {
	events  []eventlog.Event
	view    eventlog.View
	ownTip  string
	split   bool
	missing []string
}

// openCache locks the cache at dir, creating or resetting it to format.
// The cache always has the folder's format, so an existing one of another
// format is worthless.
func openCache(dir string, f folder.Folder, self, format string) (*cache, error) {
	l, err := lock(dir)
	if err != nil {
		return nil, err
	}
	c := &cache{Repo: git.Bare(dir), dir: dir, f: f, self: self, format: format, lock: l}
	own, err := c.Run("rev-parse", "--show-object-format")
	if err == nil && (format == "" || own == format) {
		if _, err := refs(c.Repo); err == nil {
			if err := c.migrate(); err != nil {
				l.Close()
				return nil, err
			}
			return c, nil
		}
	}
	if err := c.reset(format); err != nil {
		l.Close()
		return nil, err
	}
	return c, nil
}

// migrate moves the logs of an older version from refs/syncfolder/peers/;
// a log already under logsPrefix wins.
func (c *cache) migrate() error {
	out, err := c.Run("for-each-ref", "--format=%(refname:lstrip=3) %(objectname)", "refs/syncfolder/peers/")
	if err != nil || out == "" {
		return err
	}
	current, err := c.Run("for-each-ref", "--format=%(refname:lstrip=3)", logsPrefix)
	if err != nil {
		return err
	}
	var cmds strings.Builder
	for line := range strings.Lines(out) {
		id, tip, _ := strings.Cut(strings.TrimSpace(line), " ")
		if !slices.Contains(strings.Fields(current), id) {
			fmt.Fprintf(&cmds, "create %s%s %s\n", logsPrefix, id, tip)
		}
		fmt.Fprintf(&cmds, "delete refs/syncfolder/peers/%s %s\n", id, tip)
	}
	_, err = c.Pipe(cmds.String(), "update-ref", "--stdin")
	return err
}

// reset empties the cache and re-inits it in the given object format.
func (c *cache) reset(format string) error {
	if format != "" {
		c.format = format
	}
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
	out, _ := c.Run("for-each-ref", "--format=%(refname) %(objectname)", logsPrefix, "refs/syncfolder/self")
	for line := range strings.Lines(out) {
		ref, tip, _ := strings.Cut(strings.TrimSpace(line), " ")
		id := strings.TrimPrefix(ref, logsPrefix)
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
	if err := c.dropTmpRefs(); err != nil {
		return nil, err
	}
	format, err := c.f.Format()
	if err != nil {
		return nil, err
	}
	if format != "" {
		c.format = format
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
	logs, tips, err := c.cachedLogs()
	if err != nil {
		return nil, err
	}
	st := &state{}
	// An alternate to missing objects only makes git upload-pack fail.
	alternates := filepath.Join(c.dir, "objects", "info", "alternates")
	if _, err := os.Stat(c.f.Path("objects")); err == nil {
		if err := os.WriteFile(alternates, []byte(c.f.Path("objects")+"\n"), 0o666); err != nil {
			return nil, err
		}
	} else if err := os.Remove(alternates); err != nil && !errors.Is(err, os.ErrNotExist) {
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
	if st.view, err = c.combine(logs); err != nil {
		return nil, err
	}
	if err := c.writeView(st.view); err != nil {
		return nil, err
	}
	st.missing, err = c.missing(st.view)
	return st, err
}

// dropTmpRefs deletes the tmp refs a killed fetch left behind.
func (c *cache) dropTmpRefs() error {
	out, err := c.Run("for-each-ref", "--format=delete %(refname)", "refs/syncfolder/tmp/")
	if err != nil || out == "" {
		return err
	}
	_, err = c.Pipe(out+"\n", "update-ref", "--stdin")
	return err
}

// cachedLogs reads the cache's copies of the checkouts' logs: their events by
// checkout and their tips. It writes nothing.
func (c *cache) cachedLogs() (map[string][]eventlog.Event, map[string]string, error) {
	out, err := c.Run("for-each-ref", "--format=%(refname:lstrip=3) %(objectname)", logsPrefix)
	if err != nil {
		return nil, nil, err
	}
	logs, tips := map[string][]eventlog.Event{}, map[string]string{}
	for line := range strings.Lines(out) {
		id, tip, _ := strings.Cut(strings.TrimSpace(line), " ")
		tips[id] = tip
		if logs[id], err = c.log(id, tip); err != nil {
			warn("ignoring checkout %s with an unreadable log: %v", id, err)
		}
	}
	return logs, tips, nil
}

// combine computes the view of the logs; values the folder has not delivered
// yet keep their ref instead of reading as non-commits.
func (c *cache) combine(logs map[string][]eventlog.Event) (eventlog.View, error) {
	var events []eventlog.Event
	for _, evs := range logs {
		events = append(events, evs...)
	}
	return eventlog.Combine(events, newPresence(c.Repo))
}

// presence is ancestry over r that reports a value whose object is absent as a
// commit: a log may arrive before its objects, and a missing object must not
// hide the ref that names it.
type presence struct {
	eventlog.Ancestry
	r git.Repo
}

// newPresence returns ancestry over r that keeps values with missing objects.
func newPresence(r git.Repo) presence { return presence{git.NewAncestry(r), r} }

// Commits reports absent objects as commits.
func (p presence) Commits(ids []eventlog.OID) (map[eventlog.OID]bool, error) {
	commits, err := p.Ancestry.Commits(ids)
	if err != nil {
		return nil, err
	}
	var absent []eventlog.OID
	for _, id := range ids {
		if !commits[id] {
			absent = append(absent, id)
		}
	}
	if len(absent) == 0 {
		return commits, nil
	}
	var in strings.Builder
	for _, id := range absent {
		in.WriteString(id.String() + "\n")
	}
	out, err := p.r.Pipe(in.String(), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) != 2 || f[1] != "missing" {
			continue
		}
		id, err := eventlog.ParseOID(f[0], "")
		if err != nil {
			continue
		}
		commits[id] = true
	}
	return commits, nil
}

// missing returns, sorted, one line per ref the view advertises whose object
// the folder has not delivered yet.
func (c *cache) missing(v eventlog.View) ([]string, error) {
	targets := v.PushTargets()
	var in strings.Builder
	for _, value := range targets {
		if oid, ok := value.OID(); ok {
			in.WriteString(oid.String() + "\n")
		}
	}
	if in.Len() == 0 {
		return nil, nil
	}
	out, err := c.Pipe(in.String(), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	absent := map[string]bool{}
	for line := range strings.Lines(out) {
		if id, kind, _ := strings.Cut(strings.TrimSpace(line), " "); kind == "missing" {
			absent[id] = true
		}
	}
	var lines []string
	for ref, value := range targets {
		if oid, ok := value.OID(); ok && absent[oid.String()] {
			lines = append(lines, fmt.Sprintf("%s: the objects of %s have not synced yet; try again later",
				Sanitize(shortRef(ref.String())), abbrev(oid.String())))
		}
	}
	slices.Sort(lines)
	return lines, nil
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
	if _, err := c.Run("update-ref", logsPrefix+id, tip); err != nil {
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
	case self == "":
		_, err = c.Run("update-ref", "refs/syncfolder/self", own)
		return false, err
	default:
		selfOID, err := eventlog.ParseOID(self, c.format)
		if err != nil {
			return false, err
		}
		ownOID, err := eventlog.ParseOID(own, c.format)
		if err != nil {
			return false, err
		}
		if git.NewAncestry(c.Repo).IsAncestor(selfOID, ownOID) {
			_, err = c.Run("update-ref", "refs/syncfolder/self", own)
			return false, err
		}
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
		cs, err2 := eventlog.Parse(msg, c.format)
		if err := errors.Join(err, err2); err != nil {
			return nil, fmt.Errorf("event %s: %w", id, err)
		}
		evs = append(evs, eventlog.Event{ID: id, Checkout: checkout, Name: name, Date: d, Changes: cs})
	}
	return evs, nil
}

// writeView sets the cache refs to the view and reports newly diverged refs.
func (c *cache) writeView(v eventlog.View) error {
	for _, r := range v.Renamed {
		warn("%s clashes with %s; shown as %s", r.Name.String(), r.Kept.String(), r.Shown.String())
	}
	for _, d := range v.Dropped {
		warn("dropping ref %q: it collides with %q", d.Dropped.String(), d.Kept.String())
	}
	want := v.Values()
	created, err := syncRefs(c.Repo, want)
	if err != nil {
		created, err = syncRefsEach(c.Repo, want)
		if err != nil {
			return err
		}
	}
	head, hasHead, err := setHead(c.Repo, v)
	if err != nil {
		return err
	}
	for _, ig := range v.Ignored {
		if ig.Ref.IsHEAD() {
			if hasHead {
				warn("%s; using %s", ig.Reason, head.String())
			} else {
				warn("%s; no branch to use", ig.Reason)
			}
		} else {
			warn("ignoring %s: %s", ig.Ref.String(), ig.Reason)
		}
	}
	var diverged []eventlog.RefName
	for _, ref := range created {
		if e, ok := v.Names[ref]; ok {
			if _, shown := v.Refs[e.Ref]; shown && !slices.Contains(diverged, e.Ref) {
				diverged = append(diverged, e.Ref)
			}
		}
	}
	slices.SortFunc(diverged, func(x, y eventlog.RefName) int { return strings.Compare(x.String(), y.String()) })
	for _, ref := range diverged {
		c.diverged(v, ref)
	}
	return nil
}

// setHead points g's HEAD at the view HEAD if stored, else a stored branch;
// it never leaves HEAD dangling.
func setHead(g git.Repo, v eventlog.View) (eventlog.RefName, bool, error) {
	want := v.Values()
	cur, err := refs(g)
	if err != nil {
		return eventlog.RefName{}, false, err
	}
	if value, ok := want[eventlog.Head]; ok {
		if target, ok := value.Ref(); ok {
			if targetValue, ok := want[target]; ok && cur[target] == targetValue {
				if _, err := g.Run("symbolic-ref", "HEAD", target.String()); err != nil {
					return eventlog.RefName{}, false, err
				}
				return target, true, nil
			}
		}
	}
	var branches []eventlog.RefName
	for ref, rv := range v.Refs {
		if ref.IsBranch() && cur[ref] == rv.Live()[0].Value {
			branches = append(branches, ref)
		}
	}
	target, ok := pickHead(branches, eventlog.RefName{})
	if !ok {
		return eventlog.RefName{}, false, nil
	}
	if _, err := g.Run("symbolic-ref", "HEAD", target.String()); err != nil {
		return eventlog.RefName{}, false, err
	}
	return target, true, nil
}

// pickHead returns prefer if present, else main, else the first in name order.
func pickHead(branches []eventlog.RefName, prefer eventlog.RefName) (eventlog.RefName, bool) {
	if len(branches) == 0 {
		return eventlog.RefName{}, false
	}
	branches = slices.Clone(branches)
	slices.SortFunc(branches, func(x, y eventlog.RefName) int { return strings.Compare(x.String(), y.String()) })
	if prefer.String() != "" && slices.Contains(branches, prefer) {
		return prefer, true
	}
	for _, ref := range branches {
		if ref.String() == "refs/heads/main" {
			return ref, true
		}
	}
	return branches[0], true
}

// diverged prints one block for a ref whose conflict names just appeared: the
// winner and each entry that actually has a conflict name. Only sessions with a
// persistent cache report it, so anonymous ones (no checkout) stay silent; quiet
// sessions skip it too.
func (c *cache) diverged(v eventlog.View, ref eventlog.RefName) {
	if c.quiet || c.self == "" {
		return
	}
	type line struct{ shown, id, date, name string }
	short := Sanitize(shortRef(ref.String()))
	live := v.Refs[ref].Live()
	var lines []line
	var yourPush string
	for i, e := range live {
		shown := short
		if i > 0 {
			name, err := e.Ref.Conflict(e.Checkout)
			if err != nil {
				continue
			}
			if _, ok := v.Names[name]; !ok {
				continue // same value as the winner, no conflict name
			}
			shown = Sanitize(shortRef(e.Ref.String()) + "-" + e.Checkout)
			if e.Checkout == c.self {
				yourPush = shown
			}
		}
		name := e.Name
		if name == "" {
			name = e.Checkout
		}
		if e.Checkout == c.self {
			name += " (this checkout)"
		}
		lines = append(lines, line{shown, abbrev(e.Value.String()), time.Unix(e.Date, 0).Format("2006-01-02 15:04"), Sanitize(name)})
	}
	var b strings.Builder
	fmt.Fprintf(&b, "git-remote-syncfolder: %s diverged; the newest push wins\n", short)
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", l.shown, l.id, l.date, l.name)
	}
	tw.Flush()
	if yourPush != "" {
		fmt.Fprintf(&b, "your push of %s is now %s\n", short, yourPush)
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
			if oid, ok := ch.Value.OID(); ok {
				b.WriteString(prefix + oid.String() + "\n")
			}
		}
	}
	return b.String()
}

// syncRefsEach applies want one ref at a time, skipping refs that cannot be
// stored, so one bad name cannot block the rest.
func syncRefsEach(g git.Repo, want map[eventlog.RefName]eventlog.Value) ([]eventlog.RefName, error) {
	cur, err := refs(g)
	if err != nil {
		return nil, err
	}
	for ref := range cur {
		if _, ok := want[ref]; !ok && !ref.IsHEAD() {
			if _, err := g.Run("update-ref", "-d", ref.String()); err != nil {
				warn("cannot delete ref %q: %v", ref.String(), err)
			}
		}
	}
	var created []eventlog.RefName
	for ref, v := range want {
		if cur[ref] == v {
			continue
		}
		var err error
		if v.IsObject() {
			_, err = g.Run("update-ref", ref.String(), v.String())
		} else if target, ok := v.Ref(); ok {
			_, err = g.Run("symbolic-ref", ref.String(), target.String())
		}
		if err != nil {
			warn("cannot store ref %q: %v", ref.String(), err)
			continue
		}
		if _, ok := cur[ref]; !ok {
			created = append(created, ref)
		}
	}
	return created, nil
}

// refs returns the refs under refs/ outside refs/syncfolder/, and HEAD's target.
func refs(g git.Repo) (map[eventlog.RefName]eventlog.Value, error) {
	out, err := g.Run("for-each-ref", "--format=%(refname) %(objectname)", "refs/")
	if err != nil {
		return nil, err
	}
	m := map[eventlog.RefName]eventlog.Value{}
	for line := range strings.Lines(out) {
		ref, oid, _ := strings.Cut(strings.TrimSpace(line), " ")
		if eventlog.IsReservedRef(ref) {
			continue
		}
		name, err := eventlog.ParseRef(ref)
		if err != nil {
			return nil, err
		}
		value, err := eventlog.ParseValue(oid, "")
		if err != nil {
			return nil, err
		}
		m[name] = value
	}
	if head, err := g.Run("symbolic-ref", "-q", "HEAD"); err == nil {
		value, err := eventlog.ParseValue(head, "")
		if err != nil {
			return nil, err
		}
		m[eventlog.Head] = value
	}
	return m, nil
}

// syncRefs makes a repo's refs equal want (HEAD is never deleted), running
// extra update-ref commands in the same transaction; it returns the refs it created.
func syncRefs(g git.Repo, want map[eventlog.RefName]eventlog.Value, extra ...string) ([]eventlog.RefName, error) {
	cur, err := refs(g)
	if err != nil {
		return nil, err
	}
	var deletes, updates []string
	created, symrefs := []eventlog.RefName(nil), map[eventlog.RefName]eventlog.RefName{}
	for ref, v := range want {
		if _, ok := cur[ref]; !ok {
			created = append(created, ref)
		}
		switch {
		case cur[ref] == v:
		case v.IsObject():
			updates = append(updates, "update "+ref.String()+" "+v.String())
		default:
			if target, ok := v.Ref(); ok {
				symrefs[ref] = target
			}
		}
	}
	for ref := range cur {
		if _, ok := want[ref]; !ok && !ref.IsHEAD() {
			deletes = append(deletes, "delete "+ref.String())
		}
	}
	// A ref cannot be both deleted and recreated under the same prefix in one
	// transaction, so delete first; everything else stays in one transaction.
	if len(deletes) > 0 {
		if _, err := g.Pipe(strings.Join(deletes, "\n")+"\n", "update-ref", "--stdin"); err != nil {
			return nil, err
		}
	}
	cmds := append(extra, updates...)
	if len(cmds) > 0 {
		if _, err := g.Pipe(strings.Join(cmds, "\n")+"\n", "update-ref", "--stdin"); err != nil {
			return nil, err
		}
	}
	for ref, target := range symrefs {
		if _, err := g.Run("symbolic-ref", ref.String(), target.String()); err != nil {
			return nil, err
		}
	}
	return created, nil
}
