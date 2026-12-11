package folder

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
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
	f := Folder(filepath.Join(root, "folder"))
	if err := f.Create(format); err != nil {
		t.Fatal(err)
	}
	id := "0123456789abcdef0123456789abcdef"
	if err := f.InitCheckout(id, format); err != nil {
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

// age makes every store pack old enough to cover a deletion.
func (fx *packFixture) age() {
	old := time.Now().Add(-packExpire - time.Minute)
	for _, name := range fx.packNames() {
		if err := os.Chtimes(fx.f.Path("objects", "pack", name), old, old); err != nil {
			fx.t.Fatal(err)
		}
	}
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

// TestCompactKeepsObjectsAndShrinks combines packs after each push and checks
// that the store keeps every object, few packs per tier, and both merges and
// deletes packs.
func TestCompactKeepsObjectsAndShrinks(t *testing.T) {
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			fx := newPackFixture(t, format)
			const pushes = 32
			merged, deleted := false, false
			for i := range pushes {
				fx.writePack(fmt.Sprintf("c%d", i))
				written := fx.packNames()
				if err := fx.f.Compact(fx.id, format); err != nil {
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

// TestCompactDefersMergedInputs: the merged inputs stay, and are not merged
// again, until the merged pack is old enough to have synced.
func TestCompactDefersMergedInputs(t *testing.T) {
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
		if err := fx.f.Compact(fx.id, "sha1"); err != nil {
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
	if err := fx.f.Compact(fx.id, "sha1"); err != nil {
		t.Fatal(err)
	}
	if got := fx.packCount(); got != 10 {
		t.Fatalf("packs = %d, want the eight inputs, the merged one and the new one", got)
	}
	fx.age()
	if err := fx.f.Compact(fx.id, "sha1"); err != nil {
		t.Fatal(err)
	}
	if got := fx.packNames(); len(got) != 2 {
		t.Fatalf("packs once the merged one is old = %v, want it and the new one", got)
	}
	if got := fx.objects(); !slices.Equal(before, got) {
		t.Fatalf("object set changed: %d before, %d after", len(before), len(got))
	}
}

// TestCompactKeepsIncompletePack: a pack still syncing is neither merged nor
// deleted, and its objects do not leak into a merged pack.
func TestCompactKeepsIncompletePack(t *testing.T) {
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
		if err := fx.f.Compact(fx.id, "sha1"); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("incomplete pack %s was deleted: %v", name, err)
		}
	}
	packs, err := fx.f.completePacks("sha1")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range packs {
		if packHasID(t, p, only) {
			t.Fatalf("incomplete pack %s was merged into %s", name, p.name)
		}
	}
}

// TestCompactVerifiesCover: a pack whose middle is not synced yet cannot
// justify deleting a pack it covers.
func TestCompactVerifiesCover(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	fx.writePack("a")
	first := fx.packNames()
	if len(first) != 1 {
		t.Fatalf("packs = %v, want one", first)
	}
	// A pack of everything reachable from b covers the first pack.
	if err := fx.f.WritePack(fx.g, fx.stage, fx.writeCommit("b")); err != nil {
		t.Fatal(err)
	}
	names := fx.packNames()
	cover := names[0]
	if cover == first[0] {
		cover = names[1]
	}
	before := fx.objects()

	restore := flipMiddle(t, fx.f.Path("objects", "pack", cover))
	fx.age()
	for range 2 {
		if err := fx.f.Compact(fx.id, "sha1"); err != nil {
			t.Fatal(err)
		}
	}
	if got := fx.packNames(); !slices.Equal(got, names) {
		t.Fatalf("packs = %v, want %v: a bad cover deleted one", got, names)
	}
	restore()
	if got := fx.objects(); !slices.Equal(before, got) {
		t.Fatalf("object set changed: %d before, %d after", len(before), len(got))
	}
}

// TestCompactVerifiesDeletion: a pack whose middle is not synced yet is not
// deleted even when another pack covers it.
func TestCompactVerifiesDeletion(t *testing.T) {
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
		if err := fx.f.Compact(fx.id, "sha1"); err != nil {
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

// TestCompactVerifiesInput: a pack whose middle is not synced yet is neither
// merged nor deleted.
func TestCompactVerifiesInput(t *testing.T) {
	fx := newPackFixture(t, "sha1")
	for i := range 8 {
		fx.writePack(fmt.Sprintf("c%d", i))
	}
	names := fx.packNames()
	before := fx.objects()

	restore := flipMiddle(t, fx.f.Path("objects", "pack", names[0]))
	fx.age()
	for range 2 {
		if err := fx.f.Compact(fx.id, "sha1"); err != nil {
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
// store with a fresh time, so it cannot cover a deletion before it could upload.
func TestStorePackStampsEntryTime(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission checks do not apply to root")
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
	packs, err := fx.f.completePacks("sha1")
	if err != nil || len(packs) != 1 {
		t.Fatalf("complete packs = %v, %v; want one", packs, err)
	}
	if age := time.Since(packs[0].mtime); age > time.Hour {
		t.Fatalf("stored pack is %v old, want fresh", age)
	}
}

// TestStorePackRepairsDestination: a staged pack repairs a damaged destination
// instead of being dropped, and fills in a missing file of a good one.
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
		{"missing rev", func(t *testing.T, dir, name string) {
			os.Remove(filepath.Join(dir, strings.TrimSuffix(name, ".pack")+".rev"))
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

			if err := fx.f.WritePack(fx.g, fx.stage, commit); err != nil {
				t.Fatal(err)
			}
			if got := fx.packNames(); !slices.Equal(got, names) {
				t.Fatalf("packs = %v, want %v", got, names)
			}
			if got := fx.objects(); !slices.Equal(before, got) {
				t.Fatalf("object set changed: %d before, %d after", len(before), len(got))
			}
			if packs, err := fx.f.completePacks("sha1"); err != nil || len(packs) != 1 {
				t.Fatalf("complete packs = %v, %v; want the repaired pack", packs, err)
			}
			if !fx.f.verifyPack(names[0], sha1.Size, sha1.New) {
				t.Fatal("repaired pack is not content-verified")
			}
			if _, err := os.Stat(filepath.Join(dir, strings.TrimSuffix(names[0], ".pack")+".rev")); err != nil {
				t.Fatalf("reverse index missing: %v", err)
			}
		})
	}
}

// TestPackIncomplete covers the checks that make a pack complete.
func TestPackIncomplete(t *testing.T) {
	for _, format := range []string{"sha1", "sha256"} {
		fx := newPackFixture(t, format)
		fx.writePack("x")
		packs, err := fx.f.completePacks(format)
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
			for _, ext := range []string{".pack", ".rev", ".idx"} {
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
			packs, err := fx.f.completePacks("sha1")
			if err != nil {
				t.Fatal(err)
			}
			if len(packs) != 0 {
				t.Fatalf("%s: got %d complete packs, want none", tc.name, len(packs))
			}
		})
	}
}

// packOf builds a test pack with the given 1-byte IDs.
func packOf(name string, ids ...byte) pack {
	return pack{name: name, ids: ids, hashLen: 1}
}

func TestDeletable(t *testing.T) {
	now := time.Now()
	at := func(p pack, mtime time.Time) pack {
		p.mtime = mtime
		return p
	}
	for _, tc := range []struct {
		name  string
		packs []pack
		want  map[string]string
		// kept lists the packs that are covered but not deletable yet.
		kept []string
	}{
		{"covered", []pack{packOf("z.pack", '1', '2', '3'), packOf("a.pack", '1', '2'), packOf("b.pack", '4')},
			map[string]string{"a.pack": "z.pack"}, nil},
		{"equal sets", []pack{packOf("a.pack", '1'), packOf("b.pack", '1')},
			map[string]string{"b.pack": "a.pack"}, nil},
		{"ties by name", []pack{packOf("b.pack", '9'), packOf("a.pack", '9'), packOf("c.pack", '2')},
			map[string]string{"b.pack": "a.pack"}, nil},
		{"empty pack", []pack{packOf("a.pack", '1'), packOf("b.pack")},
			map[string]string{"b.pack": "a.pack"}, nil},
		{"only empty pack", []pack{packOf("b.pack")}, nil, nil},
		{"union is not enough", []pack{
			packOf("a.pack", '1', '3'), packOf("b.pack", '2', '3'), packOf("z.pack", '1', '2'),
		}, nil, nil},
		{"young cover", []pack{at(packOf("z.pack", '1', '2'), now), packOf("a.pack", '1')},
			nil, []string{"a.pack"}},
		{"future cover", []pack{at(packOf("z.pack", '1', '2'), now.Add(time.Hour)), packOf("a.pack", '1')},
			nil, []string{"a.pack"}},
		{"barely old cover", []pack{at(packOf("z.pack", '1', '2'), now.Add(-packExpire)), packOf("a.pack", '1')},
			map[string]string{"a.pack": "z.pack"}, nil},
		{"young first cover", []pack{
			at(packOf("z.pack", '1', '2', '3'), now), packOf("y.pack", '1', '2'), packOf("a.pack", '1'),
		}, map[string]string{"a.pack": "y.pack"}, []string{"y.pack"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			covered, del := deletable(tc.packs, now)
			got := map[string]string{}
			for name, cover := range del {
				got[name] = cover.name
			}
			if !maps.Equal(got, tc.want) {
				t.Fatalf("deletable = %v, want %v", got, tc.want)
			}
			want := slices.Concat(slices.Collect(maps.Keys(tc.want)), tc.kept)
			if got := slices.Collect(maps.Keys(covered)); !equalSets(got, want) {
				t.Fatalf("covered = %v, want %v", got, want)
			}
		})
	}
}

// equalSets reports whether a and b hold the same strings.
func equalSets(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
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

func TestTierMerge(t *testing.T) {
	// packs builds n packs called prefix-i with the given size.
	packs := func(prefix string, n int, size int64) []pack {
		var ps []pack
		for i := range n {
			ps = append(ps, pack{name: fmt.Sprintf("%s-%d", prefix, i), hashLen: 1, size: size})
		}
		return ps
	}
	for _, tc := range []struct {
		name     string
		packs    []pack
		wantTier int // -1 for no merge
		want     int
	}{
		{"too few", packs("small", 7, 10), -1, 0},
		{"exactly eight", packs("small", 8, 10), 1, 8},
		{"lowest qualifying", append(packs("small", 8, 10), packs("big", 8, 1000)...), 1, 8},
		{"skip too small", append(packs("small", 7, 10), packs("mid", 8, 100)...), 2, 8},
		{"one tier only", append(append(packs("small", 8, 10), packs("mid", 8, 100)...), packs("big", 8, 1000)...), 1, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tierMerge(tc.packs)
			if len(got) != tc.want {
				t.Fatalf("tierMerge merged %d packs, want %d", len(got), tc.want)
			}
			for _, p := range got {
				if tier(p.size) != tc.wantTier {
					t.Fatalf("merged tier %d, want %d", tier(p.size), tc.wantTier)
				}
			}
		})
	}
}

// packName returns the i-th deterministic pack name.
func packName(i int) string { return fmt.Sprintf("pack-%040d.pack", i) }

// TestDeletableKeepsEveryObject applies the deletions of several stale machine
// snapshots and checks that no object of any pack is gone. Packs are base sets,
// merges of random packs, and exact duplicates, as concurrent runs produce;
// each machine sees each pack as young or old.
func TestDeletableKeepsEveryObject(t *testing.T) {
	now := time.Now()
	var totalDeleted int
	for seed := range uint64(50) {
		rng := rand.New(rand.NewPCG(seed, seed))
		universe := 1 + rng.IntN(24)
		var packs []pack
		for range 1 + rng.IntN(6) {
			var ids []byte
			for o := range universe {
				if rng.IntN(3) == 0 {
					ids = append(ids, byte(o))
				}
			}
			packs = append(packs, pack{name: packName(len(packs)), ids: ids, hashLen: 1})
		}
		// A merge unions random existing packs; concurrent merges write the
		// same set under different names.
		for range rng.IntN(6) {
			seen := map[byte]bool{}
			var ids []byte
			for _, j := range rng.Perm(len(packs))[:min(len(packs), 1+rng.IntN(3))] {
				for _, id := range packs[j].ids {
					if !seen[id] {
						seen[id] = true
						ids = append(ids, id)
					}
				}
			}
			slices.Sort(ids)
			packs = append(packs, pack{name: packName(len(packs)), ids: ids, hashLen: 1})
		}
		// A duplicate pair whose objects no other pack holds: deleting both
		// would lose them.
		unique := []byte{200, 201}
		n := len(packs)
		packs = append(packs,
			pack{name: packName(n), ids: slices.Clone(unique), hashLen: 1},
			pack{name: packName(n + 1), ids: slices.Clone(unique), hashLen: 1})

		deleted := map[string]bool{}
		for machine := range 1 + rng.IntN(4) {
			var snapshot []pack
			for _, p := range packs {
				if machine == 0 || rng.IntN(3) > 0 {
					if rng.IntN(3) == 0 {
						p.mtime = now
					}
					snapshot = append(snapshot, p)
				}
			}
			_, del := deletable(snapshot, now)
			for name := range del {
				deleted[name] = true
			}
		}
		totalDeleted += len(deleted)
		remaining := map[byte]bool{}
		for _, p := range packs {
			if !deleted[p.name] {
				for _, id := range p.ids {
					remaining[id] = true
				}
			}
		}
		for _, p := range packs {
			for _, id := range p.ids {
				if !remaining[id] {
					t.Fatalf("seed %d: object %d of %s was deleted from every pack", seed, id, p.name)
				}
			}
		}
	}
	if totalDeleted == 0 {
		t.Fatal("the generator produced no deletions")
	}
}
