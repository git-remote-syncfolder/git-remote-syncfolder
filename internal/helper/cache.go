package helper

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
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

// packLimit is Git's default gc.autoPackLimit: a fetch that leaves the cache
// with more packs rolls them into a geometric series.
const packLimit = 50

// cache is the private bare repo with the last complete log of each checkout
// and the combined view; it is locked while open.
type cache struct {
	git.Repo
	stderr io.Writer // where warnings and the conflict block go; nil is os.Stderr
	dir    string
	f      folder.Folder
	self   string
	format string
	quiet  bool
	merge  bool   // merge diverged pushes in the view
	pushed string // the log commit of this session's push, the last push from then on
	lock   *os.File
}

// logCandidate is a fetched changed log until acceptAll decides it.
type logCandidate struct {
	id  string
	tip string
	evs []eventlog.Event
}

// state is a refreshed cache: all accepted events, their view, the folder tip
// of the own log, the checkouts kept at their accepted log because Git cannot
// read the folder's, and, by ref, a line for each push target whose object has
// not synced yet.
type state struct {
	events     []eventlog.Event
	view       eventlog.View
	ownTip     string
	unreadable []string
	missing    map[eventlog.RefName]string
}

// lostHint follows the refs whose objects have not synced yet: if a machine is
// lost before its pack uploads, the message only clears after a repair.
const lostHint = "if this persists once the sync tool is up to date, the objects are gone from the folder: " +
	"push from a checkout that has them, or restore their packs from the sync tool's version history"

// incomplete reports the refs whose objects have not synced yet among those a
// fetch advertises, or with forPush those Git checks a push against.
func (st *state) incomplete(forPush bool) error {
	targets := st.view.Values()
	if forPush {
		targets = st.view.PushTargets()
	}
	var lines []string
	for ref := range targets {
		if line, ok := st.missing[ref]; ok {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return nil
	}
	slices.Sort(lines)
	return errors.New(strings.Join(append(lines, lostHint), "\n"))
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
			return c, nil
		}
	}
	if err := c.reset(format); err != nil {
		l.Close()
		return nil, err
	}
	return c, nil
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

// warn prints a warning of the cache's session.
func (c *cache) warn(format string, a ...any) { warnTo(c.stderr, format, a...) }

// cacheRefs are the cache's own refs: the logs by checkout ID, the own last
// log, and tmp refs a killed fetch left behind.
type cacheRefs struct {
	logs map[string]string
	self string
	tmp  []string
}

// ownRefs reads the cache's refs under refs/syncfolder/ in one call.
func (c *cache) ownRefs() (cacheRefs, error) {
	out, err := c.Run("for-each-ref", "--format=%(refname) %(objectname)", "refs/syncfolder/")
	if err != nil {
		return cacheRefs{}, err
	}
	r := cacheRefs{logs: map[string]string{}}
	for line := range strings.Lines(out) {
		ref, tip, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch {
		case strings.HasPrefix(ref, logsPrefix):
			r.logs[strings.TrimPrefix(ref, logsPrefix)] = tip
		case ref == "refs/syncfolder/self":
			r.self = tip
		case strings.HasPrefix(ref, "refs/syncfolder/tmp/"):
			r.tmp = append(r.tmp, ref)
		}
	}
	return r, nil
}

// stale reports whether the folder's logs no longer contain the cache's, so
// the folder was replaced and the cache's refs may name objects that are gone;
// an incomplete folder log is not stale. folder maps each checkout ID to its
// log tip in the folder, unreadable those whose tip Git could not read: they
// tell nothing.
func (c *cache) stale(own cacheRefs, folder map[string]string, unreadable map[string]error) bool {
	tips := maps.Clone(own.logs)
	if own.self != "" {
		tips[c.self] = own.self
	}
	for id, tip := range tips {
		if id == c.self {
			// A copy may have replaced the own log (see checkSelf); only a missing repo is stale.
			if _, err := os.Stat(c.f.Path(id + ".git")); err != nil {
				return true
			}
			continue
		}
		if unreadable[id] == nil && folder[id] != tip && c.replaced(id, tip, folder[id]) {
			return true
		}
	}
	return false
}

// replaced reports whether the folder's log of checkout id, at folderTip, is
// known not to contain tip, the log the cache accepted. A log whose commits
// have not all synced yet is not replaced: a checkout combines the packs of
// its push records, so some may be missing for a while.
func (c *cache) replaced(id, tip, folderTip string) bool {
	if folderTip == "" {
		// Without a folder log, only a copy in the folder's own repo counts:
		// the cache's own copy would always be found.
		_, err := c.f.Repo(id).Run("cat-file", "-e", tip+"^{commit}")
		return err != nil
	}
	r := c.withCache(id)
	if _, err := r.Run("rev-list", "--quiet", folderTip); err != nil {
		return false
	}
	_, err := r.Run("merge-base", "--is-ancestor", tip, folderTip)
	return err != nil
}

// withCache returns the folder's repo of checkout id with the cache's copy of
// its accepted log.
func (c *cache) withCache(id string) git.Repo {
	return c.f.Repo(id).With("GIT_ALTERNATE_OBJECT_DIRECTORIES=" + filepath.Join(c.dir, "objects"))
}

// refresh takes each changed peer log whose unreplaced entries' objects are
// present, then computes and writes the combined view. A root without a version
// folder is new or gone, so its cache is forgotten: the next push starts fresh.
func (c *cache) refresh() (*state, error) {
	format := c.f.Format()
	if format != "" {
		c.format = format
	}
	own, err := c.ownRefs()
	if err != nil {
		return nil, err
	}
	ids, err := c.f.IDs()
	if err != nil {
		return nil, err
	}
	folderTips, tipErrs := map[string]string{}, map[string]error{}
	for _, id := range ids {
		folderTips[id], tipErrs[id] = c.f.Repo(id).Run("for-each-ref", "--format=%(objectname)", "refs/syncfolder/log")
	}
	// Before the reset below drops the last push, and whatever has synced yet.
	self := cmp.Or(c.pushed, own.self)
	if tip, exists := folderTips[c.self]; exists && tipErrs[c.self] == nil {
		if err := c.checkSelf(self, tip); err != nil {
			return nil, err
		}
	}
	if format == "" || c.stale(own, folderTips, tipErrs) {
		objFormat, err := c.Run("rev-parse", "--show-object-format")
		if err != nil {
			return nil, err
		}
		if err := c.reset(objFormat); err != nil {
			return nil, err
		}
		own = cacheRefs{}
	}
	if err := c.dropRefs(own.tmp); err != nil {
		return nil, err
	}
	logs, tips := c.parseLogs(own.logs)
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
	// Fetch every changed log first, then decide them together, so logs that
	// replace each other's entries do not have to arrive in one order.
	var candidates []logCandidate
	var tmp []string
	for _, id := range ids {
		tip, err := folderTips[id], tipErrs[id]
		if id == c.self {
			st.ownTip = tip
		}
		if err == nil && tip != "" && tip != tips[id] {
			var evs []eventlog.Event
			var got string
			if got, evs, err = c.fetchLog(id); err == nil {
				candidates = append(candidates, logCandidate{id, got, evs})
				if id == c.self {
					// The log may have changed since the first check.
					if err := c.checkSelf(self, got); err != nil {
						return nil, err
					}
					if _, err := c.Run("update-ref", "refs/syncfolder/self", got); err != nil {
						return nil, err
					}
				}
			}
			tmp = append(tmp, "refs/syncfolder/tmp/"+id)
		}
		if err != nil {
			if id == c.self && own.self != self {
				// The cache does not know the last push, so a copy could go unnoticed later.
				return nil, errCopied
			}
			if tips[id] != "" {
				st.unreadable = append(st.unreadable, id)
			}
			c.warn("keeping the earlier state of checkout %s: %v", eventlog.ShortID(id), err)
		}
	}
	defer c.dropRefs(tmp)
	if c.self != "" && len(candidates) > 0 {
		c.rollUp()
	}
	accepted, err := c.acceptAll(logs, candidates)
	if err != nil {
		return nil, err
	}
	for _, cand := range candidates {
		if evs, ok := accepted[cand.id]; ok {
			if _, err := c.Run("update-ref", logsPrefix+cand.id, cand.tip); err != nil {
				return nil, err
			}
			logs[cand.id] = evs
			tips[cand.id] = cand.tip
		}
	}
	for _, evs := range logs {
		st.events = append(st.events, evs...)
	}
	st.view = c.combine(logs)
	if st.missing, err = c.missing(st.view); err != nil {
		return nil, err
	}
	c.automerge(&st.view, st.events)
	return st, c.writeView(st.view)
}

// Each fetched log can add a pack. Repack only the cache's own objects.
func (c *cache) rollUp() {
	packs, err := fs.Glob(os.DirFS(c.dir), "objects/pack/*.pack")
	if err != nil || len(packs) <= packLimit {
		return
	}
	if err := folder.Repack(c.Repo); err != nil {
		c.warn("repacking the cache failed: %v", err)
	}
}

// dropRefs deletes refs, such as the tmp refs a killed fetch left behind.
func (c *cache) dropRefs(refs []string) error {
	if len(refs) == 0 {
		return nil
	}
	_, err := c.Pipe("delete "+strings.Join(refs, "\ndelete ")+"\n", "update-ref", "--stdin")
	return err
}

// cachedLogs reads the cache's copies of the checkouts' logs: their events by
// checkout and their tips. It writes nothing.
func (c *cache) cachedLogs() (map[string][]eventlog.Event, map[string]string, error) {
	own, err := c.ownRefs()
	if err != nil {
		return nil, nil, err
	}
	logs, tips := c.parseLogs(own.logs)
	return logs, tips, nil
}

// parseLogs parses the cached logs with the given tips by checkout ID; it
// returns their events and a copy of the tips.
func (c *cache) parseLogs(tips map[string]string) (map[string][]eventlog.Event, map[string]string) {
	logs := map[string][]eventlog.Event{}
	for id, tip := range tips {
		var err error
		if logs[id], err = c.log(id, tip); err != nil {
			c.warn("ignoring checkout %s with an unreadable log: %v", eventlog.ShortID(id), err)
		}
	}
	copied := map[string]string{}
	maps.Copy(copied, tips)
	return logs, copied
}

// combine computes the view of the logs.
func (c *cache) combine(logs map[string][]eventlog.Event) eventlog.View {
	var events []eventlog.Event
	for _, evs := range logs {
		events = append(events, evs...)
	}
	return eventlog.Combine(events, git.NewAncestry(c.Repo))
}

// missing returns, by ref, a line for each push target of the view whose
// object the folder has not delivered yet.
func (c *cache) missing(v eventlog.View) (map[eventlog.RefName]string, error) {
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
	lines := map[eventlog.RefName]string{}
	for ref, value := range targets {
		if oid, ok := value.OID(); ok && absent[oid.String()] {
			lines[ref] = missingLine(ref, oid.String())
		}
	}
	return lines, nil
}

// fetchLog fetches the folder's log of checkout id and parses it. fetch-pack
// leaves the cache's dangling refs alone, which a fetch would validate.
func (c *cache) fetchLog(id string) (tip string, evs []eventlog.Event, err error) {
	out, err := c.Run("-c", "fetch.unpackLimit=1", "fetch-pack", "-q", "--no-progress", c.f.Path(id+".git"), "refs/syncfolder/log")
	if err != nil {
		return "", nil, err
	}
	for line := range strings.Lines(out) {
		fields := strings.Fields(line)
		switch {
		case len(fields) == 2 && fields[1] == "refs/syncfolder/log":
			tip = fields[0]
		case len(fields) == 2 && fields[0] == "keep":
			// fetch-pack kept its pack for a caller that updates refs; we do.
			keep := filepath.Join(c.dir, "objects", "pack", "pack-"+fields[1]+".keep")
			if err := os.Remove(keep); err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", nil, err
			}
		}
	}
	if tip == "" {
		return "", nil, fmt.Errorf("checkout %s has no log", eventlog.ShortID(id))
	}
	if _, err := c.Run("update-ref", "refs/syncfolder/tmp/"+id, tip); err != nil {
		return "", nil, err
	}
	evs, err = c.log(id, tip)
	return tip, evs, err
}

// acceptAll decides the fetched logs together as a greatest fixpoint: a tried
// log drops if it lacks objects of entries that no accepted or still-tried log
// replaces. A dropped log keeps its earlier accepted version.
func (c *cache) acceptAll(logs map[string][]eventlog.Event, candidates []logCandidate) (map[string][]eventlog.Event, error) {
	// Only values not accepted before need their objects; the repair handles
	// accepted ones that went missing.
	var known []eventlog.Event
	for _, evs := range logs {
		known = append(known, evs...)
	}
	old := kept(known)
	have, err := present(c.Repo, old)
	if err != nil {
		return nil, err
	}
	tried := map[string][]eventlog.Event{}
	for _, cand := range candidates {
		tried[cand.id] = cand.evs
	}
	for len(tried) > 0 {
		effective := make(map[string][]eventlog.Event, len(logs)+len(tried))
		maps.Copy(effective, logs)
		maps.Copy(effective, tried)
		var events []eventlog.Event
		for _, evs := range effective {
			events = append(events, evs...)
		}
		replaced := eventlog.Replaced(events)
		var dropped []string
		for id, evs := range tried {
			fresh := slices.DeleteFunc(unreplaced(evs, replaced), func(id string) bool {
				_, found := slices.BinarySearch(old, id)
				return found
			})
			in := asLines(fresh) + negated(have)
			if _, err := c.Pipe(in, "rev-list", "--objects", "--quiet", "--stdin"); err != nil {
				c.warn("keeping the earlier state of checkout %s: objects not (yet) complete: %v", eventlog.ShortID(id), err)
				dropped = append(dropped, id)
			}
		}
		if len(dropped) == 0 {
			break
		}
		for _, id := range dropped {
			delete(tried, id)
		}
	}
	return tried, nil
}

// eachEntry calls visit for every change with its replacement date, if any.
func eachEntry(evs []eventlog.Event, replaced map[eventlog.EntryKey]int64, visit func(eventlog.Change, int64, bool)) {
	for _, ev := range evs {
		for _, ch := range ev.Changes {
			date, isReplaced := replaced[eventlog.EntryKey{Event: ev.ID, Ref: ch.Ref.String()}]
			visit(ch, date, isReplaced)
		}
	}
}

// unreplaced returns the distinct object values of evs' unreplaced entries.
func unreplaced(evs []eventlog.Event, replaced map[eventlog.EntryKey]int64) []string {
	var values []string
	eachEntry(evs, replaced, func(ch eventlog.Change, _ int64, isReplaced bool) {
		if !isReplaced {
			if oid, ok := ch.Value.OID(); ok {
				values = append(values, oid.String())
			}
		}
	})
	return slices.Compact(slices.Sorted(slices.Values(values)))
}

// errCopied reports that another copy of this checkout pushed under its ID.
var errCopied = errors.New("this checkout was copied: its log in the folder does not descend from its last push")

// checkSelf returns errCopied unless the own log at tip contains self, this
// checkout's last push: only this checkout writes its log, so another copy did.
func (c *cache) checkSelf(self, tip string) error {
	if self == "" || self == tip {
		return nil
	}
	if _, err := c.withCache(c.self).Run("merge-base", "--is-ancestor", self, tip); err != nil {
		return errCopied
	}
	return nil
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
	for _, line := range viewWarnings(v) {
		c.warn("%s", line)
	}
	want := v.Values()
	g := c.withMerges()
	created, stored, err := storeRefs(g, want, c.stderr)
	if err != nil {
		return err
	}
	if !v.IsMerged() && !leftover(stored, want) {
		if err := os.RemoveAll(c.merges()); err != nil {
			return err
		}
	}
	head, hasHead, err := setHead(c.Repo, v, stored)
	if err != nil {
		return err
	}
	if why := headWhy(v); why != "" {
		if hasHead {
			c.warn("%s; using %s", why, head.String())
		} else {
			c.warn("%s; no branch to use", why)
		}
	}
	var diverged []eventlog.RefName
	for _, ref := range created {
		if c, ok := v.Conflicts[ref]; ok {
			if _, shown := v.Refs[c.Ref]; shown && !slices.Contains(diverged, c.Ref) {
				diverged = append(diverged, c.Ref)
			}
		}
	}
	slices.SortFunc(diverged, func(x, y eventlog.RefName) int { return strings.Compare(x.String(), y.String()) })
	for _, ref := range diverged {
		c.diverged(v, ref)
	}
	return nil
}

// leftover reports whether stored holds a value that want does not, because
// the ref could not be updated.
func leftover(stored, want map[eventlog.RefName]eventlog.Value) bool {
	for ref, v := range stored {
		if v.IsObject() && v != want[ref] {
			return true
		}
	}
	return false
}

// setHead points g's HEAD at the view HEAD if cur, g's refs, holds its
// target, else at a branch cur holds; without one, HEAD keeps its old target.
func setHead(g git.Repo, v eventlog.View, cur map[eventlog.RefName]eventlog.Value) (eventlog.RefName, bool, error) {
	want := v.Values()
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
		if ref.IsBranch() && cur[ref] == rv.Value() {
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

// diverged prints one block for a ref whose conflict refs just appeared:
// the winner and each entry shown as a conflict ref. Only sessions with a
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
			if c, ok := v.Conflicts[name]; !ok || c.ID != e.ID {
				continue // same value as the winner, merged, or the name went to another entry
			}
			shown = Sanitize(shortRef(name.String()))
			if e.Checkout == c.self {
				yourPush = shown
			}
		}
		name := cmp.Or(e.Name, eventlog.ShortID(e.Checkout))
		if e.Checkout == c.self {
			name += " (this checkout)"
		}
		lines = append(lines, line{shown, abbrev(e.Value.String()), time.Unix(e.Date, 0).Format("2006-01-02 15:04"), Sanitize(name)})
	}
	var b strings.Builder
	fmt.Fprintf(&b, "git-remote-syncfolder: %s diverged; the push listed first wins\n", short)
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", l.shown, l.id, l.date, l.name)
	}
	tw.Flush()
	if parts := v.Refs[ref].Merged(); len(parts) > 0 {
		fmt.Fprintf(&b, "%s %s\n", short, Sanitize(mergesWhy(parts)))
	}
	if yourPush != "" {
		fmt.Fprintf(&b, "your push of %s is now %s\n", short, yourPush)
	}
	fmt.Fprint(orStderr(c.stderr), b.String())
}

// shortRef drops the refs/heads/ prefix so branches read like Git shows them;
// other refs (e.g. tags) stay full.
func shortRef(ref string) string {
	return strings.TrimPrefix(ref, "refs/heads/")
}

// missingLine reports the objects of ref's value as not synced yet.
func missingLine(ref eventlog.RefName, oid string) string {
	return fmt.Sprintf("%s: the objects of %s have not synced yet; try again later",
		Sanitize(shortRef(ref.String())), abbrev(oid))
}

// abbrev shortens an object id to its first seven characters.
func abbrev(oid string) string {
	if len(oid) > 7 {
		return oid[:7]
	}
	return oid
}

// revs lists the object values of evs as rev-list input lines.
func revs(evs []eventlog.Event) string {
	var b strings.Builder
	for _, ev := range evs {
		for _, ch := range ev.Changes {
			if oid, ok := ch.Value.OID(); ok {
				b.WriteString(oid.String() + "\n")
			}
		}
	}
	return b.String()
}

// kept returns the distinct object values of entries in evs that no event in
// evs replaces: the values whose objects, with everything they reach, the
// store must keep. GC may delete the objects of replaced entries. Accepting a
// log, writing a push, the repair and the fetch hint rely on this definition.
func kept(evs []eventlog.Event) []string {
	return unreplaced(evs, eventlog.Replaced(evs))
}

// negated lists ids as rev-list input lines that exclude them.
func negated(ids []string) string {
	var b strings.Builder
	for _, id := range ids {
		b.WriteString("^" + id + "\n")
	}
	return b.String()
}

// storeRefs applies want at once, or, if that fails, one ref at a time.
func storeRefs(g git.Repo, want map[eventlog.RefName]eventlog.Value, stderr io.Writer) ([]eventlog.RefName, map[eventlog.RefName]eventlog.Value, error) {
	created, stored, err := syncRefs(g, want)
	if err != nil {
		return syncRefsEach(g, want, stderr)
	}
	return created, stored, nil
}

// syncRefsEach applies want one ref at a time, skipping refs that cannot be
// stored, so one bad name cannot block the rest. Like syncRefs, it returns the
// refs it created and the object values now stored.
func syncRefsEach(g git.Repo, want map[eventlog.RefName]eventlog.Value, stderr io.Writer) ([]eventlog.RefName, map[eventlog.RefName]eventlog.Value, error) {
	cur, err := refs(g)
	if err != nil {
		return nil, nil, err
	}
	stored := maps.Clone(cur)
	for ref := range cur {
		if _, ok := want[ref]; !ok && !ref.IsHEAD() {
			if _, err := g.Run("update-ref", "-d", ref.String()); err != nil {
				warnTo(stderr, "cannot delete ref %q: %v", ref.String(), err)
			} else {
				delete(stored, ref)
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
			warnTo(stderr, "cannot store ref %q: %v", ref.String(), err)
			continue
		}
		// refs reports a symbolic ref as its target's object, never as want.
		if v.IsObject() {
			stored[ref] = v
		} else {
			delete(stored, ref)
		}
		if _, ok := cur[ref]; !ok {
			created = append(created, ref)
		}
	}
	return created, stored, nil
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

// syncRefs makes a repo's refs equal want (HEAD is never deleted); it returns
// the refs it created and the object values now stored, as refs would read them.
func syncRefs(g git.Repo, want map[eventlog.RefName]eventlog.Value) ([]eventlog.RefName, map[eventlog.RefName]eventlog.Value, error) {
	cur, err := refs(g)
	if err != nil {
		return nil, nil, err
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
			return nil, nil, err
		}
	}
	if len(updates) > 0 {
		if _, err := g.Pipe(strings.Join(updates, "\n")+"\n", "update-ref", "--stdin"); err != nil {
			return nil, nil, err
		}
	}
	for ref, target := range symrefs {
		if _, err := g.Run("symbolic-ref", ref.String(), target.String()); err != nil {
			return nil, nil, err
		}
	}
	// refs reports a symbolic ref as its target's object, never as want.
	stored := map[eventlog.RefName]eventlog.Value{}
	for ref, v := range want {
		if v.IsObject() {
			stored[ref] = v
		}
	}
	return created, stored, nil
}
