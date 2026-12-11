package folder

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// objects creates an independent commit with a unique blob and tree.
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
	commit, err := fx.g.With("GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@e",
		"GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@e").Pipe(name+"\n", "commit-tree", tree)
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

// TestDropGarbageDeletesGarbageAfterTwoRuns: a pack with kept and garbage objects
// first gets a new cover pack, then is deleted once that cover is old.
func TestDropGarbageDeletesGarbageAfterTwoRuns(t *testing.T) {
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			fx := newPackFixture(t, format)
			k0, k1, g1 := fx.newObjects("k0"), fx.newObjects("k1"), fx.newObjects("g1")
			now := time.Now()
			fx.writeObjects(k0)
			pack := fx.writeObjects(append(slices.Clone(k1), g1...))
			fx.agePack(pack, now.AddDate(-1, 0, 0))
			cutoff := now.AddDate(0, 0, -14)

			res, err := fx.f.DropGarbage(fx.id, format, g1, cutoff, false)
			if err != nil {
				t.Fatal(err)
			}
			if !res.WrotePack || res.DeletedPacks != 0 || res.PendingPacks != 1 {
				t.Fatalf("first run = %+v, want a new pack and one pending", res)
			}
			if res.DeleteAfter.Before(now.Add(packExpire - time.Minute)) {
				t.Fatalf("delete after %v, want at least a day", res.DeleteAfter)
			}
			for _, id := range g1 {
				if _, err := fx.f.Repo(fx.id).Run("cat-file", "-e", id); err != nil {
					t.Fatalf("first run deleted garbage %s", id)
				}
			}

			// A run a day later, with the new pack uploaded and old enough.
			fx.age()
			res, err = fx.f.DropGarbage(fx.id, format, g1, now, false)
			if err != nil {
				t.Fatal(err)
			}
			if res.DeletedPacks != 1 || res.PendingPacks != 0 || res.WrotePack {
				t.Fatalf("second run = %+v, want one pack deleted", res)
			}
			for _, id := range g1 {
				if _, err := fx.f.Repo(fx.id).Run("cat-file", "-e", id); err == nil {
					t.Fatalf("garbage %s survived the second run", id)
				}
			}
			for _, id := range slices.Concat(k0, k1) {
				if _, err := fx.f.Repo(fx.id).Run("cat-file", "-e", id); err != nil {
					t.Fatalf("kept object %s was deleted", id)
				}
			}
		})
	}
}

// TestDropGarbageMarkersStayOutOfCheckout: marker blobs reach the store's pack but
// never the synced checkout repo's objects.
func TestDropGarbageMarkersStayOutOfCheckout(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	g := fx.newObjects("g")
	k := fx.newObjects("k")
	fx.writeObjects(append(slices.Clone(g), k...))
	marker := func(n int) string { return fmt.Sprintf("%x", markerID(n, newHashForTest(t, "sha1"))) }
	storeHas := func(n int) bool {
		_, err := fx.f.Repo(fx.id).Run("cat-file", "-e", marker(n))
		return err == nil
	}
	now := time.Now()
	fx.age()
	if _, err := fx.f.DropGarbage(fx.id, "sha1", g, now, false); err != nil {
		t.Fatal(err)
	}
	if !storeHas(1) {
		t.Fatal("marker 1 is not in the store")
	}
	g2, k2 := fx.newObjects("g2"), fx.newObjects("k2")
	fx.writeObjects(append(slices.Clone(g2), k2...))
	fx.age()
	if _, err := fx.f.DropGarbage(fx.id, "sha1", g2, time.Now(), false); err != nil {
		t.Fatal(err)
	}
	if !storeHas(2) {
		t.Fatal("marker 2 is not in the store after a later run")
	}
	// Check the markers against the checkout repo with its store alternate hidden.
	alt := fx.f.Path(fx.id+".git", "objects", "info", "alternates")
	aside := alt + ".aside"
	if err := os.Rename(alt, aside); err != nil {
		t.Fatal(err)
	}
	defer os.Rename(aside, alt)
	for n := 1; n <= 2; n++ {
		if _, err := fx.f.Repo(fx.id).Run("cat-file", "-e", marker(n)); err == nil {
			t.Fatalf("marker %d is in the checkout repo's objects", n)
		}
	}
}

// newHashForTest returns the hash constructor of format.
func newHashForTest(t *testing.T, format string) func() hash.Hash {
	t.Helper()
	_, newHash, err := hashFormat(format)
	if err != nil {
		t.Fatal(err)
	}
	return newHash
}

// TestDropGarbageKeepsEveryKeptObject: on random stores, garbage sets and pack ages,
// DropGarbage and Compact never lose an object that is not garbage. Garbage-only
// packs go once they are old enough.
func TestDropGarbageKeepsEveryKeptObject(t *testing.T) {
	for seed := range uint64(8) {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, seed))
			fx := newPackFixture(t, "sha1")
			var all []string
			for i := range 5 {
				all = append(all, fx.newObjects(fmt.Sprintf("c%d", i))...)
			}
			var packs []string
			addPack := func(ids []string) {
				if name := fx.writeObjects(ids); name != "" {
					packs = append(packs, name)
				}
			}
			for range 1 + rng.IntN(5) {
				var ids []string
				for _, id := range all {
					if rng.IntN(2) == 0 {
						ids = append(ids, id)
					}
				}
				if len(ids) > 0 {
					addPack(ids)
				}
			}
			if len(packs) == 0 {
				addPack(all)
			}
			// A merge of random packs, as another machine would write it.
			if rng.IntN(2) == 0 {
				var ids []string
				for _, id := range all {
					if rng.IntN(2) == 0 {
						ids = append(ids, id)
					}
				}
				if len(ids) > 0 {
					addPack(ids)
				}
			}
			garbage := map[string]bool{}
			var garbageIDs []string
			for _, id := range all {
				if rng.IntN(3) == 0 {
					garbage[id] = true
					garbageIDs = append(garbageIDs, id)
				}
			}
			cutoff := time.Now().Add(-time.Duration(rng.IntN(3)) * time.Hour)
			for _, name := range packs {
				at := cutoff.Add(time.Duration(rng.IntN(3)-1) * time.Hour)
				fx.agePack(name, at)
			}
			kept := map[string]bool{}
			for id := range fx.objectSet() {
				if !garbage[id] {
					kept[id] = true
				}
			}
			// The garbage-only packs of this older view must eventually go.
			initial, err := fx.f.completePacks("sha1")
			if err != nil {
				t.Fatal(err)
			}
			garbageOnly := map[string]bool{}
			for _, p := range initial {
				only := len(p.ids) > 0 && p.mtime.Before(cutoff)
				for off := 0; off+p.hashLen <= len(p.ids); off += p.hashLen {
					if !garbage[hex.EncodeToString(p.ids[off:off+p.hashLen])] {
						only = false
						break
					}
				}
				if only {
					garbageOnly[p.name] = true
				}
			}
			check := func(when string) {
				t.Helper()
				got := fx.objectSet()
				for id := range kept {
					if !got[id] {
						t.Fatalf("%s: kept object %s was lost", when, id)
					}
				}
			}
			check("before")
			// The first run uses the garbage set of the older view.
			if _, err := fx.f.DropGarbage(fx.id, "sha1", garbageIDs, cutoff, false); err != nil {
				t.Fatal(err)
			}
			check("after drop")
			// Age the packs so Compact can act, and let another machine add one.
			fx.age()
			addPack(all)
			if err := fx.f.Compact(fx.id, "sha1"); err != nil {
				t.Fatal(err)
			}
			check("after compact")
			if _, err := fx.f.DropGarbage(fx.id, "sha1", garbageIDs, time.Now(), false); err != nil {
				t.Fatal(err)
			}
			check("after second drop")
			for name := range garbageOnly {
				if _, err := os.Stat(fx.f.Path("objects", "pack", name)); err == nil {
					t.Fatalf("garbage-only pack %s survived", name)
				}
			}
		})
	}
}

// TestDropGarbageDropsGarbageOnlyPacks: with all packs old, a pack of nothing but
// garbage goes in one run.
func TestDropGarbageDropsGarbageOnlyPacks(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	kept, garbage := fx.newObjects("kept"), fx.newObjects("garbage")
	fx.writeObjects(kept)
	pack := fx.writeObjects(garbage)
	now := time.Now()
	fx.age()
	res, err := fx.f.DropGarbage(fx.id, "sha1", garbage, now, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.DeletedPacks != 1 || res.WrotePack || res.PendingPacks != 0 {
		t.Fatalf("result = %+v, want the garbage pack deleted", res)
	}
	if _, err := os.Stat(fx.f.Path("objects", "pack", pack)); !os.IsNotExist(err) {
		t.Fatalf("garbage pack survived: %v", err)
	}
	for _, id := range kept {
		if _, err := fx.f.Repo(fx.id).Run("cat-file", "-e", id); err != nil {
			t.Fatalf("kept object %s was deleted", id)
		}
	}
}

// TestDropGarbageYoungPackStays: a pack younger than the cutoff is left alone.
func TestDropGarbageYoungPackStays(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	garbage := fx.newObjects("garbage")
	pack := fx.writeObjects(garbage)
	fx.agePack(pack, time.Now())
	res, err := fx.f.DropGarbage(fx.id, "sha1", garbage, time.Now().AddDate(0, 0, -14), false)
	if err != nil {
		t.Fatal(err)
	}
	if res.DeletedPacks != 0 || res.WrotePack || res.PendingPacks != 0 {
		t.Fatalf("result = %+v, want nothing", res)
	}
	if _, err := os.Stat(fx.f.Path("objects", "pack", pack)); err != nil {
		t.Fatalf("young pack was deleted: %v", err)
	}
}

// TestDropGarbageIgnoresUnverifiedCover: a corrupt earlier pack cannot hold a
// pending pack's kept objects; GC must write a new pack for them.
func TestDropGarbageIgnoresUnverifiedCover(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	k := fx.newObjects("k")
	filler := slices.Concat(fx.newObjects("f1"), fx.newObjects("f2"))
	g := fx.newObjects("g")
	older := fx.writeObjects(slices.Concat(slices.Clone(k), filler))
	pending := fx.writeObjects(slices.Concat(slices.Clone(k), g))
	now := time.Now()
	old := now.AddDate(-1, 0, 0)
	fx.agePack(older, old)
	fx.agePack(pending, old)
	restore := flipMiddle(t, fx.f.Path("objects", "pack", older))
	defer restore()
	fx.agePack(older, old)

	before := fx.packCount()
	res, err := fx.f.DropGarbage(fx.id, "sha1", g, now.AddDate(0, 0, -14), false)
	if err != nil {
		t.Fatal(err)
	}
	if !res.WrotePack || res.PendingPacks != 1 {
		t.Fatalf("result = %+v, want a new pack and one pending", res)
	}
	if got := fx.packCount(); got != before+1 {
		t.Fatalf("packs = %d, want one new", got)
	}
}

// TestDropGarbagePendingAfterVerifiedCovers: only a verified cover's age tells when
// a pending pack may go; a corrupt older pack must not.
func TestDropGarbagePendingAfterVerifiedCovers(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	k := fx.newObjects("k")
	g := fx.newObjects("g")
	young := fx.writeObjects(slices.Concat(slices.Concat(slices.Clone(k), fx.newObjects("f1")), fx.newObjects("f1b")))
	bad := fx.writeObjects(slices.Concat(slices.Concat(slices.Clone(k), fx.newObjects("f2")), fx.newObjects("f2b")))
	pending := fx.writeObjects(slices.Concat(slices.Clone(k), g))
	now := time.Now()
	fx.agePack(pending, now.AddDate(-1, 0, 0))
	fx.agePack(bad, now.AddDate(-1, 0, 0))
	fx.agePack(young, now)
	restore := flipMiddle(t, fx.f.Path("objects", "pack", bad))
	defer restore()
	fx.agePack(bad, now.AddDate(-1, 0, 0))

	res, err := fx.f.DropGarbage(fx.id, "sha1", g, now.AddDate(0, 0, -14), false)
	if err != nil {
		t.Fatal(err)
	}
	if res.WrotePack || res.PendingPacks != 1 {
		t.Fatalf("result = %+v, want one pending and no new pack", res)
	}
	if res.DeleteAfter.Before(now.Add(packExpire - time.Hour)) {
		t.Fatalf("delete after %v, want the verified young cover's age", res.DeleteAfter)
	}
}

// TestCombineLeavesOutCoveredObjects: a new garbage-dropping pack omits the
// objects a valid cover of an input already keeps.
func TestCombineLeavesOutCoveredObjects(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	k1, k2, g := fx.newObjects("k1"), fx.newObjects("k2"), fx.newObjects("g")
	filler := slices.Concat(fx.newObjects("f1"), fx.newObjects("f2"), fx.newObjects("f3"))
	cover := fx.writeObjects(slices.Concat(slices.Clone(k1), filler))
	input := fx.writeObjects(slices.Concat(slices.Clone(k1), k2, g))
	now := time.Now()
	fx.agePack(cover, now)
	fx.agePack(input, now.AddDate(-1, 0, 0))
	before := fx.packNames()
	res, err := fx.f.DropGarbage(fx.id, "sha1", g, now.AddDate(0, 0, -14), false)
	if err != nil {
		t.Fatal(err)
	}
	if !res.WrotePack || res.PendingPacks != 1 {
		t.Fatalf("result = %+v, want one new pack and one pending", res)
	}
	after, err := fx.f.completePacks("sha1")
	if err != nil {
		t.Fatal(err)
	}
	var merged *pack
	for i := range after {
		if !slices.Contains(before, after[i].name) {
			merged = &after[i]
		}
	}
	if merged == nil {
		t.Fatal("no new pack")
	}
	for _, id := range k1 {
		if packHasID(t, *merged, id) {
			t.Fatalf("new pack kept covered object %s", id)
		}
	}
	for _, id := range k2 {
		if !packHasID(t, *merged, id) {
			t.Fatalf("new pack lacks needed object %s", id)
		}
	}
	for _, id := range g {
		if packHasID(t, *merged, id) {
			t.Fatalf("new pack kept garbage %s", id)
		}
	}
}

// TestCombineFutureInput: a future-dated input is covered by the new pack and
// is not an input on the next run.
func TestCombineFutureInput(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	for i := range 8 {
		fx.writePack(fmt.Sprintf("c%d", i))
	}
	names := fx.packNames()
	future := time.Now().Add(24 * time.Hour)
	fx.agePack(names[0], future)
	if err := fx.f.Compact(fx.id, "sha1"); err != nil {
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
	if err := fx.f.Compact(fx.id, "sha1"); err != nil {
		t.Fatal(err)
	}
	if got := fx.packCount(); got != count {
		t.Fatalf("packs = %d after a second run, want %d", got, count)
	}
}

// TestConfirmUploads: confirmation deletes with a young cover at once, but not
// with the pack written in the same run.
func TestConfirmUploads(t *testing.T) {
	t.Run("young cover", func(t *testing.T) {
		fx := newPackFixture(t, "sha1")
		k, g := fx.newObjects("k"), fx.newObjects("g")
		cover := slices.Concat(slices.Clone(k), fx.newObjects("f1"), fx.newObjects("f2"))
		fx.writeObjects(cover)
		target := fx.writeObjects(slices.Concat(slices.Clone(k), g))
		now := time.Now()
		fx.agePack(target, now.AddDate(-1, 0, 0))
		res, err := fx.f.DropGarbage(fx.id, "sha1", g, now.AddDate(0, 0, -14), true)
		if err != nil {
			t.Fatal(err)
		}
		if res.DeletedPacks != 1 || res.WrotePack {
			t.Fatalf("result = %+v, want the target deleted at once", res)
		}
		if _, err := os.Stat(fx.f.Path("objects", "pack", target)); !os.IsNotExist(err) {
			t.Fatalf("target survived: %v", err)
		}
	})
	t.Run("not same run's pack", func(t *testing.T) {
		fx := newPackFixture(t, "sha1")
		k, g := fx.newObjects("k"), fx.newObjects("g")
		input := fx.writeObjects(slices.Concat(slices.Clone(k), g))
		now := time.Now()
		fx.agePack(input, now.AddDate(-1, 0, 0))
		res, err := fx.f.DropGarbage(fx.id, "sha1", g, now.AddDate(0, 0, -14), true)
		if err != nil {
			t.Fatal(err)
		}
		if !res.WrotePack || res.DeletedPacks != 0 {
			t.Fatalf("first run = %+v, want a new pack and no deletion", res)
		}
		if _, err := os.Stat(fx.f.Path("objects", "pack", input)); err != nil {
			t.Fatalf("the new pack covered its own run's deletion: %v", err)
		}
		res, err = fx.f.DropGarbage(fx.id, "sha1", g, now.AddDate(0, 0, -14), true)
		if err != nil {
			t.Fatal(err)
		}
		if res.DeletedPacks != 1 {
			t.Fatalf("second run = %+v, want the input deleted", res)
		}
	})
}

// TestMergeSupersetGetsGeneration: when one input holds all others' objects,
// the merge needs a new generation to cover every input.
func TestMergeSupersetGetsGeneration(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	var blobs, subsets []string
	for i := range 7 {
		sum := sha256.Sum256([]byte(fmt.Sprintf("b%d", i)))
		content := hex.EncodeToString(sum[:])[:24]
		id, err := fx.g.Pipe(content, "hash-object", "-w", "--stdin")
		if err != nil {
			t.Fatal(err)
		}
		blobs = append(blobs, id)
		subsets = append(subsets, fx.writeObjects([]string{id}))
	}
	superset := fx.writeObjects(blobs)
	now := time.Now()
	fx.agePack(superset, now.Add(-48*time.Hour))
	slices.Sort(subsets)
	for i, name := range subsets {
		fx.agePack(name, now.Add(-time.Duration(len(subsets)-i)*time.Hour))
	}
	before, err := fx.f.completePacks("sha1")
	if err != nil {
		t.Fatal(err)
	}
	tiers := map[int]bool{}
	for _, p := range before {
		tiers[tier(p.size)] = true
	}
	if len(tiers) != 1 {
		t.Fatalf("tiers = %v, want one", tiers)
	}
	if err := fx.f.Compact(fx.id, "sha1"); err != nil {
		t.Fatal(err)
	}
	after, err := fx.f.completePacks("sha1")
	if err != nil {
		t.Fatal(err)
	}
	var merged *pack
	old := map[string]bool{}
	for _, p := range before {
		old[p.name] = true
	}
	for i := range after {
		if !old[after[i].name] {
			merged = &after[i]
		}
	}
	if merged == nil || merged.gen != 1 {
		t.Fatalf("merged = %+v, want generation 1", merged)
	}
	if got := fx.packCount(); got != len(before)+1 {
		t.Fatalf("packs = %d, want %d", got, len(before)+1)
	}
	if err := fx.f.Compact(fx.id, "sha1"); err != nil {
		t.Fatal(err)
	}
	if got := fx.packCount(); got != len(before)+1 {
		t.Fatalf("second run churned packs to %d", got)
	}
	fx.age()
	if err := fx.f.Compact(fx.id, "sha1"); err != nil {
		t.Fatal(err)
	}
	left, err := fx.f.completePacks("sha1")
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0].name != merged.name {
		t.Fatalf("packs after a day = %v, want only %s", left, merged.name)
	}
}

// TestMergeRaisesReusedPack: a merge that storePack reuses is raised to its
// inputs' time, so it covers them and the next run writes nothing.
func TestMergeRaisesReusedPack(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	var inputs []string
	for i := range 8 {
		content := fmt.Sprintf("x%d", i)
		id, err := fx.g.Pipe(content, "hash-object", "-w", "--stdin")
		if err != nil {
			t.Fatal(err)
		}
		inputs = append(inputs, fx.writeObjects([]string{id}))
	}
	now := time.Now()
	for _, name := range inputs {
		fx.agePack(name, now.Add(-2*time.Hour))
	}
	if err := fx.f.Compact(fx.id, "sha1"); err != nil {
		t.Fatal(err)
	}
	before, err := fx.f.completePacks("sha1")
	if err != nil {
		t.Fatal(err)
	}
	var merged string
	for _, p := range before {
		if !slices.Contains(inputs, p.name) {
			merged = p.name
		}
	}
	if merged == "" {
		t.Fatal("no merge")
	}
	fx.agePack(merged, now.Add(-3*time.Hour))

	res, err := fx.f.combine(fx.id, "sha1", nil, time.Time{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !res.WrotePack {
		t.Fatal("the reused merge was not written")
	}
	info, err := os.Stat(fx.f.Path("objects", "pack", merged))
	if err != nil {
		t.Fatal(err)
	}
	if info.ModTime().Before(now.Add(-time.Hour)) {
		t.Fatalf("reused merge mtime = %v, want raised", info.ModTime())
	}
	c, err := fx.f.newCombiner("sha1", nil, time.Time{}, false)
	if err != nil {
		t.Fatal(err)
	}
	current, err := fx.f.completePacks("sha1")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range current {
		if p.name != merged && !c.isCovered(p) {
			t.Fatalf("input %s is not covered by the raised merge", p.name)
		}
	}
	res, err = fx.f.combine(fx.id, "sha1", nil, time.Time{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.WrotePack {
		t.Fatal("a third run merged the same inputs again")
	}
}
