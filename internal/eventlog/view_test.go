package eventlog

import (
	"maps"
	"slices"
	"testing"
)

// dag is a fake ancestry: commits with their parents, and tags peeled to commits.
type dag struct{ parents, peel map[string][]string }

func (d dag) IsAncestor(a, b string) bool {
	a, b = d.commit(a), d.commit(b)
	if a == "" || b == "" {
		return false
	}
	return a == b || slices.ContainsFunc(d.parents[b], func(p string) bool { return d.IsAncestor(a, p) })
}

func (d dag) commit(v string) string {
	if c, ok := d.peel[v]; ok {
		return c[0]
	}
	if _, ok := d.parents[v]; ok {
		return v
	}
	return ""
}

// graph: c1 ← c2 ← c3, c1 ← d2, c1 ← x2, m merges c2 and d2; tags t1..t3 on c1..c3; tr is a tree.
var graph = dag{
	parents: map[string][]string{"c1": nil, "c2": {"c1"}, "c3": {"c2"}, "d2": {"c1"}, "x2": {"c1"}, "m": {"c2", "d2"}},
	peel:    map[string][]string{"t1": {"c1"}, "t2": {"c2"}, "t3": {"c3"}},
}

// ev builds an event from log lines.
func ev(t *testing.T, id, checkout string, date int64, msg string) Event {
	t.Helper()
	cs, err := Parse(msg)
	if err != nil {
		t.Fatal(err)
	}
	return Event{ID: id, Checkout: checkout, Date: date, Changes: cs}
}

func checkView(t *testing.T, v View, want map[string]string) {
	t.Helper()
	if got := v.Values(); !maps.Equal(got, want) {
		t.Fatalf("view %v, want %v", got, want)
	}
}

func TestViewSingleAndReplaced(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/heads/main c1 replaces\nrefs/heads/old c1 replaces\n"),
		ev(t, "e2", "A", 2, "refs/heads/main c2 replaces e1\nrefs/heads/old - replaces e1\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/main": "c2"})
	if n := len(v.Refs["refs/heads/main"].candidates); n != 1 {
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
		ev(t, "e1", "A", 1, "HEAD refs/heads/main replaces\n"),
		ev(t, "f1", "B", 2, "HEAD refs/heads/dev replaces\n"),
	}, graph)
	checkView(t, v, map[string]string{"HEAD": "refs/heads/dev"})
}

func TestReplaces(t *testing.T) {
	rv := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/heads/main c2 replaces\n"), // shown
		ev(t, "f1", "B", 1, "refs/heads/main c1 replaces\n"), // hidden
		ev(t, "g1", "C", 1, "refs/heads/main d2 replaces\n"), // live, contained by m
		ev(t, "h1", "D", 1, "refs/heads/main x2 replaces\n"), // live, not contained by m
	}, graph).Refs["refs/heads/main"]
	for value, want := range map[string][]string{"m": {"e1", "f1", "g1"}, "-": {"e1", "f1"}, "c3": {"e1", "f1"}} {
		got := rv.Replaces(value, "", graph)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("replaces(%s) = %v, want %v", value, got, want)
		}
	}
	if got := (RefView{}).Replaces("c1", "", graph); got != nil {
		t.Errorf("replaces on absent ref = %v", got)
	}
}

func TestReplacesAlwaysReplacesOwnEntry(t *testing.T) {
	rv := Combine([]Event{
		ev(t, "e1", "A", 2, "refs/heads/main c2 replaces\n"), // winner
		ev(t, "f1", "B", 1, "refs/heads/main d2 replaces\n"), // own, divergent
	}, graph).Refs["refs/heads/main"]
	// c3 contains the winner c2 but not the own entry d2 (a rebase): the own
	// entry is still replaced.
	got := rv.Replaces("c3", "B", graph)
	slices.Sort(got)
	if !slices.Equal(got, []string{"e1", "f1"}) {
		t.Errorf("replaces(c3, B) = %v, want [e1 f1]", got)
	}
}

func TestRewrite(t *testing.T) {
	rv := Combine([]Event{ev(t, "e1", "A", 1, "refs/heads/main c2 replaces\nrefs/tags/v t2 replaces\n")}, graph).Refs
	for _, tc := range []struct {
		ref, value string
		want       bool
	}{
		{"refs/heads/main", "c3", false},
		{"refs/heads/main", "c2", false},
		{"refs/heads/main", "c1", true},
		{"refs/heads/main", "d2", true},
		{"refs/heads/main", "tr", false},
		{"refs/heads/main", "-", false},
		{"refs/tags/v", "t3", false},
		{"refs/tags/v", "t1", true},
		{"refs/heads/new", "c1", false},
	} {
		if got := rv[tc.ref].Rewrite(tc.value, graph); got != tc.want {
			t.Errorf("rewrite %s %s = %v", tc.ref, tc.value, got)
		}
	}
}
