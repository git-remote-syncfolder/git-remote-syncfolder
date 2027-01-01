package folder

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// newObjects creates an independent commit with a unique blob and tree.
func (fx *packFixture) newObjects(name string) []string {
	t := fx.t
	t.Helper()
	blob, err := fx.g.Pipe(name+"\n", "hash-object", "-w", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	tree, err := fx.g.Pipe("100644 blob "+blob+"\tfile\n", "mktree")
	if err != nil {
		t.Fatal(err)
	}
	const date = "1700000000 +0000"
	commit, err := fx.g.With("GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@e", "GIT_AUTHOR_DATE="+date,
		"GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@e", "GIT_COMMITTER_DATE="+date).Pipe(name+"\n", "commit-tree", tree)
	if err != nil {
		t.Fatal(err)
	}
	return []string{blob, tree, commit}
}

// writeObjects stages and stores a pack of exactly ids, returning its name.
func (fx *packFixture) writeObjects(ids []string) string {
	fx.t.Helper()
	before := fx.packNames()
	if err := fx.f.WriteObjects(fx.g, fx.stage, strings.Join(ids, "\n")); err != nil {
		fx.t.Fatal(err)
	}
	for _, name := range fx.packNames() {
		if !slices.Contains(before, name) {
			return name
		}
	}
	return ""
}

// agePack sets one pack's modification time.
func (fx *packFixture) agePack(name string, at time.Time) {
	fx.t.Helper()
	if err := os.Chtimes(fx.f.Path("objects", "pack", name), at, at); err != nil {
		fx.t.Fatal(err)
	}
}

// objectSet returns the IDs the store makes visible.
func (fx *packFixture) objectSet() map[string]bool {
	m := map[string]bool{}
	for _, id := range fx.objects() {
		m[id] = true
	}
	return m
}

// TestMergeFutureInput: a future-dated input is replaced by the new pack and
// is not an input on the next run.
func TestMergeFutureInput(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	for i := range 8 {
		fx.writePack(fmt.Sprintf("c%d", i))
	}
	names := fx.packNames()
	future := time.Now().Add(24 * time.Hour)
	fx.agePack(names[0], future)
	if err := fx.afterPush(); err != nil {
		t.Fatal(err)
	}
	var merged string
	for _, name := range fx.packNames() {
		if !slices.Contains(names, name) {
			merged = name
		}
	}
	if merged == "" {
		t.Fatal("no merge")
	}
	info, err := os.Stat(fx.f.Path("objects", "pack", merged))
	if err != nil {
		t.Fatal(err)
	}
	if info.ModTime().Before(future.Add(-time.Second)) {
		t.Fatalf("new pack at %v, want at least %v", info.ModTime(), future)
	}
	count := fx.packCount()
	if err := fx.afterPush(); err != nil {
		t.Fatal(err)
	}
	if got := fx.packCount(); got != count {
		t.Fatalf("packs = %d after a second run, want %d", got, count)
	}
}

// mustClean runs the cleanup and returns its report.
func (fx *packFixture) mustClean(uploadsDone bool) Report {
	fx.t.Helper()
	r, err := fx.f.Cleanup(uploadsDone, false)
	if err != nil {
		fx.t.Fatal(err)
	}
	return r
}

// mustMerge merges small packs and returns the report.
func (fx *packFixture) mustMerge() Report {
	fx.t.Helper()
	r, err := fx.f.MergePacks(fx.id)
	if err != nil {
		fx.t.Fatal(err)
	}
	return r
}

// mustGC drops garbage from the packs older than now and returns the report.
func (fx *packFixture) mustGC(garbage []string) Report {
	fx.t.Helper()
	r, err := fx.f.DropGarbage(fx.id, garbage, time.Now(), false)
	if err != nil {
		fx.t.Fatal(err)
	}
	return r
}

// expect fails unless the store holds all of kept and nothing of gone.
func (fx *packFixture) expect(kept, gone []string) {
	fx.t.Helper()
	got := fx.objectSet()
	for _, id := range kept {
		if !got[id] {
			fx.t.Fatalf("object %s was lost", id)
		}
	}
	for _, id := range gone {
		if got[id] {
			fx.t.Fatalf("object %s is still there", id)
		}
	}
}

// mixedPack writes an old pack with kept objects and garbage.
func (fx *packFixture) mixedPack() (name string, kept, garbage []string) {
	fx.t.Helper()
	kept, garbage = fx.newObjects("kept"), fx.newObjects("garbage")
	name = fx.writeObjects(slices.Concat(kept, garbage))
	fx.agePack(name, time.Now().AddDate(-1, 0, 0))
	return name, kept, garbage
}

// TestCleanupFinishesGC: --gc copies what is needed into a new pack, and the
// first cleanup once that is a day old deletes the old pack with the garbage.
func TestCleanupFinishesGC(t *testing.T) {
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			fx := newPackFixture(t, format)
			old, kept, garbage := fx.mixedPack()
			r := fx.mustGC(garbage)
			if r.Rewritten.Count != 1 || r.Replaced.Count != 0 || len(r.Dropped) != len(garbage) {
				t.Fatalf("gc = %+v, want one pack rewritten", r)
			}
			if wait := time.Until(r.Until); wait < packExpire-time.Minute || wait > packExpire {
				t.Fatalf("until = %v, want in a day", r.Until)
			}
			for range 2 {
				if r := fx.mustClean(false); r.Replaced.Count != 0 {
					t.Fatalf("cleanup before the day is over = %+v", r)
				}
			}
			if r := fx.mustGC(garbage); r.Rewritten.Count != 0 || len(r.Dropped) != 0 {
				t.Fatalf("second gc = %+v, want nothing", r)
			}
			fx.expect(slices.Concat(kept, garbage), nil)
			fx.age()
			if r := fx.mustClean(false); r.Replaced.Count != 1 || slices.Contains(fx.packNames(), old) {
				t.Fatalf("cleanup a day later = %+v, want the old pack deleted", r)
			}
			fx.expect(kept, garbage)
			// The marker never reaches the checkout repo's own objects.
			own, err := filepath.Glob(fx.f.Path(fx.id+".git", "objects", "*", "*"))
			if err != nil || len(own) != 2 { // The empty tree and the alternates.
				t.Fatalf("checkout repo's objects = %v, %v", own, err)
			}
		})
	}
}

// TestMergeLeavesOutReplacedPacks: a merge never brings back the garbage of a
// pack that --gc replaced.
func TestMergeLeavesOutReplacedPacks(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	old, kept, garbage := fx.mixedPack()
	fx.mustGC(garbage)
	for i := range mergeAt {
		fx.writeObjects(fx.newObjects(fmt.Sprintf("push %d", i)))
	}
	if r := fx.mustMerge(); r.Merged.Count < mergeAt {
		t.Fatalf("report = %+v, want a merge", r)
	}
	if err := os.Remove(fx.f.Path("objects", "pack", strings.TrimSuffix(old, ".pack")+".idx")); err != nil {
		t.Fatal(err)
	}
	fx.expect(kept, garbage)
}

// TestPushAgainAfterGC: a push that would write a pack of the name --gc replaced
// gets another name, so no cleanup deletes it, whatever the file times.
func TestPushAgainAfterGC(t *testing.T) {
	for _, tc := range []struct{ format, when string }{
		{"sha1", "before the cleanup"}, {"sha1", "after the cleanup"}, {"sha256", "after the cleanup"},
	} {
		t.Run(tc.format+" "+tc.when, func(t *testing.T) {
			fx := newPackFixture(t, tc.format)
			old, kept, garbage := fx.mixedPack()
			fx.mustGC(garbage)
			if tc.when == "after the cleanup" {
				fx.mustClean(true)
			}
			all := slices.Concat(kept, garbage)
			again := fx.writeObjects(all)
			if again == "" || again == old {
				t.Fatalf("the pack pushed again is %q, want a new name", again)
			}
			fx.age()
			for range 3 {
				fx.mustClean(true)
			}
			fx.expect(all, nil)
		})
	}
}

// TestGCDeletesUselessPack: a pack of only garbage goes at once, but not if it is
// younger than the cutoff.
func TestGCDeletesUselessPack(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	kept, garbage := fx.newObjects("kept"), fx.newObjects("garbage")
	fx.writeObjects(kept)
	fx.writeObjects(garbage)
	r, err := fx.f.DropGarbage(fx.id, garbage, time.Now().AddDate(0, 0, -14), false)
	if err != nil || !reflect.DeepEqual(r, Report{}) {
		t.Fatalf("gc of a young pack = %+v, %v; want nothing", r, err)
	}
	fx.age()
	if r := fx.mustGC(garbage); r.Garbage.Count != 1 || r.Rewritten.Count != 0 {
		t.Fatalf("gc = %+v, want one pack deleted", r)
	}
	fx.expect(kept, garbage)
}

// TestGCRewritesIntoOnePack: several packs with garbage become one, even if they
// share objects, and dropped objects exclude those a young pack still has.
func TestGCRewritesIntoOnePack(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	shared, k1, k2 := fx.newObjects("shared"), fx.newObjects("k1"), fx.newObjects("k2")
	g1, g2 := fx.newObjects("g1"), fx.newObjects("g2")
	fx.writeObjects(slices.Concat(shared, k1, g1))
	fx.writeObjects(slices.Concat(shared, k2, g1, g2))
	fx.age()
	fx.agePack(fx.writeObjects(g2), time.Now().Add(time.Hour))
	before := fx.packCount()
	r := fx.mustGC(slices.Concat(g1, g2))
	if r.Rewritten.Count != 2 || fx.packCount() != before+1 {
		t.Fatalf("gc = %+v with %d packs, want two rewritten into one", r, fx.packCount())
	}
	if want := slices.Sorted(slices.Values(g1)); !slices.Equal(r.Dropped, want) {
		t.Fatalf("dropped = %v, want %v", r.Dropped, want)
	}
	fx.mustClean(true)
	fx.expect(slices.Concat(shared, k1, k2, g2), g1)
}

// TestUploadsDone: without the wait, a cleanup deletes redundant packs at once and
// names the young packs it relies on. It writes nothing, so repeating it is safe.
func TestUploadsDone(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	old, kept, garbage := fx.mixedPack()
	fx.mustGC(garbage)
	for i := range mergeAt {
		fx.writeObjects(fx.newObjects(fmt.Sprintf("push %d", i)))
	}
	names := slices.DeleteFunc(fx.packNames(), func(n string) bool { return n == old })
	r := fx.mustClean(true)
	if r.Replaced.Count != 1 || len(r.Uploads) != 1 || !slices.Contains(names, r.Uploads[0]) {
		t.Fatalf("cleanup = %+v, want the old pack deleted and the new one named", r)
	}
	if r := fx.mustClean(true); !reflect.DeepEqual(r, Report{}) || !slices.Equal(fx.packNames(), names) {
		t.Fatalf("second cleanup = %+v, want nothing", r)
	}
	fx.expect(kept, garbage)
}

// TestDryRun: a dry run reports what the real one then does, and changes nothing.
func TestDryRun(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	_, _, garbage := fx.mixedPack()
	useless := fx.newObjects("useless")
	fx.writeObjects(useless)
	for i := range mergeAt {
		fx.writeObjects(fx.newObjects(fmt.Sprintf("push %d", i)))
	}
	same := func(run func(dryRun bool) (Report, error)) {
		t.Helper()
		before := fx.packNames()
		plan, err := run(true)
		if err != nil {
			t.Fatal(err)
		}
		if got := fx.packNames(); !slices.Equal(got, before) {
			t.Fatalf("the dry run changed the packs: %v, want %v", got, before)
		}
		done, err := run(false)
		if err != nil {
			t.Fatal(err)
		}
		if plan.Rewritten.Count+plan.Replaced.Count == 0 || done.Until.Sub(plan.Until).Abs() > time.Minute {
			t.Fatalf("dry run = %+v, run = %+v", plan, done)
		}
		if done.Until = plan.Until; !reflect.DeepEqual(plan, done) {
			t.Fatalf("dry run = %+v, run = %+v", plan, done)
		}
	}
	same(func(dryRun bool) (Report, error) {
		return fx.f.DropGarbage(fx.id, slices.Concat(garbage, useless), time.Now(), dryRun)
	})
	same(func(dryRun bool) (Report, error) { return fx.f.Cleanup(true, dryRun) })
}

// TestMergeReusesPack: a merge equal to an existing older pack only makes that
// newer, so it replaces the inputs.
func TestMergeReusesPack(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	for i := range mergeAt {
		fx.writeObjects(fx.newObjects(fmt.Sprintf("push %d", i)))
	}
	inputs := fx.packNames()
	fx.mustMerge()
	for _, name := range fx.packNames() {
		if !slices.Contains(inputs, name) {
			fx.agePack(name, time.Now().Add(-time.Hour))
		}
	}
	if r := fx.mustMerge(); r.Merged.Count != mergeAt || fx.packCount() != mergeAt+1 {
		t.Fatalf("report = %+v with %d packs, want the merge reused", r, fx.packCount())
	}
	if r := fx.mustMerge(); r.Merged.Count != 0 {
		t.Fatalf("next report = %+v, want nothing", r)
	}
}

// view returns a dry run on packs, all with correct content.
func view(now time.Time, packs ...pack) *store {
	s := &store{now: now, packs: slices.Clone(packs), dryRun: true, checked: map[string]bool{}}
	for _, p := range packs {
		s.checked[p.name] = true
	}
	return s
}

func TestReplacement(t *testing.T) {
	now := time.Now()
	// at returns a pack of the given age; its marker is its name.
	at := func(age time.Duration, name, ids string) pack {
		return pack{name: name, ids: []byte(ids), hashLen: 1, mtime: now.Add(-age), marker: []byte(name)}
	}
	const day = packExpire
	for _, tc := range []struct {
		name     string
		packs    []pack
		replaced string // packs with a replacement
		deleted  string // packs a cleanup deletes
	}{
		{"holds all", []pack{at(day, "a", "123"), at(day, "b", "12"), at(day, "c", "4")}, "b", "b"},
		{"equal", []pack{at(day, "b", "12"), at(day, "a", "12")}, "b", "b"},
		{"marker", []pack{at(day, "a", "1b"), at(day, "b", "12")}, "b", "b"},
		{"chain", []pack{at(day, "a", "1bc"), at(day, "b", "12c"), at(day, "c", "123")}, "bc", "bc"},
		{"only together", []pack{at(day, "a", "1"), at(day, "b", "2"), at(day, "c", "12")}, "ab", "ab"},
		{"empty", []pack{at(day, "a", "1"), at(day, "b", "")}, "b", "b"},
		{"halves", []pack{at(day, "a", "13"), at(day, "b", "24"), at(day, "c", "12")}, "", ""},
		{"young", []pack{at(day-1, "a", "12"), at(day, "b", "1")}, "b", ""},
		{"future", []pack{at(-day, "a", "12"), at(day, "b", "1")}, "b", ""},
		{"older", []pack{at(2*day, "a", "12"), at(day, "b", "1")}, "", ""},
		{"older marker", []pack{at(2*day, "a", "1b"), at(day, "b", "12")}, "", ""},
		{"young and old", []pack{at(0, "a", "123"), at(day, "b", "12"), at(day, "c", "1")}, "bc", "c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := view(now, tc.packs...)
			replaced := ""
			for _, p := range tc.packs {
				if _, ok := s.replacement(p); ok {
					replaced += p.name
				}
			}
			if err := s.cleanup(false); err != nil {
				t.Fatal(err)
			}
			deleted := ""
			for _, p := range tc.packs {
				if !s.has(p) {
					deleted += p.name
				}
			}
			if replaced != tc.replaced || deleted != tc.deleted {
				t.Fatalf("replaced %q and deleted %q, want %q and %q", replaced, deleted, tc.replaced, tc.deleted)
			}
		})
	}
}

func TestSmallPacks(t *testing.T) {
	packs := func(n int, size int64) []pack {
		var ps []pack
		for i := range n {
			ps = append(ps, pack{name: fmt.Sprintf("%d-%d", size, i), ids: []byte{byte(size), byte(i)}, hashLen: 2, size: size})
		}
		return ps
	}
	for _, tc := range []struct {
		name  string
		packs []pack
		want  int64 // the size of the packs to merge
	}{
		{"too few", packs(7, 10), 0},
		{"eight", packs(8, 10), 10},
		{"lowest tier", slices.Concat(packs(8, 100), packs(8, 10)), 10},
		{"lowest full tier", slices.Concat(packs(7, 10), packs(8, 100)), 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := view(time.Now(), tc.packs...)
			clear(s.checked)
			if tc.want == 0 {
				// Nothing to merge reads no pack content.
				if got := s.smallPacks(); got != nil || len(s.checked) != 0 {
					t.Fatalf("smallPacks = %v, verified %v; want nothing", got, s.checked)
				}
				return
			}
			got := view(time.Now(), tc.packs...).smallPacks()
			if len(got) != mergeAt {
				t.Fatalf("smallPacks = %v, want eight", got)
			}
			for _, p := range got {
				if p.size != tc.want {
					t.Fatalf("smallPacks = %v, want size %d", got, tc.want)
				}
			}
		})
	}
}

// machine is a folder replica. A sync delivers each change to the other
// replicas, in any order but that of one file's changes.
type machine struct {
	*packFixture
	synced  map[string]bool     // files as of the last sync
	pending map[string][]func() // undelivered changes by file
}

// files returns the names of the store's files.
func (m *machine) files() map[string]bool {
	entries, err := os.ReadDir(m.f.Path("objects", "pack"))
	if err != nil {
		m.t.Fatal(err)
	}
	files := map[string]bool{}
	for _, e := range entries {
		files[e.Name()] = true
	}
	return files
}

// publish queues m's changes since the last sync for the other machines.
func (m *machine) publish(all []*machine) {
	now := m.files()
	for name := range now {
		if m.synced[name] {
			continue
		}
		path := m.f.Path("objects", "pack", name)
		data, err := os.ReadFile(path)
		if err != nil {
			m.t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			m.t.Fatal(err)
		}
		m.queue(all, name, func(to *machine) {
			if to.files()[name] {
				return
			}
			dst := to.f.Path("objects", "pack", name)
			if err := errors.Join(os.WriteFile(dst, data, 0o666), os.Chtimes(dst, info.ModTime(), info.ModTime())); err != nil {
				to.t.Fatal(err)
			}
			to.synced[name] = true
		})
	}
	for name := range m.synced {
		if !now[name] {
			m.queue(all, name, func(to *machine) {
				if err := os.Remove(to.f.Path("objects", "pack", name)); err != nil && !os.IsNotExist(err) {
					to.t.Fatal(err)
				}
				delete(to.synced, name)
			})
		}
	}
	m.synced = now
}

func (m *machine) queue(all []*machine, name string, change func(to *machine)) {
	for _, to := range all {
		if to != m {
			to.pending[name] = append(to.pending[name], func() { change(to) })
		}
	}
}

// receive delivers up to n pending changes in random order.
func (m *machine) receive(rng *rand.Rand, n int) {
	for ; n > 0 && len(m.pending) > 0; n-- {
		names := slices.Sorted(maps.Keys(m.pending))
		name := names[rng.IntN(len(names))]
		m.pending[name][0]()
		if m.pending[name] = m.pending[name][1:]; len(m.pending[name]) == 0 {
			delete(m.pending, name)
		}
	}
}

// TestMachinesLoseNothing: machines push, clean up and collect garbage while
// their files sync in any order. No needed object is lost, and garbage goes.
func TestMachinesLoseNothing(t *testing.T) {
	seeds := uint64(12)
	if testing.Short() {
		seeds = 2
	}
	for seed := range seeds {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewPCG(seed, 7))
			var all []*machine
			for range 3 {
				all = append(all, &machine{newPackFixture(t, "sha1"), map[string]bool{}, map[string][]func(){}})
			}
			var needed, garbage []string
			syncAll := func() {
				for _, m := range all {
					m.publish(all)
				}
				for _, m := range all {
					m.receive(rng, 1<<30)
				}
				for _, m := range all {
					m.expect(needed, nil)
				}
			}
			day := func() {
				syncAll()
				for _, m := range all {
					for name := range m.files() {
						path := m.f.Path("objects", "pack", name)
						info, err := os.Stat(path)
						if err != nil {
							t.Fatal(err)
						}
						old := info.ModTime().Add(-packExpire - time.Hour)
						if err := os.Chtimes(path, old, old); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			cutoff := func() time.Time { return time.Now().Add(-2 * packExpire) }
			for step := range 90 {
				m := all[rng.IntN(len(all))]
				switch n := rng.IntN(20); {
				case n < 10: // Push, with what other machines may push too.
					ids := m.newObjects(fmt.Sprintf("push %d", step))
					for _, o := range all {
						o.newObjects(fmt.Sprintf("push %d", step))
					}
					m.writeObjects(ids)
					if rng.IntN(3) == 0 {
						all[rng.IntN(len(all))].writeObjects(ids)
					}
					needed = append(needed, ids...)
					m.mustMerge()
					m.mustClean(false)
				case n < 12: // A force push makes objects garbage.
					if len(needed) > 0 {
						i := rng.IntN(len(needed))
						garbage = append(garbage, needed[i])
						needed = slices.Delete(needed, i, i+1)
					}
				case n < 14:
					if _, err := m.f.DropGarbage(m.id, garbage, cutoff(), false); err != nil {
						t.Fatal(err)
					}
				case n < 15:
					syncAll()
					m.mustClean(true)
					m.mustClean(true) // Repeating it is safe.
				case n < 17:
					day()
				default:
					m.publish(all)
					m.receive(rng, rng.IntN(8))
				}
			}
			for range 12 {
				day()
				if _, err := all[0].f.DropGarbage(all[0].id, garbage, cutoff(), false); err != nil {
					t.Fatal(err)
				}
			}
			syncAll()
			for _, m := range all {
				m.expect(needed, garbage)
				if !maps.Equal(m.files(), all[0].files()) {
					t.Fatal("the folders differ after the sync")
				}
				if got := m.packCount(); got > 4*mergeAt {
					t.Fatalf("%d packs are left", got)
				}
			}
		})
	}
}
