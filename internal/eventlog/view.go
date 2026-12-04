package eventlog

import (
	"cmp"
	"slices"
	"strings"
)

// Ancestry reports whether commit a is an ancestor of or equal to commit b,
// peeling tags; it is false for any other object.
type Ancestry interface{ IsAncestor(a, b string) bool }

// Entry is one change in its event, the (event, ref) pair of the event log.
type Entry struct {
	*Event
	Change
}

// RefView is one ref of the combined view; live[0] is the winner, shown as the ref.
type RefView struct{ candidates, live []Entry }

// Live returns the live entries, winner first.
func (rv RefView) Live() []Entry { return rv.live }

// View is the combined view of all logs: each ref, and the conflict names of
// the live entries not shown.
type View struct {
	Refs  map[string]RefView
	Names map[string]Entry
}

// isAncestor is a.IsAncestor for values; deletes and symbolic ref targets have no ancestry.
func isAncestor(a Ancestry, x, y string) bool {
	return IsObject(x) && IsObject(y) && a.IsAncestor(x, y)
}

// contains reports whether value x includes value y.
func contains(a Ancestry, x, y string) bool { return x == y || isAncestor(a, y, x) }

// Combine computes the view of the events of all logs; every checkout agrees
// on it: the newest live entry wins, ties broken by checkout ID.
func Combine(events []Event, a Ancestry) View {
	type key struct{ event, ref string }
	replaced := map[key]bool{}
	for _, ev := range events {
		for _, c := range ev.Changes {
			for _, id := range c.Replaces {
				replaced[key{id, c.Ref}] = true
			}
		}
	}
	v := View{Refs: map[string]RefView{}, Names: map[string]Entry{}}
	for i := range events {
		for _, c := range events[i].Changes {
			if c.Value != "-" && !replaced[key{events[i].ID, c.Ref}] {
				rv := v.Refs[c.Ref]
				rv.candidates = append(rv.candidates, Entry{&events[i], c})
				v.Refs[c.Ref] = rv
			}
		}
	}
	for ref, rv := range v.Refs {
		for _, c := range rv.candidates {
			if c.Rewrite || !slices.ContainsFunc(rv.candidates, func(d Entry) bool {
				return contains(a, d.Value, c.Value) && !contains(a, c.Value, d.Value)
			}) {
				rv.live = append(rv.live, c)
			}
		}
		slices.SortFunc(rv.live, func(x, y Entry) int {
			return cmp.Or(cmp.Compare(y.Date, x.Date), strings.Compare(x.Checkout, y.Checkout))
		})
		for _, e := range rv.live[1:] {
			if e.Value != rv.live[0].Value && strings.HasPrefix(ref, "refs/") {
				v.Names[ref+"-"+e.Checkout] = e
			}
		}
		v.Refs[ref] = rv
	}
	return v
}

// Values maps each ref and conflict name of the view to its value.
func (v View) Values() map[string]string {
	m := map[string]string{}
	for ref, rv := range v.Refs {
		m[ref] = rv.live[0].Value
	}
	for name, e := range v.Names {
		m[name] = e.Value
	}
	return m
}

// Rewrite reports whether pushing value, a commit or a tag peeling to one, does
// not include the shown entry.
func (rv RefView) Rewrite(value string, a Ancestry) bool {
	return len(rv.live) > 0 && isAncestor(a, value, value) && !contains(a, value, rv.live[0].Value)
}

// Replaces returns the events whose entries a push of value replaces: every
// candidate except the other live entries value does not contain, and always
// the pushing checkout's own entries, which it has seen.
func (rv RefView) Replaces(value, self string, a Ancestry) []string {
	var ids []string
	for _, c := range rv.candidates {
		kept := c.Checkout != self && slices.ContainsFunc(rv.live[1:], func(l Entry) bool { return l.ID == c.ID }) && !contains(a, value, c.Value)
		if !kept {
			ids = append(ids, c.ID)
		}
	}
	return ids
}
