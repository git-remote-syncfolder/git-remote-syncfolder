package folder

import (
	"bytes"
	"cmp"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"math/bits"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// pack is a complete pack in the store with its raw, strictly ascending IDs.
type pack struct {
	name    string
	ids     []byte
	hashLen int
	size    int64
	mtime   time.Time
}

// packExpire is how old a pack must be to cover a deletion, so that a pack
// this machine wrote has likely uploaded before the deletions it allows.
const packExpire = 24 * time.Hour

// count returns the number of objects in the pack.
func (p pack) count() int { return len(p.ids) / p.hashLen }

// packIndex is the part of a version 2 pack index this package reads.
type packIndex struct {
	ids     []byte
	packSum []byte
}

// hashFor returns the hash constructor for a hash length in bytes, or nil.
func hashFor(hashLen int) func() hash.Hash {
	switch hashLen {
	case sha1.Size:
		return sha1.New
	case sha256.Size:
		return sha256.New
	}
	return nil
}

// hashFormat returns the length of format's object hash and a constructor for it.
func hashFormat(format string) (int, func() hash.Hash, error) {
	switch format {
	case "sha1":
		return sha1.Size, sha1.New, nil
	case "sha256":
		return sha256.Size, sha256.New, nil
	}
	return 0, nil, fmt.Errorf("unknown object format %q", format)
}

// completePacks returns the store's complete packs; incomplete ones are skipped.
func (f Folder) completePacks(format string) ([]pack, error) {
	hashLen, newHash, err := hashFormat(format)
	if err != nil {
		return nil, err
	}
	names, err := f.packNames(hashLen)
	if err != nil {
		return nil, err
	}
	var packs []pack
	for _, name := range names {
		if p, ok := f.readPack(name, hashLen, newHash); ok {
			packs = append(packs, p)
		}
	}
	return packs, nil
}

// packNames lists the store's pack file names.
func (f Folder) packNames(hashLen int) ([]string, error) {
	entries, err := os.ReadDir(f.Path("objects", "pack"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && isPackName(e.Name(), hashLen) {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// isPackName reports whether name is pack-<hex>.pack with a 2*hashLen hex part.
func isPackName(name string, hashLen int) bool {
	if !strings.HasPrefix(name, "pack-") || !strings.HasSuffix(name, ".pack") {
		return false
	}
	sum := strings.TrimSuffix(strings.TrimPrefix(name, "pack-"), ".pack")
	if len(sum) != 2*hashLen {
		return false
	}
	for i := range len(sum) {
		if c := sum[i]; !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}

// readPack returns the pack at name if it is complete: its index parses and
// names it, and the pack header and trailer agree with the index.
func (f Folder) readPack(name string, hashLen int, newHash func() hash.Hash) (pack, bool) {
	dir := f.Path("objects", "pack")
	idx, err := os.ReadFile(filepath.Join(dir, strings.TrimSuffix(name, ".pack")+".idx"))
	if err != nil {
		return pack{}, false
	}
	index, err := parsePackIndex(idx, hashLen, newHash)
	if err != nil || name != "pack-"+hex.EncodeToString(index.packSum)+".pack" {
		return pack{}, false
	}
	file, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return pack{}, false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Size() < int64(12+hashLen) {
		return pack{}, false
	}
	var header [12]byte
	if _, err := io.ReadFull(file, header[:]); err != nil ||
		string(header[:4]) != "PACK" ||
		binary.BigEndian.Uint32(header[4:]) != 2 ||
		int(binary.BigEndian.Uint32(header[8:])) != len(index.ids)/hashLen {
		return pack{}, false
	}
	trailer := make([]byte, hashLen)
	if _, err := file.ReadAt(trailer, info.Size()-int64(hashLen)); err != nil || !bytes.Equal(trailer, index.packSum) {
		return pack{}, false
	}
	return pack{name: name, ids: index.ids, hashLen: hashLen, size: info.Size(), mtime: info.ModTime()}, true
}

// verifyPack reports whether the pack's content hashes to its trailer, which
// its name and index also hold; a full sync may still be in progress otherwise.
func (f Folder) verifyPack(name string, hashLen int, newHash func() hash.Hash) bool {
	file, err := os.Open(f.Path("objects", "pack", name))
	if err != nil {
		return false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Size() < int64(12+hashLen) {
		return false
	}
	h := newHash()
	if _, err := io.Copy(h, io.LimitReader(file, info.Size()-int64(hashLen))); err != nil {
		return false
	}
	trailer := make([]byte, hashLen)
	if _, err := file.ReadAt(trailer, info.Size()-int64(hashLen)); err != nil {
		return false
	}
	return bytes.Equal(h.Sum(nil), trailer)
}

// parsePackIndex parses a version 2 pack index, including its checksums.
func parsePackIndex(data []byte, hashLen int, newHash func() hash.Hash) (packIndex, error) {
	const fanoutEnd = 8 + 256*4
	if len(data) < fanoutEnd+2*hashLen {
		return packIndex{}, errors.New("index too short")
	}
	if binary.BigEndian.Uint32(data) != 0xff744f63 || binary.BigEndian.Uint32(data[4:]) != 2 {
		return packIndex{}, errors.New("not a version 2 index")
	}
	count := 0
	for i := range 256 {
		n := int(binary.BigEndian.Uint32(data[8+i*4:]))
		if i > 0 && n < count {
			return packIndex{}, errors.New("fanout is not monotone")
		}
		count = n
	}
	names := fanoutEnd
	offsets := names + count*hashLen + count*4
	if len(data) < offsets+count*4+2*hashLen {
		return packIndex{}, errors.New("index size does not match its object count")
	}
	large := 0
	for i := range count {
		if binary.BigEndian.Uint32(data[offsets+i*4:])&0x80000000 != 0 {
			large++
		}
	}
	if want := offsets + count*4 + large*8 + 2*hashLen; len(data) != want {
		return packIndex{}, errors.New("index size does not match its object count")
	}
	h := newHash()
	h.Write(data[:len(data)-hashLen])
	if !bytes.Equal(h.Sum(nil), data[len(data)-hashLen:]) {
		return packIndex{}, errors.New("index checksum mismatch")
	}
	ids := data[names : names+count*hashLen]
	for i := 1; i < count; i++ {
		if bytes.Compare(ids[(i-1)*hashLen:i*hashLen], ids[i*hashLen:(i+1)*hashLen]) >= 0 {
			return packIndex{}, errors.New("IDs are not strictly ascending")
		}
	}
	return packIndex{ids: ids, packSum: data[len(data)-2*hashLen : len(data)-hashLen]}, nil
}

// compareRank orders packs by object count, most first, then by name.
func compareRank(a, b pack) int {
	return cmp.Or(cmp.Compare(b.count(), a.count()), strings.Compare(a.name, b.name))
}

// deletable reports which packs an earlier-ranked pack holds completely, and
// those of them that may go at now, each with its earliest-ranked cover that
// is at least packExpire old.
func deletable(packs []pack, now time.Time) (covered map[string]bool, del map[string]pack) {
	ordered := slices.Clone(packs)
	slices.SortFunc(ordered, compareRank)
	covered, del = map[string]bool{}, map[string]pack{}
	for i, p := range ordered {
		for _, y := range ordered[:i] {
			if !covers(y, p) {
				continue
			}
			covered[p.name] = true
			if now.Sub(y.mtime) >= packExpire {
				del[p.name] = y
				break
			}
		}
	}
	return covered, del
}

// covers reports whether the strictly ascending IDs in larger hold every ID in
// smaller.
func covers(larger, smaller pack) bool {
	if larger.hashLen != smaller.hashLen || len(smaller.ids) > len(larger.ids) {
		return false
	}
	i := 0
	for off := 0; off+larger.hashLen <= len(larger.ids); off += larger.hashLen {
		if i == len(smaller.ids) {
			return true
		}
		switch cmp := bytes.Compare(larger.ids[off:off+larger.hashLen], smaller.ids[i:i+smaller.hashLen]); {
		case cmp == 0:
			i += smaller.hashLen
		case cmp > 0:
			return false
		}
	}
	return i == len(smaller.ids)
}

// tier returns floor(log8(size)), the pack's size tier.
func tier(size int64) int { return (bits.Len64(uint64(size)) - 1) / 3 }

// tierMerge returns all packs of the lowest tier that holds at least eight
// packs, or none, so that one run merges at most one tier.
func tierMerge(packs []pack) []pack {
	tiers := map[int][]pack{}
	for _, p := range packs {
		tiers[tier(p.size)] = append(tiers[tier(p.size)], p)
	}
	var order []int
	for t := range tiers {
		order = append(order, t)
	}
	slices.Sort(order)
	for _, t := range order {
		if len(tiers[t]) >= 8 {
			return tiers[t]
		}
	}
	return nil
}

// Compact deletes packs whose objects another pack at least packExpire old
// holds, then merges the lowest size tier with at least eight packs that no
// other pack holds. It never deletes an object and keeps no state.
func (f Folder) Compact(id, format string) error {
	hashLen, newHash, err := hashFormat(format)
	if err != nil {
		return err
	}
	packs, err := f.completePacks(format)
	if err != nil {
		return err
	}
	verified := map[string]bool{}
	verify := func(p pack) bool {
		ok, seen := verified[p.name]
		if !seen {
			ok = f.verifyPack(p.name, hashLen, newHash)
			verified[p.name] = ok
		}
		return ok
	}
	now := time.Now()
	for {
		byName := make(map[string]pack, len(packs))
		for _, p := range packs {
			byName[p.name] = p
		}
		covered, del := deletable(packs, now)
		var kept []pack
		for _, p := range packs {
			if !covered[p.name] {
				kept = append(kept, p)
			}
		}
		inputs := tierMerge(kept)
		dropped := map[string]bool{}
		for name, cover := range del {
			if !verify(cover) {
				dropped[cover.name] = true
			}
			if !verify(byName[name]) {
				dropped[name] = true
			}
		}
		for _, p := range inputs {
			if !verify(p) {
				dropped[p.name] = true
			}
		}
		if len(dropped) == 0 {
			for name := range del {
				if err := f.deletePack(name); err != nil {
					return err
				}
			}
			if len(inputs) >= 2 {
				return f.mergePacks(id, inputs)
			}
			return nil
		}
		packs = slices.DeleteFunc(packs, func(p pack) bool { return dropped[p.name] })
	}
}

// deletePack removes a pack's index first, so Git no longer sees it, then the
// rest; files another machine already deleted are fine.
func (f Folder) deletePack(name string) error {
	base := strings.TrimSuffix(name, ".pack")
	for _, ext := range []string{".idx", ".rev", ".pack"} {
		if err := os.Remove(f.Path("objects", "pack", base+ext)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// mergePacks writes one pack of inputs with pack-objects, reading the store's
// packs directly, and stores it like WritePack.
func (f Folder) mergePacks(id string, inputs []pack) error {
	stage := filepath.Join(f.Path(id+".git"), "syncfolder")
	if err := os.MkdirAll(stage, 0o777); err != nil {
		return err
	}
	var in strings.Builder
	for _, p := range inputs {
		in.WriteString(p.name + "\n")
	}
	g := f.Repo(id).With("GIT_OBJECT_DIRECTORY=" + f.Path("objects"))
	hash, err := g.Pipe(in.String(), "-c", "pack.writeReverseIndex=true", "pack-objects", "--stdin-packs", "-q", filepath.Join(stage, "pack"))
	if err != nil {
		return err
	}
	return f.storePack(stage, hash)
}
