package eventlog

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"unicode"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/object"
)

// Ancestry reports whether commit a is an ancestor of or equal to commit b,
// peeling tags; it is false for any other object. Independent returns the
// values whose peeled commit no other one contains, in one call; values
// peeling to one commit stay together, so some value always stays.
type Ancestry interface {
	IsAncestor(a, b object.ID) bool
	Independent(values []object.ID) []object.ID
}

// Entry is one change in its event, the (event, ref) pair of the event log.
type Entry struct {
	*Event
	Change
	rank rank
}

// rank orders entries by date, but always above those they replace: if its clock
// was behind, an entry takes the highest of their ranks, one step up.
type rank struct {
	date int64
	step int
}

func (x rank) compare(y rank) int {
	return cmp.Or(cmp.Compare(x.date, y.date), cmp.Compare(x.step, y.step))
}

// RefView is one ref of the combined view; live[0] is the winner, shown as the
// ref unless merged, a value that includes the live entries parts, is set.
type RefView struct {
	candidates, live []Entry
	merged           Value
	parts            []Entry
}

// Live returns the live entries, winner first.
func (rv RefView) Live() []Entry { return rv.live }

// Merged returns the live entries that the shown value merges, if any.
func (rv RefView) Merged() []Entry { return rv.parts }

// Value returns the value shown as the ref.
func (rv RefView) Value() Value {
	if len(rv.parts) > 0 {
		return rv.merged
	}
	return rv.live[0].Value
}

// Conflict is a live entry that lost and is shown as the conflict ref
// ConflictRef. Clash is the shown name its ref clashes with, zero if it lost
// because pushes diverged.
type Conflict struct {
	Entry
	ConflictRef, Clash RefName
}

// Collision is a conflict ref that is not shown because it clashes with Kept.
type Collision struct {
	Conflict
	Kept RefName
}

// Hidden is a ref with live entries that is not shown under its name: it lost to
// the shown name Clash, or is a HEAD whose target is not shown.
type Hidden struct {
	RefView
	Clash RefName
}

// View is the combined view of all logs: each ref with live entries, shown or
// hidden, the conflict refs by name, and the conflict refs not shown.
type View struct {
	Refs      map[RefName]RefView
	Hidden    map[RefName]Hidden
	Conflicts map[RefName]Conflict
	Dropped   []Collision
}

// Ref returns the view of a ref, shown or hidden.
func (v View) Ref(name RefName) RefView {
	if rv, ok := v.Refs[name]; ok {
		return rv
	}
	return v.Hidden[name].RefView
}

// Clash returns the shown name that ref lost to because the names clash.
func (v View) Clash(ref RefName) (RefName, bool) {
	clash := v.Hidden[ref].Clash
	return clash, clash != RefName{}
}

// Merge shows ref, a shown one, at value, a merge of the live entries parts,
// instead of their conflict refs.
func (v *View) Merge(ref RefName, value Value, parts []Entry) {
	rv := v.Refs[ref]
	rv.merged, rv.parts = value, parts
	v.Refs[ref] = rv
	merged := func(c Conflict) bool {
		return c.Ref == ref && slices.ContainsFunc(parts, func(e Entry) bool { return e.ID == c.ID })
	}
	maps.DeleteFunc(v.Conflicts, func(_ RefName, c Conflict) bool { return merged(c) })
	v.Dropped = slices.DeleteFunc(v.Dropped, func(d Collision) bool { return merged(d.Conflict) })
}

// IsMerged reports whether a shown value merges diverged pushes.
func (v View) IsMerged() bool {
	for _, rv := range v.Refs {
		if len(rv.parts) > 0 {
			return true
		}
	}
	return false
}

// Mergeable reports whether the diverged pushes of ref may be merged: it is a
// shown branch, no push rewrote it on purpose, and no conflict ref of it hides
// another one, which would stay hidden without it.
func (v View) Mergeable(ref RefName) bool {
	live := v.Refs[ref].live
	return ref.IsBranch() && slices.ContainsFunc(live, func(e Entry) bool { return e.Value != live[0].Value }) &&
		!slices.ContainsFunc(live, func(e Entry) bool { return e.Rewrite }) &&
		!slices.ContainsFunc(v.Dropped, func(d Collision) bool { return v.Conflicts[d.Kept].Ref == ref })
}

// Revives reports whether merging live, entries of ref, would bring back an
// entry that a force push or a delete dropped, as only some of them build on
// it according to the logs. It also returns the dropped values, whose commits
// some may contain without the logs telling.
func Revives(events []Event, ref RefName, live []Entry) (bool, []Value) {
	changes := map[string]Change{}
	var dropped []string
	for _, ev := range events {
		for _, c := range ev.Changes {
			if c.Ref != ref {
				continue
			}
			changes[ev.ID] = c
			if c.Rewrite || c.Value.IsDelete() {
				dropped = append(dropped, c.Replaces...)
			}
		}
	}
	// reach returns ids and the entries they replace, directly or not.
	reach := func(ids []string, pastRewrites bool) map[string]bool {
		seen := map[string]bool{}
		for todo := slices.Clone(ids); len(todo) > 0; {
			id := todo[len(todo)-1]
			todo = todo[:len(todo)-1]
			if !seen[id] {
				seen[id] = true
				if c := changes[id]; pastRewrites || !c.Rewrite {
					todo = append(todo, c.Replaces...)
				}
			}
		}
		return seen
	}
	count := map[string]int{}
	for _, e := range live {
		for id := range reach([]string{e.ID}, false) {
			count[id]++
		}
	}
	var values []Value
	for id := range reach(dropped, true) {
		if n := count[id]; n > 0 && n < len(live) {
			return true, nil
		}
		if c, ok := changes[id]; ok {
			values = append(values, c.Value)
		}
	}
	return false, values
}

// isAncestor is a.IsAncestor for values; deletes and symbolic ref targets have no ancestry.
func isAncestor(a Ancestry, x, y Value) bool {
	xo, xok := x.OID()
	yo, yok := y.OID()
	return xok && yok && a.IsAncestor(xo, yo)
}

// contains reports whether value x includes value y.
func contains(a Ancestry, x, y Value) bool {
	if x == y {
		return true
	}
	return isAncestor(a, y, x)
}

// entryOrder is Combine's ordering: highest rank first, ties by checkout ID and event ID.
func entryOrder(x, y Entry) int {
	return cmp.Or(y.rank.compare(x.rank), strings.Compare(x.Checkout, y.Checkout), strings.Compare(x.ID, y.ID))
}

type refResult struct {
	ref RefName
	rv  RefView
}

// candidate is a name to show: a ref's winner (ref), or a loser's conflict
// ref. conflict is the entry's conflict ref, zero if invalid.
type candidate struct {
	name, conflict RefName
	entry          Entry
	rv             *RefView
	ref            bool
}

// EntryKey identifies one entry: the event and the ref it changes.
type EntryKey struct{ Event, Ref string }

// Replaced returns the entries some event replaces, each with the date of the
// earliest event that replaces it.
func Replaced(events []Event) map[EntryKey]int64 {
	replaced := map[EntryKey]int64{}
	for _, ev := range events {
		for _, c := range ev.Changes {
			for _, id := range c.Replaces {
				k := EntryKey{id, c.Ref.name}
				if date, ok := replaced[k]; !ok || ev.Date < date {
					replaced[k] = ev.Date
				}
			}
		}
	}
	return replaced
}

// ranker returns a function that ranks the entries of events.
func ranker(events []Event) func(EntryKey) rank {
	entries := map[EntryKey]Entry{}
	for i := range events {
		for _, c := range events[i].Changes {
			entries[EntryKey{events[i].ID, c.Ref.name}] = Entry{Event: &events[i], Change: c}
		}
	}
	ranks := map[EntryKey]rank{}
	var rankOf func(EntryKey) rank
	rankOf = func(k EntryKey) rank {
		if r, ok := ranks[k]; ok {
			return r
		}
		e, ok := entries[k]
		if !ok {
			return rank{} // Its log has not synced yet.
		}
		best := rank{date: e.Date}
		for _, id := range e.Replaces {
			r := rankOf(EntryKey{id, k.Ref})
			r.step++
			if r.compare(best) > 0 {
				best = r
			}
		}
		ranks[k] = best
		return best
	}
	return rankOf
}

// Combine computes the view of the events of all logs; it is a pure function
// of the event set, so neither event order nor change order matters. The
// highest ranked live entry wins, ties broken by checkout ID then event ID,
// which are assumed unique.
func Combine(events []Event, a Ancestry) View {
	replaced := Replaced(events)
	rankOf := ranker(events)

	groups := map[string][]Entry{}
	var order []string
	for i := range events {
		for _, c := range events[i].Changes {
			if c.Value.IsDelete() {
				continue
			}
			k := EntryKey{events[i].ID, c.Ref.name}
			if _, ok := replaced[k]; ok {
				continue
			}
			if _, ok := groups[c.Ref.name]; !ok {
				order = append(order, c.Ref.name)
			}
			groups[c.Ref.name] = append(groups[c.Ref.name], Entry{&events[i], c, rankOf(k)})
		}
	}

	var results []refResult
	for _, name := range order {
		rv := RefView{candidates: groups[name]}
		rv.live = liveEntries(a, rv.candidates)
		slices.SortFunc(rv.live, entryOrder)
		results = append(results, refResult{rv.live[0].Ref, rv})
	}

	var candidates []candidate
	for i := range results {
		res := &results[i]
		winner := res.rv.live[0]
		conflict, _ := winner.Ref.Conflict(winner.Checkout)
		candidates = append(candidates, candidate{res.ref, conflict, winner, &res.rv, true})
		for _, e := range res.rv.live[1:] {
			if e.Value == winner.Value || !res.ref.UnderRefs() {
				continue
			}
			if name, err := e.Ref.Conflict(e.Checkout); err == nil {
				candidates = append(candidates, candidate{name, name, e, &res.rv, false})
			}
		}
	}
	return settle(candidates)
}

// settle shows each name unless it clashes with one shown before; a ref that
// clashes is shown as its conflict ref instead, and a conflict ref that
// clashes is not shown.
func settle(candidates []candidate) View {
	slices.SortFunc(candidates, func(x, y candidate) int {
		if c := entryOrder(x.entry, y.entry); c != 0 {
			return c
		}
		if x.ref != y.ref {
			if x.ref {
				return -1
			}
			return 1
		}
		return strings.Compare(x.name.name, y.name.name)
	})

	v := View{Refs: map[RefName]RefView{}, Hidden: map[RefName]Hidden{}, Conflicts: map[RefName]Conflict{}}
	kept := keptNames{}
	for _, n := range candidates {
		c := Conflict{Entry: n.entry, ConflictRef: n.name}
		k, clashes := kept.clash(c.ConflictRef)
		if clashes && n.ref {
			c.Clash = k
			v.Hidden[n.name] = Hidden{*n.rv, k}
			if n.conflict != (RefName{}) {
				c.ConflictRef = n.conflict
				k, clashes = kept.clash(c.ConflictRef)
			}
		}
		switch {
		case clashes:
			v.Dropped = append(v.Dropped, Collision{c, k})
		case n.ref && c.Clash == (RefName{}):
			kept.add(c.ConflictRef)
			v.Refs[c.ConflictRef] = *n.rv
		default:
			kept.add(c.ConflictRef)
			v.Conflicts[c.ConflictRef] = c
		}
	}
	if head, ok := v.Refs[Head]; ok {
		if target, ok := head.live[0].Value.Ref(); ok {
			if _, shown := v.Refs[target]; !shown {
				delete(v.Refs, Head)
				v.Hidden[Head] = Hidden{RefView: head}
			}
		}
	}
	return v
}

// prefixInfo is one kept path prefix: its original casing, a kept name below
// it, and whether the prefix is itself a kept name.
type prefixInfo struct {
	original string
	ref      RefName
	leaf     bool
}

// keptNames maps the lower-cased path prefixes of kept names to their info.
type keptNames map[string]prefixInfo

// add records every lower-cased prefix of a kept name.
func (k keptNames) add(name RefName) {
	parts := strings.Split(name.name, "/")
	for i := range parts {
		lower := foldKey(strings.Join(parts[:i+1], "/"))
		original := strings.Join(parts[:i+1], "/")
		info, ok := k[lower]
		if !ok {
			info = prefixInfo{original: original, ref: name}
		}
		if i == len(parts)-1 {
			info.leaf = true
			info.ref = name
		}
		k[lower] = info
	}
}

// clash reports a kept name that shares a lower-cased prefix, or whose prefix
// entry has a different original casing.
func (k keptNames) clash(name RefName) (RefName, bool) {
	parts := strings.Split(name.name, "/")
	for i := range parts {
		lower := foldKey(strings.Join(parts[:i+1], "/"))
		info, ok := k[lower]
		if !ok {
			continue
		}
		if info.original != strings.Join(parts[:i+1], "/") {
			return info.ref, true
		}
		if i == len(parts)-1 || info.leaf {
			return info.ref, true
		}
	}
	return RefName{}, false
}

// Clashes reports whether Git can't store a and b together; a name clashes
// with itself.
func Clashes(a, b RefName) bool {
	k := keptNames{}
	k.add(a)
	_, ok := k.clash(b)
	return ok
}

// foldKey maps each rune to the smallest rune in its simple-fold orbit.
func foldKey(s string) string {
	var b strings.Builder
	for _, r := range s {
		min := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < min {
				min = f
			}
		}
		b.WriteRune(min)
	}
	return b.String()
}

// liveEntries returns the candidates no other candidate strictly contains,
// plus the rewrites, which are always live.
func liveEntries(a Ancestry, cs []Entry) []Entry {
	var values []object.ID
	for _, c := range cs {
		if oid, ok := c.Value.OID(); ok {
			values = append(values, oid)
		}
	}
	maximal := map[object.ID]bool{}
	for _, id := range a.Independent(values) {
		maximal[id] = true
	}
	var live []Entry
	for _, c := range cs {
		oid, ok := c.Value.OID()
		if c.Rewrite || !ok || maximal[oid] {
			live = append(live, c)
		}
	}
	return live
}

// Values maps each shown ref and conflict ref to its value.
func (v View) Values() map[RefName]Value {
	m := map[RefName]Value{}
	for ref, rv := range v.Refs {
		m[ref] = rv.Value()
	}
	for name, c := range v.Conflicts {
		m[name] = c.Value
	}
	return m
}

// PushTargets maps every name a push can target to the value Git must check:
// the shown names, and each ref that lost to a clash, shown as a conflict
// ref or not.
func (v View) PushTargets() map[RefName]Value {
	m := v.Values()
	for ref, h := range v.Hidden {
		if _, shown := m[ref]; !shown && h.Clash != (RefName{}) {
			m[ref] = h.live[0].Value
		}
	}
	return m
}

// Rewrite reports whether pushing value, a commit or a tag peeling to one, does
// not include the shown entry.
func (rv RefView) Rewrite(value Value, a Ancestry) bool {
	oid, ok := value.OID()
	// Mostly the value includes the entry, which one query tells.
	return len(rv.live) > 0 && ok && !contains(a, value, rv.Value()) && a.IsAncestor(oid, oid)
}

// Replaces returns the events whose entries a push of value replaces: every
// candidate except the other live entries value does not contain, and always
// those merged into the shown value and the pushing checkout's own entries,
// which it has seen.
func (rv RefView) Replaces(value Value, self string, a Ancestry) []string {
	in := func(entries []Entry, id string) bool {
		return slices.ContainsFunc(entries, func(e Entry) bool { return e.ID == id })
	}
	var ids []string
	for _, c := range rv.candidates {
		kept := c.Checkout != self && in(rv.live[1:], c.ID) && !in(rv.parts, c.ID) && !contains(a, value, c.Value)
		if !kept {
			ids = append(ids, c.ID)
		}
	}
	return ids
}
