package folder

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"iter"
	"math/bits"
	"os"
	"path/filepath"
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
	marker  []byte // ID of the blob with which a pack says that it replaces this one
}

// packExpire is how old a pack must be before the packs it replaces are deleted,
// so that it has likely uploaded by then.
const packExpire = 24 * time.Hour

// mergeAt is how many packs of one size tier are merged.
const mergeAt = 8

// count returns the number of objects in the pack.
func (p pack) count() int { return len(p.ids) / p.hashLen }

// packIndex is the part of a version 2 pack index this package reads.
type packIndex struct {
	ids     []byte
	packSum []byte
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
func (f Folder) completePacks() ([]pack, error) {
	hashLen, newHash, err := hashFormat(f.Format())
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
			p.marker = markerID(name, newHash)
			packs = append(packs, p)
		}
	}
	return packs, nil
}

// markerContent is the content of the blob with which a pack says that it
// replaces the pack called name, whose objects it lacks are garbage.
func markerContent(name string) string {
	return "git-remote-syncfolder replaces " + strings.TrimSuffix(name, ".pack") + "\n"
}

// markerID returns the object ID of the marker for the pack called name.
func markerID(name string, newHash func() hash.Hash) []byte {
	content := markerContent(name)
	h := newHash()
	fmt.Fprintf(h, "blob %d\x00%s", len(content), content)
	return h.Sum(nil)
}

// replaces reports whether p is redundant next to q: q names p in a marker or
// holds all its objects. Of packs with equal objects, the first by name stays. A
// marker is part of the pack's name, so packs never replace each other.
func (q pack) replaces(p pack) bool {
	if q.name == p.name {
		return false
	}
	if q.hasID(p.marker) {
		return true
	}
	if q.count() < p.count() || q.count() == p.count() && q.name > p.name {
		return false
	}
	for id := range p.each() {
		if !q.hasID([]byte(id)) {
			return false
		}
	}
	return true
}

// each yields the pack's raw object IDs.
func (p pack) each() iter.Seq[string] {
	return func(yield func(string) bool) {
		for off := 0; off+p.hashLen <= len(p.ids); off += p.hashLen {
			if !yield(string(p.ids[off : off+p.hashLen])) {
				return
			}
		}
	}
}

// hasID reports whether the pack holds id, by binary search in its sorted IDs.
func (p pack) hasID(id []byte) bool {
	if len(id) != p.hashLen {
		return false
	}
	lo, hi := 0, p.count()
	for lo < hi {
		mid := (lo + hi) / 2
		switch bytes.Compare(p.ids[mid*p.hashLen:(mid+1)*p.hashLen], id) {
		case 0:
			return true
		case -1:
			lo = mid + 1
		default:
			hi = mid
		}
	}
	return false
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

// tier returns floor(log8(size)), the pack's size tier.
func tier(size int64) int { return (bits.Len64(uint64(size)) - 1) / 3 }

// deletePack removes a pack's index first, so Git no longer sees it, then the
// rest; files another machine already deleted are fine.
func (f Folder) deletePack(name string) error {
	base := strings.TrimSuffix(name, ".pack")
	for _, ext := range []string{".idx", ".rev", ".pack"} {
		if err := remove(f.Path("objects", "pack", base+ext)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}
