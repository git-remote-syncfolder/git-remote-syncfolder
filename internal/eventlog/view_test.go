package eventlog

import (
	"errors"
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

func (d dag) Commits(ids []OID) (map[OID]bool, error) {
	res := make(map[OID]bool, len(ids))
	for _, id := range ids {
		res[id] = id != (OID{})
	}
	return res, nil
}

func (d dag) Independent(values []OID) []OID {
	var res []OID
	seen := map[OID]bool{}
	for _, v := range values {
		if seen[v] {
			continue
		}
		seen[v] = true
		if !slices.ContainsFunc(values, func(w OID) bool { return d.commit(v) != d.commit(w) && d.IsAncestor(v, w) }) {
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

func combine(t *testing.T, events []Event, a Ancestry) View {
	t.Helper()
	v, err := Combine(events, a)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// graph: c1 ← c2 ← c3, c1 ← d2, c1 ← x2, m merges c2 and d2; tags t1..t3 on c1..c3; tr is a tree.
var graph = dag{
	parents: map[OID][]OID{o("c1"): nil, o("c2"): testRefs("c1"), o("c3"): testRefs("c2"), o("d2"): testRefs("c1"), o("x2"): testRefs("c1"), o("m"): testRefs("c2", "d2")},
	peel:    map[OID][]OID{o("t1"): testRefs("c1"), o("t2"): testRefs("c2"), o("t3"): testRefs("c3")},
}

// testChanges builds changes from compact event lines with short IDs.
func testChanges(t *testing.T, msg string) []Change {
	t.Helper()
	var cs []Change
	for line := range strings.Lines(msg) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, ", ")
		f := strings.Fields(parts[0])
		c := Change{Ref: r(f[0])}
		switch {
		case len(f) == 2 && f[1] == "deleted":
			c.Value = DeleteValue()
		case len(f) == 4 && f[1] == "updated" && f[2] == "to":
			if strings.HasPrefix(f[3], "refs/") {
				c.Value = symref(f[3])
			} else {
				c.Value = obj(f[3])
			}
		default:
			t.Fatalf("malformed event line %q", line)
		}
		for _, clause := range parts[1:] {
			switch {
			case clause == "force":
				c.Rewrite = true
			case strings.HasPrefix(clause, "replaces "):
				c.Replaces = strings.Fields(strings.TrimPrefix(clause, "replaces "))
			default:
				t.Fatalf("malformed event line %q", line)
			}
		}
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
	v := combine(t, []Event{
		ev(t, "e1", "A", 1, "refs/heads/main updated to c1\nrefs/heads/old updated to c1\n"),
		ev(t, "e2", "A", 2, "refs/heads/main updated to c2, replaces e1\nrefs/heads/old deleted, replaces e1\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/main": "c2"})
	if n := len(v.Refs[r("refs/heads/main")].candidates); n != 1 {
		t.Fatalf("%d candidates", n)
	}
}

func TestViewHidesContainedEntries(t *testing.T) {
	v := combine(t, []Event{
		ev(t, "e1", "A", 2, "refs/heads/main updated to c1\n"),
		ev(t, "f1", "B", 1, "refs/heads/main updated to c2\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/main": "c2"})
}

func TestViewConflictShowsNewestAsWinner(t *testing.T) {
	events := []Event{
		ev(t, "e1", "A", 1, "refs/heads/main updated to c2\n"),
		ev(t, "f1", "B", 2, "refs/heads/main updated to d2\n"),
	}
	// B is newest and wins; A's entry is the conflict name, its own ID too.
	checkView(t, combine(t, events, graph), map[string]string{"refs/heads/main": "d2", "refs/heads/main-A": "c2"})
}

func TestViewConflictTieBreaksByCheckout(t *testing.T) {
	events := []Event{
		ev(t, "e1", "A", 1, "refs/heads/main updated to c2\n"),
		ev(t, "f1", "B", 1, "refs/heads/main updated to d2\n"),
	}
	checkView(t, combine(t, events, graph), map[string]string{"refs/heads/main": "c2", "refs/heads/main-B": "d2"})
}

func TestViewNeverHidesRewrite(t *testing.T) {
	v := combine(t, []Event{
		ev(t, "e1", "A", 1, "refs/heads/main updated to c1, force\n"),
		ev(t, "f1", "B", 2, "refs/heads/main updated to c2\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/main": "c2", "refs/heads/main-A": "c1"})
}

func TestViewSameValueCountsOnce(t *testing.T) {
	events := []Event{
		ev(t, "e1", "A", 1, "refs/heads/main updated to c2\n"),
		ev(t, "f1", "B", 2, "refs/heads/main updated to c2\n"),
	}
	checkView(t, combine(t, events, graph), map[string]string{"refs/heads/main": "c2"})
	events = append(events, ev(t, "g1", "C", 3, "refs/heads/main updated to d2\n"))
	checkView(t, combine(t, events, graph), map[string]string{"refs/heads/main": "d2", "refs/heads/main-A": "c2", "refs/heads/main-B": "c2"})
}

func TestViewUpdateBeatsConcurrentDelete(t *testing.T) {
	events := []Event{
		ev(t, "e1", "A", 1, "refs/heads/main updated to c1\n"),
		ev(t, "e2", "A", 2, "refs/heads/main deleted, replaces e1\n"),
	}
	checkView(t, combine(t, events, graph), map[string]string{})
	events = append(events, ev(t, "f1", "B", 1, "refs/heads/main updated to c1\n"))
	checkView(t, combine(t, events, graph), map[string]string{"refs/heads/main": "c1"})
}

func TestViewPeelsTagsOnly(t *testing.T) {
	v := combine(t, []Event{
		ev(t, "e1", "A", 1, "refs/tags/v updated to t1\nrefs/tags/w updated to tr\n"),
		ev(t, "f1", "B", 2, "refs/tags/v updated to t2\nrefs/tags/w updated to c1\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/tags/v": "t2", "refs/tags/w": "c1", "refs/tags/w-A": "tr"})
}

func TestViewHeadHasNoConflictNames(t *testing.T) {
	v := combine(t, []Event{
		ev(t, "e1", "A", 1, "refs/heads/main updated to c1\n"),
		ev(t, "e2", "B", 2, "refs/heads/dev updated to c2\n"),
		ev(t, "f1", "A", 1, "HEAD updated to refs/heads/main\n"),
		ev(t, "f2", "B", 2, "HEAD updated to refs/heads/dev\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/main": "c1", "refs/heads/dev": "c2", "HEAD": "refs/heads/dev"})
}

func TestViewOlderCaseVariantRenamed(t *testing.T) {
	v := combine(t, []Event{
		ev(t, "e1", "A", 1, "refs/heads/Topic updated to c1\n"),
		ev(t, "f1", "B", 2, "refs/heads/topic updated to c2\n"),
	}, graph)
	// c1 is an ancestor of c2, but Topic and topic are different branches.
	checkView(t, v, map[string]string{"refs/heads/topic": "c2", "refs/heads/Topic-A": "c1"})
	checkRename(t, v, "refs/heads/Topic", "refs/heads/topic", "refs/heads/Topic-A", "c1")
	if got := v.Refs[r("refs/heads/topic")].Replaces(obj("c3"), "", graph); !slices.Equal(got, []string{"f1"}) {
		t.Fatalf("push to topic replaces %v, want only f1", got)
	}
}

func TestViewConflictNameDoesNotOverwriteRef(t *testing.T) {
	v := combine(t, []Event{
		ev(t, "e1", "A", 1, "refs/heads/main updated to c2\n"),
		ev(t, "e2", "B", 3, "refs/heads/main updated to d2\n"),
		ev(t, "e3", "C", 2, "refs/heads/main-A updated to x2\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/main": "d2", "refs/heads/main-A": "x2", "refs/heads/main-A-A": "c2"})
	checkRename(t, v, "refs/heads/main-A", "refs/heads/main-A", "refs/heads/main-A-A", "c2")
}

func TestViewConflictNameDFDoesNotBrick(t *testing.T) {
	v := combine(t, []Event{
		ev(t, "e1", "A", 1, "refs/heads/main updated to c2\n"),
		ev(t, "e2", "B", 3, "refs/heads/main updated to d2\n"),
		ev(t, "e3", "C", 2, "refs/heads/main-A/x updated to x2\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/main": "d2", "refs/heads/main-A/x": "x2", "refs/heads/main-A-A": "c2"})
	checkRename(t, v, "refs/heads/main-A", "refs/heads/main-A/x", "refs/heads/main-A-A", "c2")
}

func TestViewHeadDroppedWithRenamedTarget(t *testing.T) {
	v := combine(t, []Event{
		ev(t, "e1", "A", 1, "refs/heads/main updated to c1\n"),
		ev(t, "e2", "B", 2, "refs/heads/Main updated to d2\n"),
		ev(t, "e3", "C", 3, "HEAD updated to refs/heads/main\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/Main": "d2", "refs/heads/main-A": "c1"})
	checkRename(t, v, "refs/heads/main", "refs/heads/Main", "refs/heads/main-A", "c1")
	if !slices.ContainsFunc(v.Ignored, func(ig Ignored) bool {
		return ig.Ref == Head && ig.Reason == "HEAD points to refs/heads/main, which is not shown"
	}) {
		t.Fatalf("ignored = %v, want the dropped HEAD target", v.Ignored)
	}
}

func TestViewHeadDroppedWithDeletedTarget(t *testing.T) {
	v := combine(t, []Event{
		ev(t, "e1", "A", 1, "refs/heads/main updated to c1\n"),
		ev(t, "e2", "A", 2, "refs/heads/main deleted, replaces e1\n"),
		ev(t, "e3", "B", 3, "HEAD updated to refs/heads/main\n"),
	}, graph)
	checkView(t, v, map[string]string{})
	if !slices.ContainsFunc(v.Ignored, func(ig Ignored) bool {
		return ig.Ref == Head && ig.Reason == "HEAD points to refs/heads/main, which is not shown"
	}) {
		t.Fatalf("ignored = %v, want the deleted HEAD target", v.Ignored)
	}
}

func TestViewDFNewestWins(t *testing.T) {
	for _, tc := range []struct {
		name, name1, name2, msg1, msg2 string
		want                           map[string]string
		shown                          string
	}{
		{"short newest", "refs/heads/feature", "refs/heads/feature/x", "refs/heads/feature updated to c1\n", "refs/heads/feature/x updated to c2\n", map[string]string{"refs/heads/feature/x": "c2", "refs/heads/feature-A": "c1"}, "refs/heads/feature-A"},
		{"long newest", "refs/heads/feature/x", "refs/heads/feature", "refs/heads/feature/x updated to c1\n", "refs/heads/feature updated to c2\n", map[string]string{"refs/heads/feature": "c2", "refs/heads/feature-A/x": "c1"}, "refs/heads/feature-A/x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := combine(t, []Event{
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
			v := combine(t, []Event{
				ev(t, "e1", "A", 1, tc.ref1+" updated to c1\n"),
				ev(t, "f1", "B", 2, tc.ref2+" updated to c2\n"),
			}, graph)
			checkRename(t, v, tc.ref1, tc.ref2, tc.shown, "c1")
			if got := v.Values()[r(tc.shown)].String(); got != "c1" {
				t.Fatalf("%s = %s, want c1", tc.shown, got)
			}
		})
	}
}

func TestViewRenamedNameStillCollides(t *testing.T) {
	v := combine(t, []Event{
		ev(t, "e1", "A", 1, "refs/heads/Feature/x updated to c1\n"),
		ev(t, "e2", "B", 2, "refs/heads/feature/y updated to c2\n"),
		ev(t, "e3", "C", 3, "refs/heads/Feature-A/x updated to c3\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/feature/y": "c2", "refs/heads/Feature-A/x": "c3"})
	if len(v.Dropped) != 1 || v.Dropped[0].Dropped.String() != "refs/heads/Feature/x" {
		t.Fatalf("dropped = %v, want Feature/x", v.Dropped)
	}
}

func TestViewIgnoresObjectHEAD(t *testing.T) {
	v := combine(t, []Event{ev(t, "e1", "A", 1, "HEAD updated to c1\n")}, graph)
	if _, ok := v.Values()[Head]; ok {
		t.Fatalf("Values kept an object HEAD: %v", v.Values())
	}
	if len(v.Ignored) != 1 || v.Ignored[0].Ref != Head || v.Ignored[0].Reason != "HEAD holds an object, not a branch" {
		t.Fatalf("ignored = %v, want the object HEAD", v.Ignored)
	}
	v = combine(t, []Event{
		ev(t, "e0", "A", 1, "refs/heads/main updated to c1\n"),
		ev(t, "e2", "A", 2, "HEAD updated to refs/heads/main\n"),
	}, graph)
	if got := v.Values()[Head].String(); got != "refs/heads/main" {
		t.Fatalf("Values HEAD = %q, want the symref", got)
	}
	// An object HEAD is absent, so a symref still shows.
	v = combine(t, []Event{
		ev(t, "e0", "A", 1, "refs/heads/main updated to c1\n"),
		ev(t, "e1", "A", 3, "HEAD updated to c1\n"),
		ev(t, "e2", "B", 2, "HEAD updated to refs/heads/main\n"),
	}, graph)
	if got := v.Values()[Head].String(); got != "refs/heads/main" {
		t.Fatalf("Values HEAD = %q, want the symref past the object", got)
	}
	if len(v.Ignored) != 0 {
		t.Fatalf("ignored = %v, want none while HEAD is shown", v.Ignored)
	}
}

func TestPushTargetsIncludeRenamedAndDropped(t *testing.T) {
	v := combine(t, []Event{
		ev(t, "e1", "A", 1, "refs/heads/feature updated to c1\n"),
		ev(t, "e2", "B", 2, "refs/heads/feature/x updated to c2\n"),
	}, graph)
	targets := v.PushTargets()
	if got := targets[r("refs/heads/feature")].String(); got != "c1" {
		t.Fatalf("renamed original = %q, want c1", got)
	}
	if got := targets[r("refs/heads/feature/x")].String(); got != "c2" {
		t.Fatalf("shown ref = %q, want c2", got)
	}

	v = combine(t, []Event{
		ev(t, "e1", "A", 1, "refs/heads/Feature/x updated to c1\n"),
		ev(t, "e2", "B", 2, "refs/heads/feature/y updated to c2\n"),
		ev(t, "e3", "C", 3, "refs/heads/Feature-A/x updated to c3\n"),
	}, graph)
	if got := v.PushTargets()[r("refs/heads/Feature/x")].String(); got != "c1" {
		t.Fatalf("dropped original = %q, want c1", got)
	}
	if got := v.Ref(r("refs/heads/Feature/x")).Live()[0].Value.String(); got != "c1" {
		t.Fatalf("dropped view = %q, want c1", got)
	}
}

// TestPushTargetsKeepSpecificConflictValue: a real branch named like a
// conflict name keeps its own value; the renamed conflict entry keeps its own.
func TestPushTargetsKeepSpecificConflictValue(t *testing.T) {
	v := combine(t, []Event{
		ev(t, "e1", "A", 2, "refs/heads/main updated to c2\n"),
		ev(t, "e2", "B", 1, "refs/heads/main updated to d2\n"),
		ev(t, "e3", "C", 3, "refs/heads/main-B updated to c3\n"),
	}, graph)
	targets := v.PushTargets()
	if got := targets[r("refs/heads/main")].String(); got != "c2" {
		t.Fatalf("main = %q, want c2", got)
	}
	if got := targets[r("refs/heads/main-B")].String(); got != "c3" {
		t.Fatalf("real main-B = %q, want c3", got)
	}
	if got := targets[r("refs/heads/main-B-B")].String(); got != "d2" {
		t.Fatalf("renamed conflict = %q, want d2", got)
	}
}

// TestCombineCallsCommitsOnce: branch values are batched in one ancestry call.
func TestCombineCallsCommitsOnce(t *testing.T) {
	event := Event{ID: "e1", Checkout: "A", Date: 1}
	for i := range 50 {
		event.Changes = append(event.Changes, Change{
			Ref:   r(fmt.Sprintf("refs/heads/b%02d", i)),
			Value: obj(fmt.Sprintf("%040x", i)),
		})
	}
	a := &countingAncestry{dag: graph}
	combine(t, []Event{event}, a)
	if a.calls != 1 {
		t.Fatalf("Commits called %d times, want 1", a.calls)
	}
}

type countingAncestry struct {
	dag
	calls int
}

func (a *countingAncestry) Commits(ids []OID) (map[OID]bool, error) {
	a.calls++
	return a.dag.Commits(ids)
}

// nonCommitAncestry reports the listed ids as non-commits.
type nonCommitAncestry struct {
	dag
	bad map[OID]bool
}

func (a nonCommitAncestry) Commits(ids []OID) (map[OID]bool, error) {
	res, err := a.dag.Commits(ids)
	if err != nil {
		return nil, err
	}
	for id := range a.bad {
		if _, ok := res[id]; ok {
			res[id] = false
		}
	}
	return res, nil
}

func TestCombineIgnoresNonCommitBranch(t *testing.T) {
	v := combine(t, []Event{
		ev(t, "e1", "A", 1, "refs/heads/main updated to c1\nrefs/heads/bad updated to tr\n"),
	}, nonCommitAncestry{dag: graph, bad: map[OID]bool{o("tr"): true}})
	if _, ok := v.Refs[r("refs/heads/bad")]; ok {
		t.Fatalf("non-commit branch shown: %v", v.Refs)
	}
	if len(v.Ignored) != 1 || v.Ignored[0].Ref != r("refs/heads/bad") ||
		v.Ignored[0].Reason != "it holds a non-commit, which a server would reject" {
		t.Fatalf("ignored = %v, want refs/heads/bad", v.Ignored)
	}
	if _, ok := v.Values()[r("refs/heads/bad")]; ok {
		t.Fatalf("non-commit branch has a value: %v", v.Values())
	}
}

// TestIgnoredSkipsRenamedOriginal: a non-commit on a ref that is still shown
// renamed does not warn again.
func TestIgnoredSkipsRenamedOriginal(t *testing.T) {
	v := combine(t, []Event{
		ev(t, "e1", "A", 1, "refs/heads/feature updated to c1\n"),
		ev(t, "e2", "B", 2, "refs/heads/feature/x updated to c2\n"),
		ev(t, "e3", "A", 3, "refs/heads/feature updated to tr\n"),
	}, nonCommitAncestry{dag: graph, bad: map[OID]bool{o("tr"): true}})
	if len(v.Renamed) != 1 || v.Renamed[0].Name != r("refs/heads/feature") {
		t.Fatalf("renamed = %v, want refs/heads/feature", v.Renamed)
	}
	if len(v.Ignored) != 0 {
		t.Fatalf("ignored = %v, want none for a renamed original", v.Ignored)
	}
}

func TestCombineCommitsError(t *testing.T) {
	_, err := Combine([]Event{ev(t, "e1", "A", 1, "refs/heads/main updated to c1\n")}, errorAncestry{graph})
	if err == nil || err.Error() != "boom" {
		t.Fatalf("Combine error = %v, want boom", err)
	}
}

type errorAncestry struct{ dag }

func (errorAncestry) Commits([]OID) (map[OID]bool, error) { return nil, errors.New("boom") }

func TestViewTieBreaksByEventID(t *testing.T) {
	events := []Event{
		ev(t, "e2", "A", 1, "refs/heads/main updated to c2\n"),
		ev(t, "e1", "A", 1, "refs/heads/main updated to d2\n"),
	}
	a := combine(t, events, graph)
	b := combine(t, []Event{events[1], events[0]}, graph)
	if !maps.Equal(a.Values(), b.Values()) {
		t.Fatalf("views differ: %v vs %v", a.Values(), b.Values())
	}
	if a.Refs[r("refs/heads/main")].Live()[0].ID != "e1" || b.Refs[r("refs/heads/main")].Live()[0].ID != "e1" {
		t.Fatalf("winner = %q / %q, want e1", a.Refs[r("refs/heads/main")].Live()[0].ID, b.Refs[r("refs/heads/main")].Live()[0].ID)
	}
}

func TestReplaces(t *testing.T) {
	rv := combine(t, []Event{
		ev(t, "e1", "A", 1, "refs/heads/main updated to c2\n"), // shown
		ev(t, "f1", "B", 1, "refs/heads/main updated to c1\n"), // hidden
		ev(t, "g1", "C", 1, "refs/heads/main updated to d2\n"), // live, contained by m
		ev(t, "h1", "D", 1, "refs/heads/main updated to x2\n"), // live, not contained by m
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
	rv := combine(t, []Event{
		ev(t, "e1", "A", 2, "refs/heads/main updated to c2\n"), // winner
		ev(t, "f1", "B", 1, "refs/heads/main updated to d2\n"), // own, divergent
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
	rv := combine(t, []Event{ev(t, "e1", "A", 1, "refs/heads/main updated to c2\nrefs/tags/v updated to t2\n")}, graph).Refs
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
	v := combine(t, []Event{event}, graph)
	d := time.Since(start)
	if d >= time.Second {
		t.Fatalf("combining 20000 refs took %v", d)
	}
	if len(v.Refs) != 20000 || len(v.Names) != 0 || len(v.Dropped) != 0 {
		t.Fatalf("refs = %d, names = %d, dropped = %d", len(v.Refs), len(v.Names), len(v.Dropped))
	}
	t.Logf("combining 20000 refs took %v", d)
}
