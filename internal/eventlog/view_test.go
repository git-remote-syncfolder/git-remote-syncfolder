package eventlog

import (
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/object"
)

// dag is a fake ancestry: commits with their parents, and tags peeled to commits.
type dag struct {
	parents map[object.ID][]object.ID
	peel    map[object.ID][]object.ID
}

func (d dag) IsAncestor(a, b object.ID) bool {
	a, b = d.commit(a), d.commit(b)
	if a == (object.ID{}) || b == (object.ID{}) {
		return false
	}
	return a == b || slices.ContainsFunc(d.parents[b], func(p object.ID) bool { return d.IsAncestor(a, p) })
}

func (d dag) Independent(values []object.ID) []object.ID {
	var res []object.ID
	seen := map[object.ID]bool{}
	for _, v := range values {
		if seen[v] {
			continue
		}
		seen[v] = true
		if !slices.ContainsFunc(values, func(w object.ID) bool { return d.commit(v) != d.commit(w) && d.IsAncestor(v, w) }) {
			res = append(res, v)
		}
	}
	return res
}

func (d dag) commit(v object.ID) object.ID {
	if c, ok := d.peel[v]; ok {
		return c[0]
	}
	if _, ok := d.parents[v]; ok {
		return v
	}
	return object.ID{}
}

// o returns the object ID that stands for name in these tests: name itself
// if it is one, else its bytes in hex padded with zeros; nameOf reverses it.
func o(name string) object.ID {
	if id, err := object.Parse(name, ""); err == nil {
		return id
	}
	if len(name) > 20 || strings.ContainsRune(name, 0) {
		panic("test object name too long or with NUL: " + name)
	}
	id, err := object.Parse((hex.EncodeToString([]byte(name)) + strings.Repeat("0", 40))[:40], "sha1")
	if err != nil {
		panic(err)
	}
	return id
}

// nameOf returns the name an object value stands for, or the value itself.
func nameOf(v Value) string {
	id, ok := v.OID()
	if !ok {
		return v.String()
	}
	s := id.String()
	for strings.HasSuffix(s, "00") {
		s = s[:len(s)-2]
	}
	if b, err := hex.DecodeString(s); err == nil && len(b) <= 20 && !strings.ContainsRune(string(b), 0) && o(string(b)) == id {
		return string(b)
	}
	return id.String()
}

// r builds a test ref without parsing.
func r(s string) RefName    { return RefName{name: s} }
func obj(s string) Value    { return Value{kind: valueObject, oid: o(s)} }
func symref(s string) Value { return Value{kind: valueSymref, ref: r(s)} }
func testRefs(vals ...string) []object.ID {
	ids := make([]object.ID, len(vals))
	for i, v := range vals {
		ids[i] = o(v)
	}
	return ids
}

// graph: c1 ← c2 ← c3, c1 ← d2, c1 ← x2, m merges c2 and d2; tags t1..t3 on c1..c3; tr is a tree.
var graph = dag{
	parents: map[object.ID][]object.ID{o("c1"): nil, o("c2"): testRefs("c1"), o("c3"): testRefs("c2"), o("d2"): testRefs("c1"), o("x2"): testRefs("c1"), o("m"): testRefs("c2", "d2")},
	peel:    map[object.ID][]object.ID{o("t1"): testRefs("c1"), o("t2"): testRefs("c2"), o("t3"): testRefs("c3")},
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
		got[ref.String()] = nameOf(rv.live[0].Value)
	}
	for name, c := range v.Conflicts {
		got[name.String()] = nameOf(c.Value)
	}
	if !maps.Equal(got, want) {
		t.Fatalf("view %v, want %v", got, want)
	}
}

// checkClash checks that ref, which clashes with clash, is the conflict ref
// name with value.
func checkClash(t *testing.T, v View, ref, clash, name, value string) {
	t.Helper()
	c, ok := v.Conflicts[r(name)]
	if !ok || c.Ref.String() != ref || c.Clash.String() != clash {
		t.Fatalf("conflict ref %s of %s clashing with %s not found: %v", name, ref, clash, v.Conflicts)
	}
	if got := nameOf(c.Value); got != value {
		t.Fatalf("%s value = %s, want %s", name, got, value)
	}
}

func TestViewSingleAndReplaced(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/heads/main updated to c1\nrefs/heads/old updated to c1\n"),
		ev(t, "e2", "A", 2, "refs/heads/main updated to c2, replaces e1\nrefs/heads/old deleted, replaces e1\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/main": "c2"})
	if n := len(v.Refs[r("refs/heads/main")].candidates); n != 1 {
		t.Fatalf("%d candidates", n)
	}
}

func TestViewHidesContainedEntries(t *testing.T) {
	v := Combine([]Event{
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
	// B is newest and wins; A's entry is a conflict ref, its own ID too.
	checkView(t, Combine(events, graph), map[string]string{"refs/heads/main": "d2", "refs/heads/sync-conflict/A/main": "c2"})
}

// TestViewConflictRefUsesShortID: a conflict ref name holds the first
// eight characters of the checkout ID.
func TestViewConflictRefUsesShortID(t *testing.T) {
	events := []Event{
		ev(t, "e1", "0123456789abcdef0123456789abcdef", 1, "refs/heads/main updated to c2\n"),
		ev(t, "f1", "fedcba9876543210fedcba9876543210", 2, "refs/heads/main updated to d2\n"),
	}
	checkView(t, Combine(events, graph), map[string]string{"refs/heads/main": "d2", "refs/heads/sync-conflict/01234567/main": "c2"})
}

// TestViewShortIDCollisionDropped: two losers whose IDs share the first eight
// characters would get one name; the older one is not shown.
func TestViewShortIDCollisionDropped(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "0123456711111111", 1, "refs/heads/main updated to c2\n"),
		ev(t, "f1", "0123456722222222", 2, "refs/heads/main updated to d2\n"),
		ev(t, "g1", "B", 3, "refs/heads/main updated to x2\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/main": "x2", "refs/heads/sync-conflict/01234567/main": "d2"})
	if len(v.Dropped) != 1 || v.Dropped[0].ConflictRef.String() != "refs/heads/sync-conflict/01234567/main" || nameOf(v.Dropped[0].Value) != "c2" {
		t.Fatalf("dropped = %v, want the older c2", v.Dropped)
	}
}

func TestIsConflict(t *testing.T) {
	for name, want := range map[string]bool{
		"refs/heads/sync-conflict/A/main": true,
		"refs/heads/Sync-Conflict/A/main": true,
		"refs/heads/ſync-conflict/A/main": true,
		"refs/heads/sync-conflict":        true,
		"refs/sync-conflict/A/stash":      true,
		"refs/heads/a/sync-conflict":      true,
		"refs/heads/sync-conflicts/A":     false,
		"refs/heads/main":                 false,
	} {
		if got := r(name).IsConflict(); got != want {
			t.Errorf("IsConflict(%s) = %v, want %v", name, got, want)
		}
	}
}

func TestViewConflictTieBreaksByCheckout(t *testing.T) {
	events := []Event{
		ev(t, "e1", "A", 1, "refs/heads/main updated to c2\n"),
		ev(t, "f1", "B", 1, "refs/heads/main updated to d2\n"),
	}
	checkView(t, Combine(events, graph), map[string]string{"refs/heads/main": "c2", "refs/heads/sync-conflict/B/main": "d2"})
}

func TestViewNeverHidesRewrite(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/heads/main updated to c1, force\n"),
		ev(t, "f1", "B", 2, "refs/heads/main updated to c2\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/main": "c2", "refs/heads/sync-conflict/A/main": "c1"})
}

func TestViewSameValueCountsOnce(t *testing.T) {
	events := []Event{
		ev(t, "e1", "A", 1, "refs/heads/main updated to c2\n"),
		ev(t, "f1", "B", 2, "refs/heads/main updated to c2\n"),
	}
	checkView(t, Combine(events, graph), map[string]string{"refs/heads/main": "c2"})
	events = append(events, ev(t, "g1", "C", 3, "refs/heads/main updated to d2\n"))
	checkView(t, Combine(events, graph), map[string]string{"refs/heads/main": "d2", "refs/heads/sync-conflict/A/main": "c2", "refs/heads/sync-conflict/B/main": "c2"})
}

func TestViewUpdateBeatsConcurrentDelete(t *testing.T) {
	events := []Event{
		ev(t, "e1", "A", 1, "refs/heads/main updated to c1\n"),
		ev(t, "e2", "A", 2, "refs/heads/main deleted, replaces e1\n"),
	}
	checkView(t, Combine(events, graph), map[string]string{})
	events = append(events, ev(t, "f1", "B", 1, "refs/heads/main updated to c1\n"))
	checkView(t, Combine(events, graph), map[string]string{"refs/heads/main": "c1"})
}

func TestViewPeelsTagsOnly(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/tags/v updated to t1\nrefs/tags/w updated to tr\n"),
		ev(t, "f1", "B", 2, "refs/tags/v updated to t2\nrefs/tags/w updated to c1\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/tags/v": "t2", "refs/tags/w": "c1", "refs/tags/sync-conflict/A/w": "tr"})
}

func TestViewHeadHasNoConflictRefs(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/heads/main updated to c1\n"),
		ev(t, "e2", "B", 2, "refs/heads/dev updated to c2\n"),
		ev(t, "f1", "A", 1, "HEAD updated to refs/heads/main\n"),
		ev(t, "f2", "B", 2, "HEAD updated to refs/heads/dev\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/main": "c1", "refs/heads/dev": "c2", "HEAD": "refs/heads/dev"})
}

func TestViewOlderCaseVariantIsConflictRef(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/heads/Topic updated to c1\n"),
		ev(t, "f1", "B", 2, "refs/heads/topic updated to c2\n"),
	}, graph)
	// c1 is an ancestor of c2, but Topic and topic are different branches.
	checkView(t, v, map[string]string{"refs/heads/topic": "c2", "refs/heads/sync-conflict/A/Topic": "c1"})
	checkClash(t, v, "refs/heads/Topic", "refs/heads/topic", "refs/heads/sync-conflict/A/Topic", "c1")
	if got := v.Refs[r("refs/heads/topic")].Replaces(obj("c3"), "", graph); !slices.Equal(got, []string{"f1"}) {
		t.Fatalf("push to topic replaces %v, want only f1", got)
	}
}

// TestViewConflictRefDoesNotOverwriteRef: a newer real ref named like a
// conflict ref, which a log can hold though pushes refuse it, keeps its
// name; the conflict ref is not shown.
func TestViewConflictRefDoesNotOverwriteRef(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/heads/main updated to c2\n"),
		ev(t, "e2", "B", 3, "refs/heads/main updated to d2\n"),
		ev(t, "e3", "C", 2, "refs/heads/sync-conflict/A/main updated to x2\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/main": "d2", "refs/heads/sync-conflict/A/main": "x2"})
	if len(v.Dropped) != 1 || v.Dropped[0].ConflictRef.String() != "refs/heads/sync-conflict/A/main" || nameOf(v.Dropped[0].Value) != "c2" {
		t.Fatalf("dropped = %v, want the conflict entry c2", v.Dropped)
	}
}

func TestViewConflictRefDFDoesNotBrick(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/heads/main updated to c2\n"),
		ev(t, "e2", "B", 3, "refs/heads/main updated to d2\n"),
		ev(t, "e3", "C", 2, "refs/heads/sync-conflict/A/main/x updated to x2\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/main": "d2", "refs/heads/sync-conflict/A/main/x": "x2"})
	if len(v.Dropped) != 1 || v.Dropped[0].ConflictRef.String() != "refs/heads/sync-conflict/A/main" {
		t.Fatalf("dropped = %v, want the conflict entry", v.Dropped)
	}
	// A conflict ref not shown is not advertised for push.
	if _, ok := v.PushTargets()[v.Dropped[0].ConflictRef]; ok {
		t.Fatalf("not shown %s advertised for push", v.Dropped[0].ConflictRef)
	}
}

func TestViewHeadDroppedWithClashingTarget(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/heads/main updated to c1\n"),
		ev(t, "e2", "B", 2, "refs/heads/Main updated to d2\n"),
		ev(t, "e3", "C", 3, "HEAD updated to refs/heads/main\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/Main": "d2", "refs/heads/sync-conflict/A/main": "c1"})
	checkClash(t, v, "refs/heads/main", "refs/heads/Main", "refs/heads/sync-conflict/A/main", "c1")
	if !slices.ContainsFunc(v.Ignored, func(ig Ignored) bool {
		return ig.Ref == Head && ig.Reason == "HEAD points to refs/heads/main, which is not shown"
	}) {
		t.Fatalf("ignored = %v, want the dropped HEAD target", v.Ignored)
	}
}

func TestViewHeadDroppedWithDeletedTarget(t *testing.T) {
	v := Combine([]Event{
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
		{"short newest", "refs/heads/feature", "refs/heads/feature/x", "refs/heads/feature updated to c1\n", "refs/heads/feature/x updated to c2\n", map[string]string{"refs/heads/feature/x": "c2", "refs/heads/sync-conflict/A/feature": "c1"}, "refs/heads/sync-conflict/A/feature"},
		{"long newest", "refs/heads/feature/x", "refs/heads/feature", "refs/heads/feature/x updated to c1\n", "refs/heads/feature updated to c2\n", map[string]string{"refs/heads/feature": "c2", "refs/heads/sync-conflict/A/feature/x": "c1"}, "refs/heads/sync-conflict/A/feature/x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := Combine([]Event{
				ev(t, "e1", "A", 1, tc.msg1),
				ev(t, "f1", "B", 2, tc.msg2),
			}, graph)
			checkView(t, v, tc.want)
			checkClash(t, v, tc.name1, tc.name2, tc.shown, "c1")
		})
	}
}

func TestViewClashExamples(t *testing.T) {
	for _, tc := range []struct {
		name, ref1, ref2, shown string
	}{
		{"team", "refs/heads/team/alice/Topic", "refs/heads/Team/alice/Topic", "refs/heads/sync-conflict/A/team/alice/Topic"},
		{"stash", "refs/stash", "refs/Stash", "refs/sync-conflict/A/stash"},
		{"leading dir", "refs/heads/Feature/x", "refs/heads/feature/y", "refs/heads/sync-conflict/A/Feature/x"},
		{"simple fold", "refs/heads/s", "refs/heads/ſ", "refs/heads/sync-conflict/A/s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := Combine([]Event{
				ev(t, "e1", "A", 1, tc.ref1+" updated to c1\n"),
				ev(t, "f1", "B", 2, tc.ref2+" updated to c2\n"),
			}, graph)
			checkClash(t, v, tc.ref1, tc.ref2, tc.shown, "c1")
			if got := nameOf(v.Values()[r(tc.shown)]); got != "c1" {
				t.Fatalf("%s = %s, want c1", tc.shown, got)
			}
		})
	}
}

func TestViewClashingConflictRefDropped(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/heads/Feature/x updated to c1\n"),
		ev(t, "e2", "B", 2, "refs/heads/feature/y updated to c2\n"),
		ev(t, "e3", "C", 3, "refs/heads/sync-conflict/A/Feature/x updated to c3\n"),
	}, graph)
	checkView(t, v, map[string]string{"refs/heads/feature/y": "c2", "refs/heads/sync-conflict/A/Feature/x": "c3"})
	d := v.Dropped
	if len(d) != 1 || d[0].ConflictRef.String() != "refs/heads/sync-conflict/A/Feature/x" || d[0].Ref.String() != "refs/heads/Feature/x" ||
		d[0].Clash.String() != "refs/heads/feature/y" || d[0].Kept.String() != "refs/heads/sync-conflict/A/Feature/x" {
		t.Fatalf("dropped = %v, want Feature/x's conflict ref", d)
	}
	if clash, ok := v.Clash(r("refs/heads/Feature/x")); !ok || clash.String() != "refs/heads/feature/y" {
		t.Fatalf("Clash(Feature/x) = %v, %v, want feature/y", clash, ok)
	}
}

func TestViewIgnoresObjectHEAD(t *testing.T) {
	v := Combine([]Event{ev(t, "e1", "A", 1, "HEAD updated to c1\n")}, graph)
	if _, ok := v.Values()[Head]; ok {
		t.Fatalf("Values kept an object HEAD: %v", v.Values())
	}
	if len(v.Ignored) != 1 || v.Ignored[0].Ref != Head || v.Ignored[0].Reason != "HEAD holds an object, not a branch" {
		t.Fatalf("ignored = %v, want the object HEAD", v.Ignored)
	}
	v = Combine([]Event{
		ev(t, "e0", "A", 1, "refs/heads/main updated to c1\n"),
		ev(t, "e2", "A", 2, "HEAD updated to refs/heads/main\n"),
	}, graph)
	if got := nameOf(v.Values()[Head]); got != "refs/heads/main" {
		t.Fatalf("Values HEAD = %q, want the symref", got)
	}
	// An object HEAD is absent, so a symref still shows.
	v = Combine([]Event{
		ev(t, "e0", "A", 1, "refs/heads/main updated to c1\n"),
		ev(t, "e1", "A", 3, "HEAD updated to c1\n"),
		ev(t, "e2", "B", 2, "HEAD updated to refs/heads/main\n"),
	}, graph)
	if got := nameOf(v.Values()[Head]); got != "refs/heads/main" {
		t.Fatalf("Values HEAD = %q, want the symref past the object", got)
	}
	if len(v.Ignored) != 0 {
		t.Fatalf("ignored = %v, want none while HEAD is shown", v.Ignored)
	}
}

func TestPushTargetsIncludeClashingRefs(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 1, "refs/heads/feature updated to c1\n"),
		ev(t, "e2", "B", 2, "refs/heads/feature/x updated to c2\n"),
	}, graph)
	targets := v.PushTargets()
	if got := nameOf(targets[r("refs/heads/feature")]); got != "c1" {
		t.Fatalf("original ref = %q, want c1", got)
	}
	if got := nameOf(targets[r("refs/heads/feature/x")]); got != "c2" {
		t.Fatalf("shown ref = %q, want c2", got)
	}

	v = Combine([]Event{
		ev(t, "e1", "A", 1, "refs/heads/Feature/x updated to c1\n"),
		ev(t, "e2", "B", 2, "refs/heads/feature/y updated to c2\n"),
		ev(t, "e3", "C", 3, "refs/heads/sync-conflict/A/Feature/x updated to c3\n"),
	}, graph)
	if got := nameOf(v.PushTargets()[r("refs/heads/Feature/x")]); got != "c1" {
		t.Fatalf("dropped original = %q, want c1", got)
	}
	if got := nameOf(v.Ref(r("refs/heads/Feature/x")).Live()[0].Value); got != "c1" {
		t.Fatalf("dropped view = %q, want c1", got)
	}
}

// TestPushTargetsKeepSpecificConflictValue: a real branch named like a
// conflict ref keeps its own value over the conflict ref that is not
// shown.
func TestPushTargetsKeepSpecificConflictValue(t *testing.T) {
	v := Combine([]Event{
		ev(t, "e1", "A", 2, "refs/heads/main updated to c2\n"),
		ev(t, "e2", "B", 1, "refs/heads/main updated to d2\n"),
		ev(t, "e3", "C", 3, "refs/heads/sync-conflict/B/main updated to c3\n"),
	}, graph)
	targets := v.PushTargets()
	if got := nameOf(targets[r("refs/heads/main")]); got != "c2" {
		t.Fatalf("main = %q, want c2", got)
	}
	if got := nameOf(targets[r("refs/heads/sync-conflict/B/main")]); got != "c3" {
		t.Fatalf("real sync-conflict/B/main = %q, want c3", got)
	}
}

func TestViewTieBreaksByEventID(t *testing.T) {
	events := []Event{
		ev(t, "e2", "A", 1, "refs/heads/main updated to c2\n"),
		ev(t, "e1", "A", 1, "refs/heads/main updated to d2\n"),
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
	rv := Combine([]Event{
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
	rv := Combine([]Event{ev(t, "e1", "A", 1, "refs/heads/main updated to c2\nrefs/tags/v updated to t2\n")}, graph).Refs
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
	if len(v.Refs) != 20000 || len(v.Conflicts) != 0 || len(v.Dropped) != 0 {
		t.Fatalf("refs = %d, conflicts = %d, dropped = %d", len(v.Refs), len(v.Conflicts), len(v.Dropped))
	}
	t.Logf("combining 20000 refs took %v", d)
}

// TestReplacedEarliestDate: an entry replaced by several pushes keeps the date
// of the earliest one.
func TestReplacedEarliestDate(t *testing.T) {
	replaced := Replaced([]Event{
		ev(t, "e1", "A", 1, "refs/heads/main updated to c1\n"),
		ev(t, "f1", "B", 5, "refs/heads/main updated to c2, replaces e1\n"),
		ev(t, "g1", "C", 3, "refs/heads/main updated to c3, replaces e1\n"),
	})
	k := EntryKey{"e1", "refs/heads/main"}
	if got := replaced[k]; got != 3 {
		t.Fatalf("replaced %v = %d, want 3", k, got)
	}
}

// TestRevives: tips may be merged unless only some of them build on an entry
// that a force push or a delete dropped.
func TestRevives(t *testing.T) {
	const ref = "refs/heads/main "
	base := ev(t, "e0", "a", 0, ref+"updated to c0")
	for name, tc := range map[string]struct {
		live   []string
		events []Event
		want   bool
	}{
		"ordinary pushes": {[]string{"x", "y"}, []Event{
			ev(t, "x", "a", 1, ref+"updated to c1, replaces e0"),
			ev(t, "y", "b", 2, ref+"updated to c2, replaces e0")}, false},
		"unseen force push": {[]string{"f", "y"}, []Event{
			ev(t, "f", "a", 1, ref+"updated to c1, force, replaces e0"),
			ev(t, "y", "b", 2, ref+"updated to c2, replaces e0")}, true},
		"push on a force push the other did not see": {[]string{"x", "y"}, []Event{
			ev(t, "f", "a", 1, ref+"updated to c1, force, replaces e0"),
			ev(t, "x", "a", 2, ref+"updated to c3, replaces f"),
			ev(t, "y", "b", 2, ref+"updated to c2, replaces e0")}, true},
		"both build on the force push": {[]string{"x", "y"}, []Event{
			ev(t, "f", "a", 1, ref+"updated to c1, force, replaces e0"),
			ev(t, "x", "a", 2, ref+"updated to c3, replaces f"),
			ev(t, "y", "b", 2, ref+"updated to c2, replaces f")}, false},
		"branch deleted and created again": {[]string{"x", "y"}, []Event{
			ev(t, "d", "a", 1, ref+"deleted, replaces e0"),
			ev(t, "x", "a", 2, ref+"updated to c3"),
			ev(t, "y", "b", 2, ref+"updated to c2, replaces e0")}, true},
		"push on a deleted conflict": {[]string{"x", "y"}, []Event{
			ev(t, "l", "b", 1, ref+"updated to c4, replaces e0"),
			ev(t, "x", "a", 1, ref+"updated to c3, replaces e0"),
			ev(t, "d", "a", 2, ref+"deleted, replaces l"),
			ev(t, "y", "b", 2, ref+"updated to c2, replaces l")}, true},
		"after an unrelated deleted conflict": {[]string{"x", "y"}, []Event{
			ev(t, "l", "b", 1, ref+"updated to c4, replaces e0"),
			ev(t, "d", "a", 2, ref+"deleted, replaces l"),
			ev(t, "x", "a", 3, ref+"updated to c3, replaces e0"),
			ev(t, "y", "b", 3, ref+"updated to c2, replaces e0")}, false},
	} {
		t.Run(name, func(t *testing.T) {
			var live []Entry
			for i := range tc.events {
				if slices.Contains(tc.live, tc.events[i].ID) {
					live = append(live, Entry{&tc.events[i], tc.events[i].Changes[0]})
				}
			}
			if got, _ := Revives(append(tc.events, base), r("refs/heads/main"), live); got != tc.want {
				t.Fatalf("Revives = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestMergeable: only shown branches that diverged, without a rewrite and
// without a conflict ref that hides another one.
func TestMergeable(t *testing.T) {
	const b1, b2 = "bbbbbbbb1", "bbbbbbbb2" // checkouts with one short ID
	for name, tc := range map[string]struct {
		ref    string
		events []Event
		want   bool
	}{
		"diverged": {"refs/heads/main", []Event{
			ev(t, "x", "a", 2, "refs/heads/main updated to c1"),
			ev(t, "y", b1, 1, "refs/heads/main updated to c2")}, true},
		"same value": {"refs/heads/main", []Event{
			ev(t, "x", "a", 2, "refs/heads/main updated to c1"),
			ev(t, "y", b1, 1, "refs/heads/main updated to c1")}, false},
		"tag": {"refs/tags/v1", []Event{
			ev(t, "x", "a", 2, "refs/tags/v1 updated to c1"),
			ev(t, "y", b1, 1, "refs/tags/v1 updated to c2")}, false},
		"rewrite": {"refs/heads/main", []Event{
			ev(t, "x", "a", 2, "refs/heads/main updated to c1, force"),
			ev(t, "y", b1, 1, "refs/heads/main updated to c2")}, false},
		"hides another conflict ref": {"refs/heads/main", []Event{
			ev(t, "x", "a", 4, "refs/heads/main updated to c1"),
			ev(t, "y", b1, 3, "refs/heads/main updated to c2"),
			ev(t, "z", b2, 2, "refs/heads/main/sub updated to c3")}, false},
		"hides another conflict ref of its own": {"refs/heads/main", []Event{
			ev(t, "x", "a", 4, "refs/heads/main updated to c1"),
			ev(t, "y", b1, 3, "refs/heads/main updated to c2"),
			ev(t, "z", b2, 2, "refs/heads/main updated to c3")}, false},
	} {
		t.Run(name, func(t *testing.T) {
			v := Combine(tc.events, dag{parents: map[object.ID][]object.ID{o("c1"): nil, o("c2"): nil, o("c3"): nil}})
			if got := v.Mergeable(r(tc.ref)); got != tc.want {
				t.Fatalf("Mergeable = %v, want %v; view %v", got, tc.want, v)
			}
		})
	}
}

// TestRevivesReturnsAllDropped: also the values that the dropped one replaced,
// whose commits may be the only ones GC left.
func TestRevivesReturnsAllDropped(t *testing.T) {
	const ref = "refs/heads/main "
	events := []Event{
		ev(t, "e1", "a", 1, ref+"updated to c1"),
		ev(t, "e2", "a", 2, ref+"updated to c2, replaces e1"),
		ev(t, "f", "a", 3, ref+"updated to c3, force, replaces e2"),
		ev(t, "x", "a", 4, ref+"updated to c4, replaces f"),
		ev(t, "y", "b", 4, ref+"updated to c5"),
	}
	live := []Entry{{&events[3], events[3].Changes[0]}, {&events[4], events[4].Changes[0]}}
	revives, dropped := Revives(events, r("refs/heads/main"), live)
	var names []string
	for _, v := range dropped {
		names = append(names, nameOf(v))
	}
	slices.Sort(names)
	if revives || !slices.Equal(names, []string{"c1", "c2"}) {
		t.Fatalf("Revives = %v, %v, want c1 and c2 dropped", revives, names)
	}
}
