package eventlog

import (
	"cmp"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// compareRefs orders names only to make test output stable.
func compareRefs(a, b RefName) int { return strings.Compare(a.name, b.name) }

// canonView renders a view without pointer identity, keeping live order.
func canonView(v View) string {
	var b strings.Builder
	for _, ref := range slices.SortedFunc(maps.Keys(v.Refs), compareRefs) {
		b.WriteString("ref " + ref.name)
		for _, e := range v.Refs[ref].live {
			b.WriteString(" | " + e.ID + " " + e.Checkout + " " + e.Value.String())
		}
		b.WriteString("\n")
	}
	for _, name := range slices.SortedFunc(maps.Keys(v.Conflicts), compareRefs) {
		c := v.Conflicts[name]
		b.WriteString("conflict " + name.name + " " + c.Ref.name + " " + c.Clash.name + " " + c.ID + " " + c.Value.String() + "\n")
	}
	dropped := slices.Clone(v.Dropped)
	slices.SortFunc(dropped, func(x, y Collision) int {
		return cmp.Or(compareRefs(x.ConflictRef, y.ConflictRef), strings.Compare(x.ID, y.ID))
	})
	for _, d := range dropped {
		b.WriteString("dropped " + d.ConflictRef.name + " " + d.Ref.name + " " + d.Clash.name + " " + d.Kept.name + " " + d.ID + " " + d.Value.String() + "\n")
	}
	for _, ref := range slices.SortedFunc(maps.Keys(v.Hidden), compareRefs) {
		b.WriteString("hidden " + ref.name + " " + v.Hidden[ref].Clash.name + " " + v.Hidden[ref].Value().String() + "\n")
	}
	return b.String()
}

// testRefNames is a small alphabet of shown names, including clash pairs.
var testRefNames = []string{
	"refs/heads/a", "refs/heads/a/b", "refs/heads/A", "refs/heads/b",
	"refs/heads/sync-conflict/A/a", "refs/heads/a/b/c", "refs/tags/v", "refs/stash", "HEAD",
}

// testValues are the values a change can carry; the graph knows the commits.
func testValues() []Value {
	return []Value{
		obj("c1"), obj("c2"), obj("c3"), obj("d2"), obj("x2"), obj("m"),
		obj("tr"), obj("t1"), obj("t2"), obj("t3"),
		DeleteValue(), symref("refs/heads/a"), symref("refs/heads/b"),
	}
}

var testCheckouts = []string{"A", "B", "C"}

// randomEvents builds n events with unique IDs over the small alphabet, no
// duplicate refs within an event.
func randomEvents(rng *rand.Rand, n int) []Event {
	values := testValues()
	events := make([]Event, 0, n)
	var prior []string
	for i := range n {
		e := Event{ID: fmt.Sprintf("e%d", i), Checkout: testCheckouts[rng.IntN(len(testCheckouts))], Date: int64(rng.IntN(4))}
		perm := rng.Perm(len(testRefNames))
		for _, j := range perm[:rng.IntN(4)] {
			if len(prior) > 0 && rng.IntN(3) == 0 {
				continue
			}
			c := Change{Ref: r(testRefNames[j]), Value: values[rng.IntN(len(values))]}
			for _, id := range prior {
				if rng.IntN(4) == 0 {
					c.Replaces = append(c.Replaces, id)
				}
			}
			e.Changes = append(e.Changes, c)
		}
		prior = append(prior, e.ID)
		events = append(events, e)
	}
	return events
}

// shuffled returns a copy of events with the event and change order permuted.
func shuffled(rng *rand.Rand, events []Event) []Event {
	out := slices.Clone(events)
	for i := range out {
		out[i].Changes = slices.Clone(out[i].Changes)
		rng.Shuffle(len(out[i].Changes), func(a, b int) { out[i].Changes[a], out[i].Changes[b] = out[i].Changes[b], out[i].Changes[a] })
	}
	rng.Shuffle(len(out), func(a, b int) { out[a], out[b] = out[b], out[a] })
	return out
}

// TestCombineIsPureOverEventSet shuffles events and their changes: the view
// must not change.
func TestCombineIsPureOverEventSet(t *testing.T) {
	for seed := range uint64(40) {
		rng := rand.New(rand.NewPCG(seed, seed))
		events := randomEvents(rng, 1+rng.IntN(6))
		want := canonView(Combine(events, graph))
		for range 3 {
			got := canonView(Combine(shuffled(rng, events), graph))
			if got != want {
				t.Fatalf("seed %d: shuffled view differs\nwant:\n%s\ngot:\n%s", seed, want, got)
			}
		}
	}
}

// TestPushBeatsAllItSaw lets checkouts with random clocks sync and push
// unrelated values: a push must win over every push its checkout had seen.
func TestPushBeatsAllItSaw(t *testing.T) {
	main := r("refs/heads/main")
	for seed := range uint64(40) {
		rng := rand.New(rand.NewPCG(seed, seed))
		seen := map[string][]Event{}
		for i := range 30 {
			self, peer := testCheckouts[rng.IntN(3)], testCheckouts[rng.IntN(3)]
			for _, e := range seen[peer] {
				if !slices.ContainsFunc(seen[self], func(s Event) bool { return s.ID == e.ID }) {
					seen[self] = append(seen[self], e)
				}
			}
			id := fmt.Sprintf("e%d", i)
			replaces := Combine(seen[self], dag{}).Ref(main).Replaces(obj(id), self, dag{})
			seen[self] = append(seen[self], Event{ID: id, Checkout: self, Date: int64(rng.IntN(4)),
				Changes: []Change{{Ref: main, Value: obj(id), Replaces: replaces}}})
			if got := Combine(seen[self], dag{}).Ref(main).live[0].ID; got != id {
				t.Fatalf("seed %d: %s wins over the later push %s", seed, got, id)
			}
		}
	}
}

// TestViewPartitionInvariant checks that shown names never clash, that each
// conflict ref of a clash clashes with what it lost to, and that each one
// not shown clashes with the name that displaced it.
func TestViewPartitionInvariant(t *testing.T) {
	var clashes, drops int
	for seed := range uint64(40) {
		rng := rand.New(rand.NewPCG(seed, seed))
		v := Combine(randomEvents(rng, 1+rng.IntN(6)), graph)
		drops += len(v.Dropped)

		var shown []RefName
		for ref, rv := range v.Refs {
			if len(rv.live) == 0 {
				t.Fatalf("seed %d: ref %s has no live entry", seed, ref)
			}
			shown = append(shown, ref)
		}
		for name, c := range v.Conflicts {
			if _, both := v.Refs[name]; both {
				t.Errorf("seed %d: %s is both a ref and a conflict ref", seed, name)
			}
			if c.ConflictRef != name {
				t.Errorf("seed %d: conflict ref %s stored as %s", seed, c.ConflictRef, name)
			}
			shown = append(shown, name)
		}
		shown = slices.SortedFunc(slices.Values(shown), compareRefs)
		for i, a := range shown {
			for _, b := range shown[i+1:] {
				if Clashes(a, b) {
					t.Errorf("seed %d: shown names %s and %s clash", seed, a, b)
				}
			}
		}
		for _, c := range v.Conflicts {
			if c.Clash == (RefName{}) {
				continue
			}
			clashes++
			if !Clashes(c.Ref, c.Clash) {
				t.Errorf("seed %d: %s does not clash with %s", seed, c.Ref, c.Clash)
			}
		}
		for _, d := range v.Dropped {
			if !Clashes(d.ConflictRef, d.Kept) {
				t.Errorf("seed %d: dropped %s does not clash with kept %s", seed, d.ConflictRef, d.Kept)
			}
		}
	}
	if clashes == 0 || drops == 0 {
		t.Fatalf("generator produced %d clashes and %d drops, want both exercised", clashes, drops)
	}
}

// TestClashesSymmetryAndReflexive checks the clash relation's shape.
func TestClashesSymmetryAndReflexive(t *testing.T) {
	names := append(slices.Clone(testRefNames),
		"refs/heads/Team/x", "refs/heads/team/y", "refs/heads/s", "refs/heads/ſ", "refs/heads/a-A/x")
	for _, a := range names {
		if !Clashes(r(a), r(a)) {
			t.Errorf("Clashes(%s, %s) = false", a, a)
		}
		for _, b := range names {
			if Clashes(r(a), r(b)) != Clashes(r(b), r(a)) {
				t.Errorf("Clashes(%s, %s) != Clashes(%s, %s)", a, b, b, a)
			}
		}
	}
}

// TestCombineSamePeeledCommitKeepsAllLive: a tag and the commit it peels to
// both stay live, as the real Ancestry's Independent keeps them.
func TestCombineSamePeeledCommitKeepsAllLive(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/heads/b updated to t1\n"),
		ev(t, "e2", "B", 2, "refs/heads/b updated to c1\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/b": "c1", "refs/heads/sync-conflict/A/b": "t1"})
	if live := v.Refs[r("refs/heads/b")].Live(); len(live) != 2 {
		t.Fatalf("%d live entries, want both candidates live", len(live))
	}
}

// normChange is a change without Replaces order and duplicates.
type normChange struct {
	ref, value, replaces string
	rewrite              bool
}

// compareBool orders false before true.
func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case b:
		return -1
	}
	return 1
}

func normalizeChanges(cs []Change) []normChange {
	out := make([]normChange, len(cs))
	for i, c := range cs {
		ids := slices.Compact(slices.Sorted(slices.Values(c.Replaces)))
		out[i] = normChange{c.Ref.name, c.Value.String(), strings.Join(ids, " "), c.Rewrite}
	}
	slices.SortFunc(out, func(x, y normChange) int {
		return cmp.Or(strings.Compare(x.ref, y.ref), strings.Compare(x.value, y.value),
			compareBool(x.rewrite, y.rewrite), strings.Compare(x.replaces, y.replaces))
	})
	return out
}

// checkParseFormat checks Parse(Format(cs)) == cs for any message that parses.
func checkParseFormat(t *testing.T, msg string) {
	t.Helper()
	cs, err := Parse(msg, "")
	if err != nil {
		return
	}
	again, err := Parse(Format(cs), "")
	if err != nil {
		t.Fatalf("Parse(%q) = %q, then Format failed to parse: %v", msg, Format(cs), err)
	}
	if want, got := normalizeChanges(cs), normalizeChanges(again); !slices.Equal(want, got) {
		t.Fatalf("round trip of %q: got %v, want %v", msg, got, want)
	}
}

var parseFormatSeeds = []string{
	"",
	"HEAD updated to refs/heads/main\n",
	"refs/heads/a updated to " + strings.Repeat("1", 40) + ", force\nrefs/heads/b deleted, replaces e1 e2\n",
	"refs/heads/dev updated to " + strings.Repeat("2", 40) + ", force, replaces e3\n",
	"refs/heads/a, updated to " + strings.Repeat("3", 40) + "\n",
	"refs/tags/v updated to refs/heads/main, replaces e1\r\n",
	"  refs/heads/x   updated   to   " + strings.Repeat("a", 64) + "  ,  replaces  e1  \n\n",
}

// TestParseFormatSeeds runs the fuzz property over the seed corpus.
func TestParseFormatSeeds(t *testing.T) {
	for _, msg := range parseFormatSeeds {
		checkParseFormat(t, msg)
	}
}

// FuzzParseFormat: formatting a parsed message parses back to the same
// changes, modulo Replaces order and duplicates.
func FuzzParseFormat(f *testing.F) {
	for _, msg := range parseFormatSeeds {
		f.Add(msg)
	}
	f.Fuzz(func(t *testing.T, msg string) {
		checkParseFormat(t, msg)
	})
}
