package eventlog

import (
	"cmp"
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
}

// RefView is one ref of the combined view; live[0] is the winner, shown as the ref.
type RefView struct{ candidates, live []Entry }

// Live returns the live entries, winner first.
func (rv RefView) Live() []Entry { return rv.live }

// Collision is a ref dropped because it cannot coexist with Kept.
type Collision struct {
	Dropped, Kept RefName
	Value         Value
	view          RefView
}

// Rename is a ref shown as Shown because it clashes with Kept.
type Rename struct {
	Name, Kept, Shown RefName
	Value             Value
	view              RefView
}

// Ignored is a ref value a server could not hold, with the reason it is hidden.
type Ignored struct {
	Ref    RefName
	Reason string
	view   RefView
}

// View is the combined view of all logs: each ref, the conflict names of the
// live entries not shown, the refs renamed on a name clash, the ones dropped
// when even the renamed name clashes, and the values a server could not hold.
type View struct {
	Refs    map[RefName]RefView
	Names   map[RefName]Entry
	Renamed []Rename
	Dropped []Collision
	Ignored []Ignored
}

// Ref returns the view of a shown ref, of its renamed, dropped or original
// name, or of a HEAD that is not shown.
func (v View) Ref(name RefName) RefView {
	if rv, ok := v.Refs[name]; ok {
		return rv
	}
	for _, ig := range v.Ignored {
		if ig.Ref == name {
			return ig.view
		}
	}
	for _, r := range v.Renamed {
		if r.Name == name {
			return r.view
		}
	}
	for _, c := range v.Dropped {
		if c.Dropped == name {
			return c.view
		}
	}
	return RefView{}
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

// entryOrder is Combine's ordering: newest first, ties by checkout ID and event ID.
func entryOrder(x, y Entry) int {
	return cmp.Or(cmp.Compare(y.Date, x.Date), strings.Compare(x.Checkout, y.Checkout), strings.Compare(x.ID, y.ID))
}

type refResult struct {
	ref RefName
	rv  RefView
}

type candidate struct {
	name  RefName
	entry Entry
	rv    *RefView
	ref   bool
}

// impossible reports why c is a value a server could not hold, or "".
func impossible(c Change) string {
	if _, symref := c.Value.Ref(); c.Ref.IsHEAD() && !symref {
		return "HEAD holds an object, not a branch"
	}
	return ""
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

// Combine computes the view of the events of all logs; it is a pure function
// of the event set, so neither event order nor change order matters. The
// newest live entry wins, ties broken by checkout ID then event ID, which are
// assumed unique.
func Combine(events []Event, a Ancestry) View {
	replaced := Replaced(events)

	groups := map[string][]Entry{}
	var order []string
	ignored := map[RefName]string{}
	for i := range events {
		for _, c := range events[i].Changes {
			if c.Value.IsDelete() {
				continue
			}
			if _, ok := replaced[EntryKey{events[i].ID, c.Ref.name}]; ok {
				continue
			}
			if reason := impossible(c); reason != "" {
				if _, ok := ignored[c.Ref]; !ok {
					ignored[c.Ref] = reason
				}
				continue
			}
			if _, ok := groups[c.Ref.name]; !ok {
				order = append(order, c.Ref.name)
			}
			groups[c.Ref.name] = append(groups[c.Ref.name], Entry{&events[i], c})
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
		candidates = append(candidates, candidate{res.ref, res.rv.live[0], &res.rv, true})
		for _, e := range res.rv.live[1:] {
			if e.Value == res.rv.live[0].Value || !res.ref.UnderRefs() {
				continue
			}
			if name, err := e.Ref.Conflict(e.Checkout); err == nil {
				candidates = append(candidates, candidate{name, e, &res.rv, false})
			}
		}
	}
	v := settle(candidates)
	for ref, reason := range ignored {
		if len(v.Ref(ref).Live()) > 0 {
			continue
		}
		v.Ignored = append(v.Ignored, Ignored{Ref: ref, Reason: reason})
	}
	slices.SortFunc(v.Ignored, func(x, y Ignored) int { return strings.Compare(x.Ref.name, y.Ref.name) })
	return v
}

// settle keeps each name unless it clashes, renames it once, and drops it if
// the renamed name still clashes.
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

	v := View{Refs: map[RefName]RefView{}, Names: map[RefName]Entry{}}
	kept := keptNames{}
	for _, n := range candidates {
		parts := strings.Split(n.name.name, "/")
		if clash, ok := kept.clash(parts); ok {
			shown, err := renamedName(n.name, n.entry.Checkout)
			if err == nil {
				shownParts := strings.Split(shown.name, "/")
				if _, ok := kept.clash(shownParts); !ok {
					kept.add(shown, shownParts)
					v.Names[shown] = n.entry
					v.Renamed = append(v.Renamed, Rename{n.name, clash, shown, n.entry.Value, *n.rv})
					continue
				}
			}
			v.Dropped = append(v.Dropped, Collision{n.name, clash, n.entry.Value, *n.rv})
			continue
		}
		kept.add(n.name, parts)
		if n.ref {
			v.Refs[n.name] = *n.rv
		} else {
			v.Names[n.name] = n.entry
		}
	}
	if head, ok := v.Refs[Head]; ok {
		if target, ok := head.live[0].Value.Ref(); ok {
			if _, shown := v.Refs[target]; !shown {
				delete(v.Refs, Head)
				v.Ignored = append(v.Ignored, Ignored{Head, "HEAD points to " + target.String() + ", which is not shown", head})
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
func (k keptNames) add(name RefName, parts []string) {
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
func (k keptNames) clash(parts []string) (RefName, bool) {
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
	k.add(a, strings.Split(a.name, "/"))
	_, ok := k.clash(strings.Split(b.name, "/"))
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

// renamedName appends id to the first component after refs/<namespace>/.
func renamedName(name RefName, id string) (RefName, error) {
	parts := strings.Split(name.name, "/")
	switch {
	case len(parts) >= 3:
		parts[2] += "-" + id
	case len(parts) == 2:
		parts[1] += "-" + id
	}
	return ParseRef(strings.Join(parts, "/"))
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

// Values maps each ref and conflict name of the view to its value.
func (v View) Values() map[RefName]Value {
	m := map[RefName]Value{}
	for ref, rv := range v.Refs {
		m[ref] = rv.live[0].Value
	}
	for name, e := range v.Names {
		m[name] = e.Value
	}
	return m
}

// PushTargets maps every name a push can target to the value Git must check:
// shown refs and conflict names, renamed originals, and dropped names.
func (v View) PushTargets() map[RefName]Value {
	m := v.Values()
	for _, r := range v.Renamed {
		if _, ok := m[r.Name]; !ok {
			m[r.Name] = r.Value
		}
	}
	for _, c := range v.Dropped {
		if _, ok := m[c.Dropped]; !ok {
			m[c.Dropped] = c.Value
		}
	}
	return m
}

// Rewrite reports whether pushing value, a commit or a tag peeling to one, does
// not include the shown entry.
func (rv RefView) Rewrite(value Value, a Ancestry) bool {
	oid, ok := value.OID()
	return len(rv.live) > 0 && ok && a.IsAncestor(oid, oid) && !contains(a, value, rv.live[0].Value)
}

// Replaces returns the events whose entries a push of value replaces: every
// candidate except the other live entries value does not contain, and always
// the pushing checkout's own entries, which it has seen.
func (rv RefView) Replaces(value Value, self string, a Ancestry) []string {
	var ids []string
	for _, c := range rv.candidates {
		kept := c.Checkout != self && slices.ContainsFunc(rv.live[1:], func(l Entry) bool { return l.ID == c.ID }) && !contains(a, value, c.Value)
		if !kept {
			ids = append(ids, c.ID)
		}
	}
	return ids
}
