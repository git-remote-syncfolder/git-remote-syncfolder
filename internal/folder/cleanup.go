package folder

import (
	"encoding/hex"
	"hash"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Packs counts packs and their bytes.
type Packs struct {
	Count int
	Bytes int64
}

// add counts packs in.
func (n *Packs) add(packs []pack) {
	for _, p := range packs {
		n.Count++
		n.Bytes += p.size
	}
}

// Report is what a run did, or would do as a dry run.
type Report struct {
	Dropped   []string  // garbage left out by this run; redundant packs may hold it until the cleanup
	Garbage   Packs     // deleted: held only garbage
	Replaced  Packs     // deleted: replaced by other packs
	Rewritten Packs     // copied into a new pack without their garbage
	Merged    Packs     // merged into a new pack
	Until     time.Time // when the rewritten or merged packs may go
	Uploads   []string  // young packs that replace deleted ones
}

// store is one run's view of the folder's complete packs. A dry run plans on it
// without changing the folder.
type store struct {
	f       Folder
	dryRun  bool
	now     time.Time
	packs   []pack
	checked map[string]bool // verify's answers
	newHash func() hash.Hash
	report  Report
}

// openStore reads the folder's packs.
func (f Folder) openStore(dryRun bool) (*store, error) {
	_, newHash, err := hashFormat(f.Format())
	if err != nil {
		return nil, err
	}
	packs, err := f.completePacks()
	if err != nil {
		return nil, err
	}
	return &store{f: f, dryRun: dryRun, now: time.Now(), packs: packs, newHash: newHash, checked: map[string]bool{}}, nil
}

// MergePacks merges small packs into one; checkout id stages it.
func (f Folder) MergePacks(id string) (Report, error) {
	s, err := f.openStore(false)
	if err != nil {
		return Report{}, err
	}
	err = s.merge(id)
	return s.report, err
}

// Cleanup deletes the packs that another pack has replaced for a day, or for any
// time if uploadsDone. It never loses a needed object.
func (f Folder) Cleanup(uploadsDone, dryRun bool) (Report, error) {
	s, err := f.openStore(dryRun)
	if err != nil {
		return Report{}, err
	}
	err = s.cleanup(uploadsDone)
	return s.report, err
}

// DropGarbage removes garbage from the packs older than cutoff, then cleans up
// with the wait; checkout id stages a new pack.
func (f Folder) DropGarbage(id string, garbage []string, cutoff time.Time, dryRun bool) (Report, error) {
	s, err := f.openStore(dryRun)
	if err != nil {
		return Report{}, err
	}
	if err := s.dropGarbage(id, garbage, cutoff); err != nil {
		return s.report, err
	}
	err = s.cleanup(false)
	return s.report, err
}

// time returns p's modification time, a future one counting as now.
func (s *store) time(p pack) time.Time {
	if p.mtime.After(s.now) {
		return s.now
	}
	return p.mtime
}

// verify reports whether p's content hashes to its trailer, once per pack.
func (s *store) verify(p pack) bool {
	ok, seen := s.checked[p.name]
	if !seen {
		ok = s.f.verifyPack(p.name, p.hashLen, s.newHash)
		s.checked[p.name] = ok
	}
	return ok
}

// replacement returns the oldest verified pack that replaces p. An older pack
// never replaces a newer one, which may belong to a push still syncing.
func (s *store) replacement(p pack) (oldest pack, ok bool) {
	for _, q := range s.packs {
		if !s.time(q).Before(s.time(p)) && q.replaces(p) && (!ok || s.time(q).Before(s.time(oldest))) && s.verify(q) {
			oldest, ok = q, true
		}
	}
	return oldest, ok
}

// cleanup deletes replaced packs and names the young packs that replace them.
func (s *store) cleanup(uploadsDone bool) error {
	var gone, young []pack
	for _, p := range s.packs {
		q, ok := s.replacement(p)
		if !ok {
			continue
		}
		waiting := s.now.Sub(s.time(q)) < packExpire
		if waiting && !uploadsDone || !s.verify(p) {
			continue
		}
		gone = append(gone, p)
		if waiting {
			young = append(young, q)
		}
	}
	if err := s.delete(gone, &s.report.Replaced); err != nil {
		return err
	}
	for _, q := range young {
		if s.has(q) && !slices.Contains(s.report.Uploads, q.name) {
			s.report.Uploads = append(s.report.Uploads, q.name)
		}
	}
	return nil
}

// has reports whether p is still in the store.
func (s *store) has(p pack) bool {
	return slices.ContainsFunc(s.packs, func(q pack) bool { return q.name == p.name })
}

// delete deletes packs and counts them in n.
func (s *store) delete(packs []pack, n *Packs) error {
	gone := map[string]bool{}
	for _, p := range packs {
		if !s.dryRun {
			if err := s.f.deletePack(p.name); err != nil {
				return err
			}
		}
		gone[p.name] = true
	}
	n.add(packs)
	s.packs = slices.DeleteFunc(s.packs, func(p pack) bool { return gone[p.name] })
	return nil
}

// smallPacks returns the verified packs of the lowest size tier with at least
// mergeAt of them, leaving out replaced packs.
func (s *store) smallPacks() []pack {
	tiers := map[int][]pack{}
	for _, p := range s.packs {
		if _, replaced := s.replacement(p); !replaced {
			tiers[tier(p.size)] = append(tiers[tier(p.size)], p)
		}
	}
	for t := range 64 {
		if len(tiers[t]) < mergeAt {
			continue
		}
		if packs := slices.DeleteFunc(tiers[t], func(p pack) bool { return !s.verify(p) }); len(packs) >= mergeAt {
			return packs
		}
	}
	return nil
}

// merge writes one pack with all objects of the small packs, so it replaces them.
func (s *store) merge(id string) error {
	packs := s.smallPacks()
	if len(packs) == 0 {
		return nil
	}
	var names strings.Builder
	for _, p := range packs {
		names.WriteString(p.name + "\n")
	}
	s.report.Merged.add(packs)
	return s.write(id, packs, names.String(), nil, "--stdin-packs")
}

// dropGarbage deletes the packs older than cutoff that hold only garbage, and
// rewrites the others with garbage as one pack without it.
func (s *store) dropGarbage(id string, garbage []string, cutoff time.Time) error {
	isGarbage := map[string]bool{}
	for _, object := range garbage {
		raw, err := hex.DecodeString(object)
		if err != nil {
			return err
		}
		isGarbage[string(raw)] = true
	}
	var useless, mixed, rest []pack
	kept, dropped := map[string]bool{}, map[string]bool{}
	for _, p := range s.packs {
		var keep, drop []string
		for id := range p.each() {
			if isGarbage[id] {
				drop = append(drop, id)
			} else {
				keep = append(keep, id)
			}
		}
		_, replaced := s.replacement(p)
		switch {
		case len(drop) == 0 || !s.time(p).Before(cutoff) || !s.verify(p):
			if !replaced {
				rest = append(rest, p)
			}
			continue
		case len(keep) == 0:
			useless = append(useless, p)
		case replaced:
			continue // Goes with the pack that replaces it.
		default:
			mixed = append(mixed, p)
			for _, id := range keep {
				kept[id] = true
			}
		}
		for _, id := range drop {
			dropped[id] = true
		}
	}
	for _, p := range rest {
		for id := range p.each() {
			delete(dropped, id)
		}
	}
	s.report.Dropped = hexLines(dropped)
	if err := s.delete(useless, &s.report.Garbage); err != nil || len(mixed) == 0 {
		return err
	}
	var names []string
	for _, p := range mixed {
		names = append(names, p.name)
	}
	s.report.Rewritten.add(mixed)
	return s.write(id, mixed, strings.Join(hexLines(kept), "\n")+"\n", names)
}

// write stores a pack of input that replaces packs, naming those in names. It is
// not older than any of them.
func (s *store) write(id string, packs []pack, input string, names []string, options ...string) error {
	at := s.now
	for _, p := range packs {
		if p.mtime.After(at) {
			at = p.mtime
		}
	}
	s.report.Until = at.Add(packExpire)
	if s.dryRun {
		return nil
	}
	g := s.f.Repo(id).With("GIT_OBJECT_DIRECTORY=" + s.f.Path("objects"))
	hash, err := s.f.writePack(g, filepath.Join(s.f.Path(id+".git"), "syncfolder"), input, names, options...)
	if err != nil {
		return err
	}
	s.f.setPackTime(hash, at)
	return nil
}

// hexLines returns raw IDs as sorted hex IDs.
func hexLines(ids map[string]bool) []string {
	var lines []string
	for id := range ids {
		lines = append(lines, hex.EncodeToString([]byte(id)))
	}
	slices.Sort(lines)
	return lines
}
