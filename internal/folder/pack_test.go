package folder

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
)

// packFixture is a source repo with commits and a folder whose store takes packs.
type packFixture struct {
	t     *testing.T
	f     Folder
	g     git.Repo
	id    string
	stage string
	tip   string
}

func newPackFixture(t *testing.T, format string) *packFixture {
	t.Helper()
	root := t.TempDir()
	tmp := git.Bare("")
	if _, err := tmp.Run("init", "-q", "--bare", "--object-format="+format, filepath.Join(root, "repo")); err != nil {
		t.Fatal(err)
	}
	f, err := Create(filepath.Join(root, "folder"), format)
	if err != nil {
		t.Fatal(err)
	}
	id := "0123456789abcdef0123456789abcdef"
	if err := f.InitCheckout(id); err != nil {
		t.Fatal(err)
	}
	return &packFixture{t: t, f: f, g: git.Bare(filepath.Join(root, "repo")), id: id, stage: filepath.Join(root, "stage")}
}

// writeCommit adds a commit with a unique blob and tree and returns its ID.
func (fx *packFixture) writeCommit(name string) string {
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
	args := []string{"commit-tree", tree}
	if fx.tip != "" {
		args = append(args, "-p", fx.tip)
	}
	commit, err := fx.g.With("GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@e",
		"GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@e").Pipe(name+"\n", args...)
	if err != nil {
		t.Fatal(err)
	}
	fx.tip = commit
	return commit
}

// writePack adds one commit and writes a pack of just its objects.
func (fx *packFixture) writePack(name string) string {
	t := fx.t
	t.Helper()
	parent := fx.tip
	commit := fx.writeCommit(name)
	revs := commit
	if parent != "" {
		revs += "\n^" + parent
	}
	if err := fx.f.WritePack(fx.g, fx.stage, revs); err != nil {
		t.Fatal(err)
	}
	return commit
}

// sourceObjects lists the source repo's object IDs.
func (fx *packFixture) sourceObjects() []string {
	out, err := fx.g.Run("cat-file", "--batch-all-objects", "--batch-check=%(objectname)")
	if err != nil {
		fx.t.Fatal(err)
	}
	ids := strings.Fields(out)
	slices.Sort(ids)
	return ids
}

// objects lists the object IDs the store makes visible.
func (fx *packFixture) objects() []string {
	out, err := fx.f.Repo(fx.id).Run("cat-file", "--batch-all-objects", "--batch-check=%(objectname)")
	if err != nil {
		fx.t.Fatal(err)
	}
	ids := strings.Fields(out)
	slices.Sort(ids)
	return ids
}

// packNames lists the store's pack file names.
func (fx *packFixture) packNames() []string {
	names, err := filepath.Glob(fx.f.Path("objects", "pack", "*.pack"))
	if err != nil {
		fx.t.Fatal(err)
	}
	for i := range names {
		names[i] = filepath.Base(names[i])
	}
	slices.Sort(names)
	return names
}

func (fx *packFixture) packCount() int { return len(fx.packNames()) }

// age makes every store pack old enough to allow a deletion.
func (fx *packFixture) age() {
	old := time.Now().Add(-packExpire - time.Minute)
	for _, name := range fx.packNames() {
		if err := os.Chtimes(fx.f.Path("objects", "pack", name), old, old); err != nil {
			fx.t.Fatal(err)
		}
	}
}

// afterPush merges small packs and cleans up, as each push does.
func (fx *packFixture) afterPush() error {
	_, err := fx.f.MergePacks(fx.id)
	_, cleanErr := fx.f.Cleanup(false, false)
	return errors.Join(err, cleanErr)
}

// tierCounts returns the number of store packs per size tier.
func (fx *packFixture) tierCounts() map[int]int {
	counts := map[int]int{}
	for _, name := range fx.packNames() {
		info, err := os.Stat(fx.f.Path("objects", "pack", name))
		if err != nil {
			fx.t.Fatal(err)
		}
		counts[tier(info.Size())]++
	}
	return counts
}

// sourceIDs lists the source repo's raw object IDs.
func (fx *packFixture) sourceIDs() []byte {
	var ids []byte
	for _, s := range fx.sourceObjects() {
		id, err := hex.DecodeString(s)
		if err != nil {
			fx.t.Fatal(err)
		}
		ids = append(ids, id...)
	}
	return ids
}

// packHasID reports whether the pack holds the given hex object ID.
func packHasID(t *testing.T, p pack, hexID string) bool {
	t.Helper()
	id, err := hex.DecodeString(hexID)
	if err != nil {
		t.Fatal(err)
	}
	for off := 0; off+p.hashLen <= len(p.ids); off += p.hashLen {
		if bytes.Equal(p.ids[off:off+p.hashLen], id) {
			return true
		}
	}
	return false
}

// rewrite replaces path's content, making a read-only Git file writable first.
func rewrite(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.Chmod(path, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o666); err != nil {
		t.Fatal(err)
	}
}

// flipMiddle flips a byte in the middle of a pack and returns a restore func.
func flipMiddle(t *testing.T, path string) func() {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	i := len(b) / 2
	if i < 12 || i >= len(b)-20 {
		t.Fatalf("pack %s is too small to corrupt in the middle", path)
	}
	b[i] ^= 0xff
	rewrite(t, path, b)
	return func() {
		b[i] ^= 0xff
		rewrite(t, path, b)
	}
}

// TestCleanupKeepsObjectsAndShrinks combines packs after each push and checks
// that the store keeps every object, few packs per tier, and both merges and
// deletes packs.
func TestCleanupKeepsObjectsAndShrinks(t *testing.T) {
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			fx := newPackFixture(t, format)
			const pushes = 32
			merged, deleted := false, false
			for i := range pushes {
				fx.writePack(fmt.Sprintf("c%d", i))
				written := fx.packNames()
				if err := fx.afterPush(); err != nil {
					t.Fatal(err)
				}
				fx.age()
				after := fx.packNames()
				for _, name := range after {
					if !slices.Contains(written, name) {
						merged = true
					}
				}
				for _, name := range written {
					if !slices.Contains(after, name) {
						deleted = true
					}
				}
				// Aged after each run, a merge's inputs linger one run, so a
				// tier can briefly exceed eight.
				for tier, n := range fx.tierCounts() {
					if n > 10 {
						t.Fatalf("tier %d has %d packs after push %d", tier, n, i+1)
					}
				}
			}
			if !merged || !deleted {
				t.Fatalf("pushes merged = %v, deleted = %v, want both", merged, deleted)
			}
			want := fx.sourceObjects()
			empty, err := fx.f.Repo(fx.id).Run("hash-object", "-t", "tree", "--stdin")
			if err != nil {
				t.Fatal(err)
			}
			want = append(want, empty)
			slices.Sort(want)
			if got := fx.objects(); !slices.Equal(want, got) {
				t.Fatalf("object set changed: %d before, %d after", len(want), len(got))
			}
		})
	}
}

// TestCleanupDefersMergedInputs: the merged inputs stay, and are not merged
// again, until the merged pack is old enough to have synced.
func TestCleanupDefersMergedInputs(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	for i := range 8 {
		fx.writePack(fmt.Sprintf("c%d", i))
	}
	before := fx.objects()
	inputs := fx.packNames()
	if len(inputs) != 8 {
		t.Fatalf("packs = %v, want eight", inputs)
	}

	for range 2 {
		if err := fx.afterPush(); err != nil {
			t.Fatal(err)
		}
		if got := fx.packCount(); got != 9 {
			t.Fatalf("packs = %d, want the eight inputs plus the merged one", got)
		}
	}
	// A new pack in the inputs' tier does not draw them into a merge again.
	fx.writePack("new")
	if !slices.Contains(slices.Collect(maps.Values(fx.tierCounts())), 9) {
		t.Fatalf("tiers = %v, want the new pack in the inputs' tier", fx.tierCounts())
	}
	before = fx.objects()
	if err := fx.afterPush(); err != nil {
		t.Fatal(err)
	}
	if got := fx.packCount(); got != 10 {
		t.Fatalf("packs = %d, want the eight inputs, the merged one and the new one", got)
	}
	fx.age()
	if err := fx.afterPush(); err != nil {
		t.Fatal(err)
	}
	if got := fx.packNames(); len(got) != 2 {
		t.Fatalf("packs once the merged one is old = %v, want it and the new one", got)
	}
	if got := fx.objects(); !slices.Equal(before, got) {
		t.Fatalf("object set changed: %d before, %d after", len(before), len(got))
	}
}

// TestCleanupKeepsIncompletePack: a pack still syncing is neither merged nor
// deleted, and its objects do not leak into a merged pack.
func TestCleanupKeepsIncompletePack(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	for i := range 8 {
		fx.writePack(fmt.Sprintf("c%d", i))
	}
	old := fx.packNames()
	only := fx.writePack("x")
	names := fx.packNames()
	foreign := slices.DeleteFunc(names, func(name string) bool { return slices.Contains(old, name) })
	if len(foreign) != 1 {
		t.Fatalf("new packs = %v, want one", foreign)
	}
	name := foreign[0]
	path := fx.f.Path("objects", "pack", name)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	rewrite(t, path, data[:len(data)/2])

	for range 4 {
		fx.age()
		if err := fx.afterPush(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("incomplete pack %s was deleted: %v", name, err)
		}
	}
	packs, err := fx.f.completePacks()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range packs {
		if packHasID(t, p, only) {
			t.Fatalf("incomplete pack %s was merged into %s", name, p.name)
		}
	}
}

// TestCleanupVerifiesReplacement: a pack whose middle is not synced yet cannot
// justify deleting a pack it replaces.
func TestCleanupVerifiesReplacement(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	fx.writePack("a")
	first := fx.packNames()
	if len(first) != 1 {
		t.Fatalf("packs = %v, want one", first)
	}
	// A pack of everything reachable from b replaces the first pack.
	if err := fx.f.WritePack(fx.g, fx.stage, fx.writeCommit("b")); err != nil {
		t.Fatal(err)
	}
	names := fx.packNames()
	newer := names[0]
	if newer == first[0] {
		newer = names[1]
	}
	before := fx.objects()

	restore := flipMiddle(t, fx.f.Path("objects", "pack", newer))
	fx.age()
	for range 2 {
		if err := fx.afterPush(); err != nil {
			t.Fatal(err)
		}
	}
	if got := fx.packNames(); !slices.Equal(got, names) {
		t.Fatalf("packs = %v, want %v: a bad pack deleted one", got, names)
	}
	restore()
	if got := fx.objects(); !slices.Equal(before, got) {
		t.Fatalf("object set changed: %d before, %d after", len(before), len(got))
	}
}

// TestCleanupVerifiesDeletion: a pack whose middle is not synced yet is not
// deleted even when another pack replaces it.
func TestCleanupVerifiesDeletion(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	fx.writePack("a")
	first := fx.packNames()
	if len(first) != 1 {
		t.Fatalf("packs = %v, want one", first)
	}
	if err := fx.f.WritePack(fx.g, fx.stage, fx.writeCommit("b")); err != nil {
		t.Fatal(err)
	}
	names := fx.packNames()
	before := fx.objects()

	restore := flipMiddle(t, fx.f.Path("objects", "pack", first[0]))
	fx.age()
	for range 2 {
		if err := fx.afterPush(); err != nil {
			t.Fatal(err)
		}
	}
	if got := fx.packNames(); !slices.Equal(got, names) {
		t.Fatalf("packs = %v, want %v: a bad pack was deleted", got, names)
	}
	restore()
	if got := fx.objects(); !slices.Equal(before, got) {
		t.Fatalf("object set changed: %d before, %d after", len(before), len(got))
	}
}

// TestCleanupVerifiesInput: a pack whose middle is not synced yet is neither
// merged nor deleted.
func TestCleanupVerifiesInput(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	for i := range 8 {
		fx.writePack(fmt.Sprintf("c%d", i))
	}
	names := fx.packNames()
	before := fx.objects()

	restore := flipMiddle(t, fx.f.Path("objects", "pack", names[0]))
	fx.age()
	for range 2 {
		if err := fx.afterPush(); err != nil {
			t.Fatal(err)
		}
	}
	if got := fx.packNames(); !slices.Equal(got, names) {
		t.Fatalf("packs = %v, want %v: a bad input was merged or deleted", got, names)
	}
	restore()
	if got := fx.objects(); !slices.Equal(before, got) {
		t.Fatalf("object set changed: %d before, %d after", len(before), len(got))
	}
}

// TestStorePackStampsEntryTime: a pack a failed store left staged enters the
// store with a fresh time, so it cannot allow a deletion before it could upload.
func TestStorePackStampsEntryTime(t *testing.T) {
	if os.Geteuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("permission checks do not apply to root, nor to directories on Windows")
	}
	fx := newPackFixture(t, "sha1")
	commit := fx.writeCommit("a")
	dir := fx.f.Path("objects", "pack")
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o755)
	if err := fx.f.WritePack(fx.g, fx.stage, commit); err == nil {
		t.Fatal("storing into a read-only store succeeded")
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	staged, err := filepath.Glob(filepath.Join(fx.stage, "pack-*.pack"))
	if err != nil || len(staged) != 1 {
		t.Fatalf("staged packs = %v, %v; want the failed one", staged, err)
	}
	old := time.Now().Add(-packExpire - time.Hour)
	if err := os.Chtimes(staged[0], old, old); err != nil {
		t.Fatal(err)
	}

	// The retry stores the staged pack as it is, whatever pack-objects does.
	hash := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(staged[0]), "pack-"), ".pack")
	if err := fx.f.storePack(fx.stage, hash); err != nil {
		t.Fatal(err)
	}
	packs, err := fx.f.completePacks()
	if err != nil || len(packs) != 1 {
		t.Fatalf("complete packs = %v, %v; want one", packs, err)
	}
	if age := time.Since(packs[0].mtime); age > time.Hour {
		t.Fatalf("stored pack is %v old, want fresh", age)
	}
}

// TestStorePackRepairsDestination: a staged pack repairs a damaged destination
// instead of being dropped.
func TestStorePackRepairsDestination(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, dir, name string)
	}{
		{"truncated", func(t *testing.T, dir, name string) {
			p := filepath.Join(dir, name)
			data, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			rewrite(t, p, data[:len(data)/2])
		}},
		{"corrupt middle", func(t *testing.T, dir, name string) {
			p := filepath.Join(dir, name)
			data, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			data[len(data)/2] ^= 0xff
			rewrite(t, p, data)
		}},
		{"missing idx", func(t *testing.T, dir, name string) {
			os.Remove(filepath.Join(dir, strings.TrimSuffix(name, ".pack")+".idx"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newPackFixture(t, "sha1")
			commit := fx.writeCommit("a")
			if err := fx.f.WritePack(fx.g, fx.stage, commit); err != nil {
				t.Fatal(err)
			}
			names := fx.packNames()
			if len(names) != 1 {
				t.Fatalf("packs = %v, want one", names)
			}
			before := fx.objects()
			dir := fx.f.Path("objects", "pack")
			tc.damage(t, dir, names[0])
			// As Git writes it.
			if err := os.Chmod(filepath.Join(dir, names[0]), 0o444); err != nil {
				t.Fatal(err)
			}

			if err := fx.f.WritePack(fx.g, fx.stage, commit); err != nil {
				t.Fatal(err)
			}
			if got := fx.packNames(); !slices.Equal(got, names) {
				t.Fatalf("packs = %v, want %v", got, names)
			}
			if got := fx.objects(); !slices.Equal(before, got) {
				t.Fatalf("object set changed: %d before, %d after", len(before), len(got))
			}
			if packs, err := fx.f.completePacks(); err != nil || len(packs) != 1 {
				t.Fatalf("complete packs = %v, %v; want the repaired pack", packs, err)
			}
			if !fx.f.verifyPack(names[0], sha1.Size, sha1.New) {
				t.Fatal("repaired pack is not content-verified")
			}
		})
	}
}

// TestStorePackWaitsForReaders: a sync tool or virus scanner that has a new
// pack open for a moment, which blocks moving it on Windows, does not fail the
// push.
func TestStorePackWaitsForReaders(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	if err := os.MkdirAll(fx.stage, 0o777); err != nil {
		t.Fatal(err)
	}
	hash, err := fx.g.Pipe(fx.writeCommit("a"), "pack-objects", "-q", "--revs", filepath.Join(fx.stage, "pack"))
	if err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(filepath.Join(fx.stage, "pack-"+hash+".pack"))
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(500*time.Millisecond, func() { reader.Close() })
	if err := fx.f.storePack(fx.stage, hash); err != nil {
		t.Fatal(err)
	}
}

// TestStoreWithReverseIndexes: only the old pack has a reverse index, and it
// stays until that pack is deleted.
func TestStoreWithReverseIndexes(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	for _, g := range []git.Repo{fx.g, fx.f.Repo(fx.id)} {
		if _, err := g.Run("config", "pack.writeReverseIndex", "true"); err != nil {
			t.Fatal(err)
		}
	}
	store := fx.f.Path("objects", "pack")
	check := func(want ...string) {
		t.Helper()
		var got []string
		for _, dir := range []string{store, fx.stage, fx.f.Path(fx.id+".git", "syncfolder")} {
			files, err := filepath.Glob(filepath.Join(dir, "*.rev"))
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, files...)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("reverse indexes = %v, want %v", got, want)
		}
	}

	hash, err := fx.g.Pipe(fx.writeCommit("old"), "pack-objects", "-q", "--revs", filepath.Join(store, "pack"))
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(store, "pack-"+hash+".rev")
	for i := range 7 {
		fx.writePack(fmt.Sprintf("new%d", i))
	}
	if err := fx.afterPush(); err != nil {
		t.Fatal(err)
	}
	if got := fx.packCount(); got != 9 {
		t.Fatalf("packs = %d, want the eight inputs plus the merged one", got)
	}
	check(old)

	garbage := fx.newObjects("garbage")
	fx.writeObjects(slices.Concat(garbage, fx.newObjects("kept")))
	check(old)
	fx.age()
	if res, err := fx.f.DropGarbage(fx.id, garbage, time.Now(), false); err != nil || res.Rewritten.Count != 1 || res.Replaced.Count != 8 {
		t.Fatalf("GC = %+v, %v; want one pack rewritten and the eight inputs deleted", res, err)
	}
	check()
}

// TestPackIncomplete covers the checks that make a pack complete.
func TestPackIncomplete(t *testing.T) {
	for _, format := range []string{"sha1", "sha256"} {
		fx := newPackFixture(t, format)
		fx.writePack("x")
		packs, err := fx.f.completePacks()
		if err != nil || len(packs) != 1 {
			t.Fatalf("%s: complete packs = %v, %v", format, packs, err)
		}
		if got := fx.sourceIDs(); !slices.Equal(packs[0].ids, got) {
			t.Fatalf("%s: parsed %d IDs, want %d", format, len(packs[0].ids), len(got))
		}
	}

	type corrupt struct {
		name string
		edit func(t *testing.T, dir, name string)
	}
	cases := []corrupt{
		{"missing idx", func(t *testing.T, dir, name string) {
			os.Remove(filepath.Join(dir, strings.TrimSuffix(name, ".pack")+".idx"))
		}},
		{"truncated idx", func(t *testing.T, dir, name string) {
			p := filepath.Join(dir, strings.TrimSuffix(name, ".pack")+".idx")
			b, _ := os.ReadFile(p)
			rewrite(t, p, b[:len(b)-1])
		}},
		{"idx checksum", func(t *testing.T, dir, name string) {
			p := filepath.Join(dir, strings.TrimSuffix(name, ".pack")+".idx")
			b, _ := os.ReadFile(p)
			b[len(b)-1] ^= 1
			rewrite(t, p, b)
		}},
		{"idx version", func(t *testing.T, dir, name string) {
			p := filepath.Join(dir, strings.TrimSuffix(name, ".pack")+".idx")
			b, _ := os.ReadFile(p)
			b[7] = 3
			rewrite(t, p, b)
		}},
		{"idx fanout", func(t *testing.T, dir, name string) {
			p := filepath.Join(dir, strings.TrimSuffix(name, ".pack")+".idx")
			b, _ := os.ReadFile(p)
			b[11] = 2
			rewrite(t, p, b)
		}},
		{"idx size", func(t *testing.T, dir, name string) {
			p := filepath.Join(dir, strings.TrimSuffix(name, ".pack")+".idx")
			b, _ := os.ReadFile(p)
			rewrite(t, p, append(b, 0))
		}},
		{"idx order", func(t *testing.T, dir, name string) {
			p := filepath.Join(dir, strings.TrimSuffix(name, ".pack")+".idx")
			b, _ := os.ReadFile(p)
			ids := 8 + 256*4
			copy(b[ids+20:ids+40], b[ids:ids+20])
			sum := sha1.Sum(b[:len(b)-20])
			copy(b[len(b)-20:], sum[:])
			rewrite(t, p, b)
		}},
		{"missing pack", func(t *testing.T, dir, name string) {
			os.Remove(filepath.Join(dir, name))
		}},
		{"short pack", func(t *testing.T, dir, name string) {
			p := filepath.Join(dir, name)
			b, _ := os.ReadFile(p)
			rewrite(t, p, b[:5])
		}},
		{"pack version", func(t *testing.T, dir, name string) {
			p := filepath.Join(dir, name)
			b, _ := os.ReadFile(p)
			b[7] = 3
			rewrite(t, p, b)
		}},
		{"pack count", func(t *testing.T, dir, name string) {
			p := filepath.Join(dir, name)
			b, _ := os.ReadFile(p)
			b[8], b[9], b[10], b[11] = 0, 0, 0, 0
			rewrite(t, p, b)
		}},
		{"pack trailer", func(t *testing.T, dir, name string) {
			p := filepath.Join(dir, name)
			b, _ := os.ReadFile(p)
			b[len(b)-1] ^= 1
			rewrite(t, p, b)
		}},
		{"name mismatch", func(t *testing.T, dir, name string) {
			base := strings.TrimSuffix(name, ".pack")
			other := "pack-" + strings.Repeat("f", 40)
			for _, ext := range []string{".pack", ".idx"} {
				os.Rename(filepath.Join(dir, base+ext), filepath.Join(dir, other+ext))
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newPackFixture(t, "sha1")
			fx.writePack("x")
			names := fx.packNames()
			if len(names) != 1 {
				t.Fatalf("packs = %v, want one", names)
			}
			tc.edit(t, fx.f.Path("objects", "pack"), names[0])
			packs, err := fx.f.completePacks()
			if err != nil {
				t.Fatal(err)
			}
			if len(packs) != 0 {
				t.Fatalf("%s: got %d complete packs, want none", tc.name, len(packs))
			}
		})
	}
}

func TestTier(t *testing.T) {
	for _, tc := range []struct {
		size int64
		want int
	}{
		{0, 0}, {1, 0}, {7, 0}, {8, 1}, {63, 1}, {64, 2}, {511, 2}, {512, 3}, {1 << 30, 10},
	} {
		if got := tier(tc.size); got != tc.want {
			t.Errorf("tier(%d) = %d, want %d", tc.size, got, tc.want)
		}
	}
}
