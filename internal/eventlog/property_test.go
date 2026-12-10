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
	for _, name := range slices.SortedFunc(maps.Keys(v.Names), compareRefs) {
		e := v.Names[name]
		b.WriteString("name " + name.name + " " + e.ID + " " + e.Value.String() + "\n")
	}
	renamed := slices.Clone(v.Renamed)
	slices.SortFunc(renamed, func(x, y Rename) int { return cmp.Or(compareRefs(x.Name, y.Name), compareRefs(x.Shown, y.Shown)) })
	for _, r := range renamed {
		b.WriteString("renamed " + r.Name.name + " " + r.Kept.name + " " + r.Shown.name + " " + r.Value.String() + "\n")
	}
	dropped := slices.Clone(v.Dropped)
	slices.SortFunc(dropped, func(x, y Collision) int { return compareRefs(x.Dropped, y.Dropped) })
	for _, c := range dropped {
		b.WriteString("dropped " + c.Dropped.name + " " + c.Kept.name + " " + c.Value.String() + "\n")
	}
	ignored := slices.Clone(v.Ignored)
	slices.SortFunc(ignored, func(x, y Ignored) int { return compareRefs(x.Ref, y.Ref) })
	for _, ig := range ignored {
		b.WriteString("ignored " + ig.Ref.name + " " + ig.Reason + "\n")
	}
	return b.String()
}

// testRefNames is a small alphabet of shown names, including clash pairs.
var testRefNames = []string{
	"refs/heads/a", "refs/heads/a/b", "refs/heads/A", "refs/heads/b",
	"refs/heads/a-A", "refs/heads/a/b/c", "refs/tags/v", "refs/stash", "HEAD",
}

// testValues are the values a change can carry; the graph knows the commits.
func testValues() []Value {
	return []Value{
		obj("c1"), obj("c2"), obj("c3"), obj("d2"), obj("x2"), obj("m"),
		obj("tr"), obj("t1"), obj("t2"), obj("t3"),
		DeleteValue(), symref("refs/heads/a"), symref("refs/heads/b"),
	}
}

// randomEvents builds n events with unique IDs over the small alphabet, no
// duplicate refs within an event.
func randomEvents(rng *rand.Rand, n int) []Event {
	values := testValues()
	checkouts := []string{"A", "B", "C"}
	events := make([]Event, 0, n)
	var prior []string
	for i := range n {
		e := Event{ID: fmt.Sprintf("e%d", i), Checkout: checkouts[rng.IntN(len(checkouts))], Date: int64(rng.IntN(4))}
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
		want := canonView(combine(t, events, graph))
		for range 3 {
			got := canonView(combine(t, shuffled(rng, events), graph))
			if got != want {
				t.Fatalf("seed %d: shuffled view differs\nwant:\n%s\ngot:\n%s", seed, want, got)
			}
		}
	}
}

// TestViewPartitionInvariant checks that shown names never clash and that each
// renamed or dropped original clashes with the name that displaced it.
func TestViewPartitionInvariant(t *testing.T) {
	var renames, drops int
	for seed := range uint64(40) {
		rng := rand.New(rand.NewPCG(seed, seed))
		v := combine(t, randomEvents(rng, 1+rng.IntN(6)), graph)
		renames += len(v.Renamed)
		drops += len(v.Dropped)

		var shown []RefName
		for ref, rv := range v.Refs {
			if len(rv.live) == 0 {
				t.Fatalf("seed %d: ref %s has no live entry", seed, ref)
			}
			shown = append(shown, ref)
		}
		for name := range v.Names {
			if _, both := v.Refs[name]; both {
				t.Errorf("seed %d: %s is both a ref and a name", seed, name)
			}
			shown = append(shown, name)
		}
		renamed := slices.Clone(v.Renamed)
		slices.SortFunc(renamed, func(x, y Rename) int { return compareRefs(x.Shown, y.Shown) })
		for i, r := range renamed {
			if i > 0 && r.Shown == renamed[i-1].Shown {
				t.Errorf("seed %d: shown name %s renamed twice", seed, r.Shown)
			}
		}
		shown = slices.Compact(slices.SortedFunc(slices.Values(shown), compareRefs))
		for i, a := range shown {
			for _, b := range shown[i+1:] {
				if Clashes(a, b) {
					t.Errorf("seed %d: shown names %s and %s clash", seed, a, b)
				}
			}
		}
		for _, r := range v.Renamed {
			if !Clashes(r.Name, r.Kept) {
				t.Errorf("seed %d: renamed %s does not clash with kept %s", seed, r.Name, r.Kept)
			}
			if _, ok := v.Names[r.Shown]; !ok {
				t.Errorf("seed %d: renamed shown %s is not a name", seed, r.Shown)
			}
		}
		for _, c := range v.Dropped {
			if !Clashes(c.Dropped, c.Kept) {
				t.Errorf("seed %d: dropped %s does not clash with kept %s", seed, c.Dropped, c.Kept)
			}
		}
	}
	if renames == 0 || drops == 0 {
		t.Fatalf("generator produced %d renames and %d drops, want both exercised", renames, drops)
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
	v := combine(t, []Event{
		ev(t, "e1", "A", 1, "refs/heads/b updated to t1\n"),
		ev(t, "e2", "B", 2, "refs/heads/b updated to c1\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/b": "c1", "refs/heads/b-A": "t1"})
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
