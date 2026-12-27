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
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/object"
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
	opened *repoRefs                   // the refs openCache read, until the first refresh
	parsed map[logTip][]eventlog.Event // the logs read in this session
}

// logTip is the state of a checkout's log, which never changes.
type logTip struct{ checkout, tip string }

// logCandidate is a fetched changed log until acceptAll decides it.
type logCandidate struct {
	id  string
	evs []eventlog.Event
}

// state is a refreshed cache: all accepted events, their view, the folder tip
// of the own log, the checkouts kept at their accepted log because Git cannot
// read the folder's, the kept values whose object the folder lacks, sorted, and,
// by ref, a line for each push target among them.
type state struct {
	events     []eventlog.Event
	view       eventlog.View
	ownTip     string
	unreadable []string
	gone       []string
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
// format is worthless, as is one without logs.
func openCache(dir string, f folder.Folder, self, format string) (*cache, error) {
	l, err := lock(dir)
	if err != nil {
		return nil, err
	}
	c := &cache{Repo: git.Bare(dir), dir: dir, f: f, self: self, format: format, lock: l}
	r, err := refs(c.Repo)
	if own := r.format(); err != nil || own == "" || format != "" && own != format {
		if err := c.reset(format); err != nil {
			l.Close()
			return nil, err
		}
		r = repoRefs{}
	}
	c.opened = &r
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

// stale reports whether the folder's logs no longer contain the cache's, so
// the folder was replaced and the cache's refs may name objects that are gone;
// an incomplete folder log is not stale. folder maps each checkout ID to its
// log tip in the folder, unreadable those whose tip Git could not read: they
// tell nothing.
func (c *cache) stale(own repoRefs, folder map[string]string, unreadable map[string]error) bool {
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
	if _, err := r.Run("merge-base", "--is-ancestor", tip, folderTip); err == nil {
		return false
	}
	_, err := r.Run("rev-list", "--quiet", folderTip)
	return err == nil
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
	own, err := c.refs()
	if err != nil {
		return nil, err
	}
	ids, err := c.f.IDs()
	if err != nil {
		return nil, err
	}
	folderTips, tipErrs := map[string]string{}, map[string]error{}
	for _, id := range ids {
		folderTips[id], tipErrs[id] = c.folderTip(id)
	}
	// Before the reset below drops the last push, and whatever has synced yet.
	self := cmp.Or(c.pushed, own.self)
	if tip, exists := folderTips[c.self]; exists && tipErrs[c.self] == nil {
		if err := c.checkSelf(self, tip); err != nil {
			return nil, err
		}
	}
	if format == "" || c.stale(own, folderTips, tipErrs) {
		if err := c.reset(c.format); err != nil {
			return nil, err
		}
		own = repoRefs{}
	}
	if err := c.dropRefs(own.tmp); err != nil {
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
	// keep leaves checkout id at its accepted log.
	keep := func(id string, err error) error {
		if id == c.self && own.self != self {
			// The cache does not know the last push, so a copy could go unnoticed later.
			return errCopied
		}
		if own.logs[id] != "" {
			st.unreadable = append(st.unreadable, id)
		}
		c.warn("keeping the earlier state of checkout %s: %v", eventlog.ShortID(id), err)
		return nil
	}
	// Fetch every changed log first, then decide them together, so logs that
	// replace each other's entries do not have to arrive in one order.
	fetched := map[string]string{}
	for _, id := range ids {
		tip, err := folderTips[id], tipErrs[id]
		if id == c.self {
			st.ownTip = tip
		}
		if err == nil && tip != "" && tip != own.logs[id] {
			if tip, err = c.fetchLog(id); err == nil && id == c.self {
				// Remember the own log at once, whatever happens to the others.
				if _, err = c.log(id, tip, nil); err == nil {
					// The log may have changed since the first check.
					if err := c.checkSelf(self, tip); err != nil {
						return nil, err
					}
					if _, err := c.Run("update-ref", "refs/syncfolder/self", tip); err != nil {
						return nil, err
					}
				}
			}
			if err == nil {
				fetched[id] = tip
			}
		}
		if err != nil {
			if err := keep(id, err); err != nil {
				return nil, err
			}
		}
	}
	commits := c.read(own.logs, fetched)
	logs := c.parseLogs(own.logs, commits)
	var candidates []logCandidate
	for _, id := range ids {
		tip, ok := fetched[id]
		if !ok {
			continue
		}
		evs, err := c.log(id, tip, commits)
		if err == nil {
			candidates = append(candidates, logCandidate{id, evs})
		} else if err := keep(id, err); err != nil {
			return nil, err
		}
	}
	if c.self != "" && len(candidates) > 0 {
		c.rollUp()
	}
	accepted, err := c.acceptAll(logs, candidates)
	if err != nil {
		return nil, err
	}
	var updates strings.Builder
	for id := range accepted {
		updates.WriteString("update " + logsPrefix + id + " " + fetched[id] + "\n")
	}
	if updates.Len() > 0 {
		if _, err := c.Pipe(updates.String(), "update-ref", "--stdin"); err != nil {
			return nil, err
		}
	}
	maps.Copy(logs, accepted)
	st.events = allEvents(logs)
	st.view = eventlog.Combine(st.events, git.NewAncestry(c.Repo))
	if st.gone, err = absent(c.Repo, kept(st.events)); err != nil {
		return nil, err
	}
	st.missing = missing(st.view, st.gone)
	c.automerge(st)
	return st, c.writeView(st.view, own.view)
}

// folderTip returns the tip of checkout id's log in the folder. It needs Git only
// if the ref's file, which is never packed, names no object, and for the own log,
// as a push must stop if Git cannot read that.
func (c *cache) folderTip(id string) (string, error) {
	if id != c.self {
		b, _ := os.ReadFile(c.f.Path(id+".git", "refs", "syncfolder", "log"))
		line, whole := strings.CutSuffix(string(b), "\n")
		if tip, err := object.Parse(line, c.format); whole && err == nil && !tip.IsNull() {
			return tip.String(), nil
		}
	}
	return c.f.Repo(id).Run("for-each-ref", "--format=%(objectname)", "refs/syncfolder/log")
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

// dropRefs deletes refs.
func (c *cache) dropRefs(refs []string) error {
	if len(refs) == 0 {
		return nil
	}
	_, err := c.Pipe("delete "+strings.Join(refs, "\ndelete ")+"\n", "update-ref", "--stdin")
	return err
}

// read reads the commits of the logs with the given tips by checkout ID that
// the session has not parsed yet. If one is damaged, it returns nil, and log
// reads each log on its own.
func (c *cache) read(logs ...map[string]string) map[string]logCommit {
	var unread []string
	for _, tips := range logs {
		for id, tip := range tips {
			if _, ok := c.parsed[logTip{id, tip}]; !ok {
				unread = append(unread, tip)
			}
		}
	}
	commits, _ := c.commits(unread)
	return commits
}

// parseLogs parses the cached logs with the given tips by checkout ID from
// commits.
func (c *cache) parseLogs(tips map[string]string, commits map[string]logCommit) map[string][]eventlog.Event {
	logs := map[string][]eventlog.Event{}
	for id, tip := range tips {
		var err error
		if logs[id], err = c.log(id, tip, commits); err != nil {
			c.warn("ignoring checkout %s with an unreadable log: %v", eventlog.ShortID(id), err)
		}
	}
	return logs
}

// allEvents returns the events of all logs, in no particular order.
func allEvents(logs map[string][]eventlog.Event) []eventlog.Event {
	return slices.Concat(slices.Collect(maps.Values(logs))...)
}

// missing returns, by ref, a line for each push target of the view that is in
// gone, the sorted values whose object the folder has not delivered yet.
func missing(v eventlog.View, gone []string) map[eventlog.RefName]string {
	lines := map[eventlog.RefName]string{}
	for ref, value := range v.PushTargets() {
		if oid, ok := value.OID(); ok {
			if _, lost := slices.BinarySearch(gone, oid.String()); lost {
				lines[ref] = missingLine(ref, oid.String())
			}
		}
	}
	return lines
}

// fetchLog fetches the folder's log of checkout id and returns its tip, which
// needs no ref: the cache drops no objects. fetch-pack leaves the cache's
// dangling refs alone, which a fetch would validate.
func (c *cache) fetchLog(id string) (tip string, err error) {
	out, err := c.Run("-c", "fetch.unpackLimit=1", "fetch-pack", "-q", "--no-progress", c.f.Path(id+".git"), "refs/syncfolder/log")
	if err != nil {
		return "", err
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
				return "", err
			}
		}
	}
	if tip == "" {
		return "", fmt.Errorf("checkout %s has no log", eventlog.ShortID(id))
	}
	return tip, nil
}

// acceptAll decides the fetched logs together as a greatest fixpoint: a tried
// log drops if it lacks objects of entries that no accepted or still-tried log
// replaces. A dropped log keeps its earlier accepted version.
func (c *cache) acceptAll(logs map[string][]eventlog.Event, candidates []logCandidate) (map[string][]eventlog.Event, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	// Only values not accepted before need their objects; the repair handles
	// accepted ones that went missing.
	old := kept(allEvents(logs))
	have, err := present(c.Repo, old)
	if err != nil {
		return nil, err
	}
	walk := func(values []string) error {
		_, err := c.Pipe(asLines(values)+negated(have), "rev-list", "--objects", "--quiet", "--stdin")
		return err
	}
	tried := map[string][]eventlog.Event{}
	for _, cand := range candidates {
		tried[cand.id] = cand.evs
	}
	for len(tried) > 0 {
		effective := maps.Clone(logs)
		maps.Copy(effective, tried)
		replaced := eventlog.Replaced(allEvents(effective))
		fresh := map[string][]string{}
		for id, evs := range tried {
			fresh[id] = slices.DeleteFunc(unreplaced(evs, replaced), func(id string) bool {
				_, found := slices.BinarySearch(old, id)
				return found
			})
		}
		// Mostly all are complete, which one walk tells.
		if len(tried) > 1 && walk(slices.Concat(slices.Collect(maps.Values(fresh))...)) == nil {
			break
		}
		var dropped []string
		for id, values := range fresh {
			if err := walk(values); err != nil {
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

// logCommit is a commit of a push log, unparsed.
type logCommit struct {
	name, date, msg string
	parents         []string
}

// commits reads the log commits that tips reach, by ID, with one git log.
func (c *cache) commits(tips []string) (map[string]logCommit, error) {
	if len(tips) == 0 {
		return nil, nil // Git would read HEAD.
	}
	out, err := c.Pipe(asLines(tips), "log", "--stdin", "--format=%H %ct %an%n%P%n%B%x00")
	if err != nil {
		return nil, err
	}
	commits := map[string]logCommit{}
	for rec := range strings.SplitSeq(out, "\x00") {
		head, rest, _ := strings.Cut(strings.TrimSpace(rec), "\n")
		id, head, _ := strings.Cut(head, " ")
		date, name, _ := strings.Cut(head, " ")
		parents, msg, _ := strings.Cut(rest, "\n")
		if id != "" {
			commits[id] = logCommit{name, date, msg, strings.Fields(parents)}
		}
	}
	return commits, nil
}

// log parses the events of checkout's log at tip, newest first, from commits,
// or if nil, from Git; it does so once in a session.
func (c *cache) log(checkout, tip string, commits map[string]logCommit) ([]eventlog.Event, error) {
	if evs, ok := c.parsed[logTip{checkout, tip}]; ok {
		return evs, nil
	}
	if commits == nil {
		var err error
		if commits, err = c.commits([]string{tip}); err != nil {
			return nil, err
		}
	}
	var evs []eventlog.Event
	seen := map[string]bool{}
	for todo := []string{tip}; len(todo) > 0; {
		id := todo[0]
		todo = todo[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		commit, ok := commits[id]
		if !ok {
			return nil, fmt.Errorf("event %s: not a commit", id)
		}
		todo = append(todo, commit.parents...)
		d, err := strconv.ParseInt(commit.date, 10, 64)
		cs, err2 := eventlog.Parse(commit.msg, c.format)
		if err := errors.Join(err, err2); err != nil {
			return nil, fmt.Errorf("event %s: %w", id, err)
		}
		evs = append(evs, eventlog.Event{ID: id, Checkout: checkout, Name: commit.name, Date: d, Changes: cs})
	}
	if c.parsed == nil {
		c.parsed = map[logTip][]eventlog.Event{}
	}
	c.parsed[logTip{checkout, tip}] = evs
	return evs, nil
}

// writeView sets the cache refs from before to the view and reports newly
// diverged refs.
func (c *cache) writeView(v eventlog.View, before map[eventlog.RefName]eventlog.Value) error {
	for _, line := range viewWarnings(v) {
		c.warn("%s", line)
	}
	want := v.Values()
	g := c.withMerges()
	created, stored, err := storeRefs(g, before, want, c.stderr)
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

// setHead points g's HEAD at the view HEAD if cur, g's refs and HEAD, holds its
// target, else at a branch cur holds; without one, HEAD keeps its old target.
func setHead(g git.Repo, v eventlog.View, cur map[eventlog.RefName]eventlog.Value) (eventlog.RefName, bool, error) {
	point := func(target eventlog.RefName) (eventlog.RefName, bool, error) {
		if now, ok := cur[eventlog.Head].Ref(); !ok || now != target {
			if _, err := g.Run("symbolic-ref", "HEAD", target.String()); err != nil {
				return eventlog.RefName{}, false, err
			}
		}
		return target, true, nil
	}
	want := v.Values()
	if value, ok := want[eventlog.Head]; ok {
		if target, ok := value.Ref(); ok {
			if targetValue, ok := want[target]; ok && cur[target] == targetValue {
				return point(target)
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
	return point(target)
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

// storeRefs turns a repo's refs from before into want, all at once or, if that
// fails, one at a time, so one bad name cannot block the rest. It leaves HEAD to
// setHead, and returns the refs it created and the values now stored.
func storeRefs(g git.Repo, before, want map[eventlog.RefName]eventlog.Value, stderr io.Writer) (created []eventlog.RefName, stored map[eventlog.RefName]eventlog.Value, err error) {
	apply := func(names ...eventlog.RefName) error {
		var in strings.Builder
		for _, ref := range names {
			if v, ok := want[ref]; ok {
				in.WriteString("update " + ref.String() + " " + v.String() + "\n")
			} else {
				in.WriteString("delete " + ref.String() + "\n")
			}
		}
		_, err := g.Pipe(in.String(), "update-ref", "--stdin")
		return err
	}
	// Deletes go first, as one transaction cannot replace a by a/b.
	deletes, updates := refChanges(before, want)
	if len(deletes) > 0 {
		err = apply(deletes...)
	}
	if err == nil && len(updates) > 0 {
		err = apply(updates...)
	}
	stored = maps.Clone(want)
	delete(stored, eventlog.Head)
	if head, ok := before[eventlog.Head]; ok {
		stored[eventlog.Head] = head
	}
	if err != nil {
		// A failed transaction may have changed some refs.
		cur, err := refs(g)
		if err != nil {
			return nil, nil, err
		}
		deletes, updates = refChanges(cur.view, want)
		for _, ref := range slices.Concat(deletes, updates) {
			if err := apply(ref); err != nil {
				verb := "delete"
				if _, ok := want[ref]; ok {
					verb = "store"
				}
				warnTo(stderr, "cannot %s ref %q: %v", verb, ref.String(), err)
			}
		}
		if cur, err = refs(g); err != nil {
			return nil, nil, err
		}
		stored = cur.view
	}
	for ref := range stored {
		if _, ok := before[ref]; !ok {
			created = append(created, ref)
		}
	}
	return created, stored, nil
}

// refChanges returns the refs besides HEAD to delete from cur, and those to
// update, to make it equal want.
func refChanges(cur, want map[eventlog.RefName]eventlog.Value) (deletes, updates []eventlog.RefName) {
	for ref := range cur {
		if _, ok := want[ref]; !ok && !ref.IsHEAD() {
			deletes = append(deletes, ref)
		}
	}
	for ref, v := range want {
		if v != cur[ref] && !ref.IsHEAD() {
			updates = append(updates, ref)
		}
	}
	return deletes, updates
}

// repoRefs are a repo's refs: those outside refs/syncfolder/ with HEAD's target,
// if that exists, and the cache's own ones: the logs by checkout ID, the own last
// log, and tmp refs that an older version left behind.
type repoRefs struct {
	view map[eventlog.RefName]eventlog.Value
	logs map[string]string
	self string
	tmp  []string
}

// format returns the object format of the logs, or "" without one.
func (r repoRefs) format() string {
	for _, tip := range r.logs {
		return object.Format(tip)
	}
	return object.Format(r.self)
}

// refs reads all refs of g.
func refs(g git.Repo) (repoRefs, error) {
	out, err := g.Run("for-each-ref", "--format=%(refname) %(objectname)%(HEAD)", "refs/")
	if err != nil {
		return repoRefs{}, err
	}
	r := repoRefs{view: map[eventlog.RefName]eventlog.Value{}, logs: map[string]string{}}
	for line := range strings.Lines(out) {
		ref, oid, _ := strings.Cut(strings.TrimSpace(line), " ")
		oid, isHead := strings.CutSuffix(oid, "*")
		switch {
		case strings.HasPrefix(ref, logsPrefix):
			r.logs[strings.TrimPrefix(ref, logsPrefix)] = oid
		case ref == "refs/syncfolder/self":
			r.self = oid
		case strings.HasPrefix(ref, "refs/syncfolder/tmp/"):
			r.tmp = append(r.tmp, ref)
		}
		if eventlog.IsReservedRef(ref) {
			continue
		}
		name, err := eventlog.ParseRef(ref)
		if err != nil {
			return repoRefs{}, err
		}
		if r.view[name], err = eventlog.ParseValue(oid, ""); err != nil {
			return repoRefs{}, err
		}
		if isHead {
			if r.view[eventlog.Head], err = eventlog.ParseValue(ref, ""); err != nil {
				return repoRefs{}, err
			}
		}
	}
	return r, nil
}

// refs reads the cache's refs, or takes them from openCache.
func (c *cache) refs() (repoRefs, error) {
	if r := c.opened; r != nil {
		c.opened = nil
		return *r, nil
	}
	return refs(c.Repo)
}
