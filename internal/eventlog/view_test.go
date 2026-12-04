package eventlog

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

// dag is a fake ancestry: commits with their parents, and tags peeled to commits.
type dag struct {
	parents map[OID][]OID
	peel    map[OID][]OID
}

func (d dag) IsAncestor(a, b OID) bool {
	a, b = d.commit(a), d.commit(b)
	if a == (OID{}) || b == (OID{}) {
		return false
	}
	return a == b || slices.ContainsFunc(d.parents[b], func(p OID) bool { return d.IsAncestor(a, p) })
}

func (d dag) Independent(values []OID) []OID {
	var res []OID
	seen := map[OID]bool{}
	for _, v := range values {
		if seen[v] {
			continue
		}
		seen[v] = true
		if !slices.ContainsFunc(values, func(w OID) bool { return v != w && d.IsAncestor(v, w) }) {
			res = append(res, v)
		}
	}
	return res
}

func (d dag) commit(v OID) OID {
	if c, ok := d.peel[v]; ok {
		return c[0]
	}
	if _, ok := d.parents[v]; ok {
		return v
	}
	return OID{}
}

// o and r build test values without parsing.
func o(s string) OID        { return OID{id: s} }
func r(s string) RefName    { return RefName{name: s} }
func obj(s string) Value    { return Value{kind: valueObject, oid: o(s)} }
func symref(s string) Value { return Value{kind: valueSymref, ref: r(s)} }
func testRefs(vals ...string) []OID {
	ids := make([]OID, len(vals))
	for i, v := range vals {
		ids[i] = o(v)
	}
	return ids
}

// graph: c1 ← c2 ← c3, c1 ← d2, c1 ← x2, m merges c2 and d2; tags t1..t3 on c1..c3; tr is a tree.
var graph = dag{
	parents: map[OID][]OID{o("c1"): nil, o("c2"): testRefs("c1"), o("c3"): testRefs("c2"), o("d2"): testRefs("c1"), o("x2"): testRefs("c1"), o("m"): testRefs("c2", "d2")},
	peel:    map[OID][]OID{o("t1"): testRefs("c1"), o("t2"): testRefs("c2"), o("t3"): testRefs("c3")},
}

// testChanges builds changes from compact test log lines.
func testChanges(t *testing.T, msg string) []Change {
	t.Helper()
	var cs []Change
	for line := range strings.Lines(msg) {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		c := Change{Ref: r(f[0])}
		switch {
		case f[1] == "-":
			c.Value = DeleteValue()
		case strings.HasPrefix(f[1], "refs/"):
			c.Value = symref(f[1])
		default:
			c.Value = obj(f[1])
		}
		f = f[2:]
		if len(f) > 0 && f[0] == "rewrite" {
			c.Rewrite, f = true, f[1:]
		}
		c.Replaces = f[1:]
		cs = append(cs, c)
	}
	return cs
}

// ev builds an event from compact log lines.
func ev(t *testing.T, id, checkout string, date int64, msg string) Event {
	t.Helper()
	return Event{ID: id, Checkout: checkout, Date: date, Changes: testChanges(t, msg)}
}

func checkView(t *testing.T, v View, want map[string]string) {
	t.Helper()
	got := map[string]string{}
	for ref, rv := range v.Refs {
		got[ref.String()] = rv.live[0].Value.String()
	}
	for name, e := range v.Names {
		got[name.String()] = e.Value.String()
	}
	if !maps.Equal(got, want) {
		t.Fatalf("view %v, want %v", got, want)
	}
}

func checkRename(t *testing.T, v View, name, kept, shown, value string) {
	t.Helper()
	for _, r := range v.Renamed {
		if r.Name.String() == name && r.Kept.String() == kept && r.Shown.String() == shown {
			if got := v.Names[r.Shown].Value.String(); got != value {
				t.Fatalf("%s value = %s, want %s", shown, got, value)
			}
			return
		}
	}
	t.Fatalf("rename %s -> %s via %s not found: %v", name, shown, kept, v.Renamed)
}

func TestViewSingleAndReplaced(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/heads/main c1 replaces\nrefs/heads/old c1 replaces\n"),
		ev(t, "e2", "A", 2, "refs/heads/main c2 replaces e1\nrefs/heads/old - replaces e1\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/main": "c2"})
	if n := len(v.Refs[r("refs/heads/main")].candidates); n != 1 {
		t.Fatalf("%d candidates", n)
	}
}

func TestViewHidesContainedEntries(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 2, "refs/heads/main c1 replaces\n"),
		ev(t, "f1", "B", 1, "refs/heads/main c2 replaces\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/main": "c2"})
}

func TestViewConflictShowsNewestAsWinner(t *testing.T) {
	events := []Event{
		ev(t, "e1", "A", 1, "refs/heads/main c2 replaces\n"),
		ev(t, "f1", "B", 2, "refs/heads/main d2 replaces\n"),
	}
	// B is newest and wins; A's entry is the conflict name, its own ID too.
	checkView(t, Combine(events, graph), map[string]string{"refs/heads/main": "d2", "refs/heads/main-A": "c2"})
}

func TestViewConflictTieBreaksByCheckout(t *testing.T) {
	events := []Event{
		ev(t, "e1", "A", 1, "refs/heads/main c2 replaces\n"),
		ev(t, "f1", "B", 1, "refs/heads/main d2 replaces\n"),
	}
	checkView(t, Combine(events, graph), map[string]string{"refs/heads/main": "c2", "refs/heads/main-B": "d2"})
}

func TestViewNeverHidesRewrite(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/heads/main c1 rewrite replaces\n"),
		ev(t, "f1", "B", 2, "refs/heads/main c2 replaces\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/main": "c2", "refs/heads/main-A": "c1"})
}

func TestViewSameValueCountsOnce(t *testing.T) {
	events := []Event{
		ev(t, "e1", "A", 1, "refs/heads/main c2 replaces\n"),
		ev(t, "f1", "B", 2, "refs/heads/main c2 replaces\n"),
	}
	checkView(t, Combine(events, graph), map[string]string{"refs/heads/main": "c2"})
	events = append(events, ev(t, "g1", "C", 3, "refs/heads/main d2 replaces\n"))
	checkView(t, Combine(events, graph), map[string]string{"refs/heads/main": "d2", "refs/heads/main-A": "c2", "refs/heads/main-B": "c2"})
}

func TestViewUpdateBeatsConcurrentDelete(t *testing.T) {
	events := []Event{
		ev(t, "e1", "A", 1, "refs/heads/main c1 replaces\n"),
		ev(t, "e2", "A", 2, "refs/heads/main - replaces e1\n"),
	}
	checkView(t, Combine(events, graph), map[string]string{})
	events = append(events, ev(t, "f1", "B", 1, "refs/heads/main c1 replaces\n"))
	checkView(t, Combine(events, graph), map[string]string{"refs/heads/main": "c1"})
}

func TestViewPeelsTagsOnly(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/tags/v t1 replaces\nrefs/tags/w tr replaces\n"),
		ev(t, "f1", "B", 2, "refs/tags/v t2 replaces\nrefs/tags/w c1 replaces\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/tags/v": "t2", "refs/tags/w": "c1", "refs/tags/w-A": "tr"})
}

func TestViewHeadHasNoConflictNames(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/heads/main c1 replaces\n"),
		ev(t, "e2", "B", 2, "refs/heads/dev c2 replaces\n"),
		ev(t, "f1", "A", 1, "HEAD refs/heads/main replaces\n"),
		ev(t, "f2", "B", 2, "HEAD refs/heads/dev replaces\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/main": "c1", "refs/heads/dev": "c2", "HEAD": "refs/heads/dev"})
}

func TestViewOlderCaseVariantRenamed(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/heads/Topic c1 replaces\n"),
		ev(t, "f1", "B", 2, "refs/heads/topic c2 replaces\n"),
	}, graph)
	// c1 is an ancestor of c2, but Topic and topic are different branches.
	checkView(t, v, map[string]string{"refs/heads/topic": "c2", "refs/heads/Topic-A": "c1"})
	checkRename(t, v, "refs/heads/Topic", "refs/heads/topic", "refs/heads/Topic-A", "c1")
	if got := v.Refs[r("refs/heads/topic")].Replaces(obj("c3"), "", graph); !slices.Equal(got, []string{"f1"}) {
		t.Fatalf("push to topic replaces %v, want only f1", got)
	}
}

func TestViewConflictNameDoesNotOverwriteRef(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/heads/main c2 replaces\n"),
		ev(t, "e2", "B", 3, "refs/heads/main d2 replaces\n"),
		ev(t, "e3", "C", 2, "refs/heads/main-A x2 replaces\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/main": "d2", "refs/heads/main-A": "x2", "refs/heads/main-A-A": "c2"})
	checkRename(t, v, "refs/heads/main-A", "refs/heads/main-A", "refs/heads/main-A-A", "c2")
}

func TestViewConflictNameDFDoesNotBrick(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/heads/main c2 replaces\n"),
		ev(t, "e2", "B", 3, "refs/heads/main d2 replaces\n"),
		ev(t, "e3", "C", 2, "refs/heads/main-A/x x2 replaces\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/main": "d2", "refs/heads/main-A/x": "x2", "refs/heads/main-A-A": "c2"})
	checkRename(t, v, "refs/heads/main-A", "refs/heads/main-A/x", "refs/heads/main-A-A", "c2")
}

func TestViewHeadDroppedWithRenamedTarget(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/heads/main c1 replaces\n"),
		ev(t, "e2", "B", 2, "refs/heads/Main d2 replaces\n"),
		ev(t, "e3", "C", 3, "HEAD refs/heads/main replaces\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/Main": "d2", "refs/heads/main-A": "c1"})
	checkRename(t, v, "refs/heads/main", "refs/heads/Main", "refs/heads/main-A", "c1")
	if v.HeadTarget.String() != "refs/heads/main" {
		t.Fatalf("HEAD target = %q", v.HeadTarget)
	}
}

func TestViewHeadDroppedWithDeletedTarget(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/heads/main c1 replaces\n"),
		ev(t, "e2", "A", 2, "refs/heads/main - replaces e1\n"),
		ev(t, "e3", "B", 3, "HEAD refs/heads/main replaces\n"),
	}, graph)
	checkView(t, v, map[string]string{})
	if v.HeadTarget.String() != "refs/heads/main" {
		t.Fatalf("HEAD target = %q", v.HeadTarget)
	}
}

func TestViewDFNewestWins(t *testing.T) {
	for _, tc := range []struct {
		name, name1, name2, msg1, msg2 string
		want                           map[string]string
		shown                          string
	}{
		{"short newest", "refs/heads/feature", "refs/heads/feature/x", "refs/heads/feature c1 replaces\n", "refs/heads/feature/x c2 replaces\n", map[string]string{"refs/heads/feature/x": "c2", "refs/heads/feature-A": "c1"}, "refs/heads/feature-A"},
		{"long newest", "refs/heads/feature/x", "refs/heads/feature", "refs/heads/feature/x c1 replaces\n", "refs/heads/feature c2 replaces\n", map[string]string{"refs/heads/feature": "c2", "refs/heads/feature-A/x": "c1"}, "refs/heads/feature-A/x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := Combine([]Event{
				ev(t, "e1", "A", 1, tc.msg1),
				ev(t, "f1", "B", 2, tc.msg2),
			}, graph)
			checkView(t, v, tc.want)
			checkRename(t, v, tc.name1, tc.name2, tc.shown, "c1")
		})
	}
}

func TestViewRenameExamples(t *testing.T) {
	for _, tc := range []struct {
		name, ref1, ref2, shown string
	}{
		{"team", "refs/heads/team/alice/Topic", "refs/heads/Team/alice/Topic", "refs/heads/team-A/alice/Topic"},
		{"stash", "refs/stash", "refs/Stash", "refs/stash-A"},
		{"leading dir", "refs/heads/Feature/x", "refs/heads/feature/y", "refs/heads/Feature-A/x"},
		{"simple fold", "refs/heads/s", "refs/heads/ſ", "refs/heads/s-A"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := Combine([]Event{
				ev(t, "e1", "A", 1, tc.ref1+" c1 replaces\n"),
				ev(t, "f1", "B", 2, tc.ref2+" c2 replaces\n"),
			}, graph)
			checkRename(t, v, tc.ref1, tc.ref2, tc.shown, "c1")
			if got := v.Values()[r(tc.shown)].String(); got != "c1" {
				t.Fatalf("%s = %s, want c1", tc.shown, got)
			}
		})
	}
}

func TestViewRenamedNameStillCollides(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/heads/Feature/x c1 replaces\n"),
		ev(t, "e2", "B", 2, "refs/heads/feature/y c2 replaces\n"),
		ev(t, "e3", "C", 3, "refs/heads/Feature-A/x c3 replaces\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/feature/y": "c2", "refs/heads/Feature-A/x": "c3"})
	if len(v.Dropped) != 1 || v.Dropped[0].Dropped.String() != "refs/heads/Feature/x" {
		t.Fatalf("dropped = %v, want Feature/x", v.Dropped)
	}
}

func TestViewTieBreaksByEventID(t *testing.T) {
	events := []Event{
		ev(t, "e2", "A", 1, "refs/heads/main c2 replaces\n"),
		ev(t, "e1", "A", 1, "refs/heads/main d2 replaces\n"),
	}
	a := Combine(events, graph)
	b := Combine([]Event{events[1], events[0]}, graph)
	if !maps.Equal(a.Values(), b.Values()) {
		t.Fatalf("views differ: %v vs %v", a.Values(), b.Values())
	}
	if a.Refs[r("refs/heads/main")].Live()[0].ID != "e1" || b.Refs[r("refs/heads/main")].Live()[0].ID != "e1" {
		t.Fatalf("winner = %q / %q, want e1", a.Refs[r("refs/heads/main")].Live()[0].ID, b.Refs[r("refs/heads/main")].Live()[0].ID)
	}
}

func TestReplaces(t *testing.T) {
	rv := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/heads/main c2 replaces\n"), // shown
		ev(t, "f1", "B", 1, "refs/heads/main c1 replaces\n"), // hidden
		ev(t, "g1", "C", 1, "refs/heads/main d2 replaces\n"), // live, contained by m
		ev(t, "h1", "D", 1, "refs/heads/main x2 replaces\n"), // live, not contained by m
	}, graph).Refs[r("refs/heads/main")]
	for _, tc := range []struct {
		value Value
		want  []string
	}{
		{obj("m"), []string{"e1", "f1", "g1"}},
		{DeleteValue(), []string{"e1", "f1"}},
		{obj("c3"), []string{"e1", "f1"}},
	} {
		got := rv.Replaces(tc.value, "", graph)
		slices.Sort(got)
		if !slices.Equal(got, tc.want) {
			t.Errorf("replaces(%s) = %v, want %v", tc.value, got, tc.want)
		}
	}
	if got := (RefView{}).Replaces(obj("c1"), "", graph); got != nil {
		t.Errorf("replaces on absent ref = %v", got)
	}
}

func TestReplacesAlwaysReplacesOwnEntry(t *testing.T) {
	rv := Combine([]Event{
		ev(t, "e1", "A", 2, "refs/heads/main c2 replaces\n"), // winner
		ev(t, "f1", "B", 1, "refs/heads/main d2 replaces\n"), // own, divergent
	}, graph).Refs[r("refs/heads/main")]
	// c3 contains the winner c2 but not the own entry d2 (a rebase): the own
	// entry is still replaced.
	got := rv.Replaces(obj("c3"), "B", graph)
	slices.Sort(got)
	if !slices.Equal(got, []string{"e1", "f1"}) {
		t.Errorf("replaces(c3, B) = %v, want [e1 f1]", got)
	}
}

func TestRewrite(t *testing.T) {
	rv := Combine([]Event{ev(t, "e1", "A", 1, "refs/heads/main c2 replaces\nrefs/tags/v t2 replaces\n")}, graph).Refs
	for _, tc := range []struct {
		ref   RefName
		value Value
		want  bool
	}{
		{r("refs/heads/main"), obj("c3"), false},
		{r("refs/heads/main"), obj("c2"), false},
		{r("refs/heads/main"), obj("c1"), true},
		{r("refs/heads/main"), obj("d2"), true},
		{r("refs/heads/main"), obj("tr"), false},
		{r("refs/heads/main"), DeleteValue(), false},
		{r("refs/tags/v"), obj("t3"), false},
		{r("refs/tags/v"), obj("t1"), true},
		{r("refs/heads/new"), obj("c1"), false},
	} {
		if got := rv[tc.ref].Rewrite(tc.value, graph); got != tc.want {
			t.Errorf("rewrite %s %s = %v", tc.ref, tc.value, got)
		}
	}
}

func TestCombineManyRefsIsFast(t *testing.T) {
	event := Event{ID: "e1", Checkout: "A", Date: 1}
	for i := range 20000 {
		event.Changes = append(event.Changes, Change{
			Ref:   r(fmt.Sprintf("refs/heads/b%05d", i)),
			Value: obj(fmt.Sprintf("%040x", i)),
		})
	}
	start := time.Now()
	v := Combine([]Event{event}, graph)
	d := time.Since(start)
	if d >= time.Second {
		t.Fatalf("combining 20000 refs took %v", d)
	}
	if len(v.Refs) != 20000 || len(v.Names) != 0 || len(v.Dropped) != 0 {
		t.Fatalf("refs = %d, names = %d, dropped = %d", len(v.Refs), len(v.Names), len(v.Dropped))
	}
	t.Logf("combining 20000 refs took %v", d)
}
