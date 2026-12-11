package folder

import (
	"encoding/hex"
	"hash"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
)

// verifier caches pack content checks, so only packs actually considered are
// verified.
type verifier struct {
	f       Folder
	hashLen int
	newHash func() hash.Hash
	ok      map[string]bool
}

// verify reports whether p's content hashes to its trailer, once per pack.
func (v *verifier) verify(p pack) bool {
	if ok, seen := v.ok[p.name]; seen {
		return ok
	}
	ok := v.f.verifyPack(p.name, v.hashLen, v.newHash)
	v.ok[p.name] = ok
	return ok
}

// combiner is one run's view of the store: complete packs in rank order, the
// garbage and cutoff, and cached verification and coverage answers.
type combiner struct {
	now     time.Time
	cutoff  time.Time
	garbage map[string]bool
	confirm bool
	packs   []pack
	order   []pack
	index   map[string]int
	v       *verifier

	covered   map[string]bool
	deletable map[string]bool
}

// newCombiner reads the store and orders its packs by rank.
func (f Folder) newCombiner(format string, garbage []string, cutoff time.Time, confirm bool) (*combiner, error) {
	hashLen, newHash, err := hashFormat(format)
	if err != nil {
		return nil, err
	}
	packs, err := f.completePacks(format)
	if err != nil {
		return nil, err
	}
	c := &combiner{
		now: time.Now(), cutoff: cutoff, confirm: confirm,
		garbage: map[string]bool{}, packs: packs, index: map[string]int{},
		v:       &verifier{f: f, hashLen: hashLen, newHash: newHash, ok: map[string]bool{}},
		covered: map[string]bool{}, deletable: map[string]bool{},
	}
	for _, id := range garbage {
		c.garbage[id] = true
	}
	c.order = slices.Clone(packs)
	slices.SortFunc(c.order, compareRank)
	for i, p := range c.order {
		c.index[p.name] = i
	}
	return c, nil
}

// effTime returns p's modification time, a future one counting as now.
func (c *combiner) effTime(p pack) time.Time {
	if p.mtime.After(c.now) {
		return c.now
	}
	return p.mtime
}

// keeps reports whether p keeps id, which p must contain.
func (c *combiner) keeps(p pack, id []byte) bool {
	if len(c.garbage) == 0 {
		return true
	}
	return !(c.garbage[hex.EncodeToString(id)] && c.effTime(p).Before(c.cutoff))
}

// holdsGarbage reports whether p contains any garbage object.
func (c *combiner) holdsGarbage(p pack) bool {
	for off := 0; off+p.hashLen <= len(p.ids); off += p.hashLen {
		if c.garbage[hex.EncodeToString(p.ids[off:off+p.hashLen])] {
			return true
		}
	}
	return false
}

// dropsGarbage reports whether p is older than the cutoff and holds garbage.
func (c *combiner) dropsGarbage(p pack) bool {
	return c.effTime(p).Before(c.cutoff) && c.holdsGarbage(p)
}

// eachKept calls visit for each object p keeps.
func (c *combiner) eachKept(p pack, visit func(id []byte) bool) bool {
	for off := 0; off+p.hashLen <= len(p.ids); off += p.hashLen {
		id := p.ids[off : off+p.hashLen]
		if c.keeps(p, id) && !visit(id) {
			return false
		}
	}
	return true
}

// cover reports whether q, ranking earlier, covers id for a pack dated pTime:
// q keeps id, is not older and is verified.
func (c *combiner) cover(q pack, id []byte, pTime, qTime time.Time) bool {
	return q.hasID(id) && c.keeps(q, id) && !qTime.Before(pTime) && c.v.verify(q)
}

// anyCover reports whether a valid cover of p for id exists; old requires it to
// be at least packExpire old.
func (c *combiner) anyCover(p pack, id []byte, old bool) bool {
	oldest := c.now.Add(-packExpire)
	pTime := c.effTime(p)
	for i := c.index[p.name] - 1; i >= 0; i-- {
		q := c.order[i]
		if !c.cover(q, id, pTime, c.effTime(q)) {
			continue
		}
		if !old || !c.effTime(q).After(oldest) {
			return true
		}
	}
	return false
}

// isCovered reports whether every object p keeps has a valid cover.
func (c *combiner) isCovered(p pack) bool {
	if ok, seen := c.covered[p.name]; seen {
		return ok
	}
	ok := c.eachKept(p, func(id []byte) bool { return c.anyCover(p, id, false) })
	c.covered[p.name] = ok
	return ok
}

// isDeletable reports whether p is verified and every object it keeps has a
// valid cover old enough to allow the deletion.
func (c *combiner) isDeletable(p pack) bool {
	if ok, seen := c.deletable[p.name]; seen {
		return ok
	}
	ok := c.eachKept(p, func(id []byte) bool { return c.anyCover(p, id, !c.confirm) }) && c.v.verify(p)
	c.deletable[p.name] = ok
	return ok
}

// inputs returns the verified uncovered packs of the lowest tier with at least
// eight verified uncovered packs, plus the uncovered packs that drop garbage.
func (c *combiner) inputs() []pack {
	var uncovered []pack
	for _, p := range c.packs {
		if !c.isCovered(p) {
			uncovered = append(uncovered, p)
		}
	}
	var inputs []pack
	seen := map[string]bool{}
	add := func(p pack) {
		if !seen[p.name] && c.v.verify(p) {
			seen[p.name] = true
			inputs = append(inputs, p)
		}
	}
	for _, p := range c.tierInputs(uncovered) {
		add(p)
	}
	for _, p := range uncovered {
		if c.dropsGarbage(p) {
			add(p)
		}
	}
	return inputs
}

// tierInputs returns the verified packs of the lowest tier with at least eight
// verified uncovered packs.
func (c *combiner) tierInputs(packs []pack) []pack {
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
		if len(tiers[t]) < 8 {
			continue
		}
		var verified []pack
		for _, p := range tiers[t] {
			if c.v.verify(p) {
				verified = append(verified, p)
			}
		}
		if len(verified) >= 8 {
			return verified
		}
	}
	return nil
}

// combine deletes covered packs, then writes at most one new pack for its
// inputs. With no garbage it is Compact.
func (f Folder) combine(id, format string, garbage []string, cutoff time.Time, confirm bool) (CombineResult, error) {
	c, err := f.newCombiner(format, garbage, cutoff, confirm)
	if err != nil {
		return CombineResult{}, err
	}
	var res CombineResult
	for _, p := range c.order {
		if c.isDeletable(p) {
			if err := f.deletePack(p.name); err != nil {
				return res, err
			}
			res.DeletedPacks++
			res.DeletedBytes += p.size
		}
	}

	generation := 1
	for _, p := range c.packs {
		generation = max(generation, p.gen+1)
	}
	inputs := c.inputs()
	drops := slices.ContainsFunc(inputs, c.dropsGarbage)
	if len(inputs) >= 2 || drops {
		at := c.now
		for _, p := range inputs {
			if p.mtime.After(at) {
				at = p.mtime
			}
		}
		switch {
		case drops:
			err = f.writeGeneratedPack(id, format, c.garbageIDs(inputs), generation, at)
		case !mergeOutranks(inputs):
			err = f.writeGeneratedPack(id, format, mergeIDs(inputs), generation, at)
		default:
			err = f.writeMergePack(id, inputs, at)
		}
		if err != nil {
			return res, err
		}
		res.WrotePack = true
	}
	return res, nil
}

// garbageIDs returns what inputs keep and no valid cover already keeps.
func (c *combiner) garbageIDs(inputs []pack) map[string]bool {
	ids := map[string]bool{}
	for _, p := range inputs {
		c.eachKept(p, func(id []byte) bool {
			if !c.anyCover(p, id, false) {
				ids[hex.EncodeToString(id)] = true
			}
			return true
		})
	}
	return ids
}

// mergeIDs returns all objects of inputs.
func mergeIDs(inputs []pack) map[string]bool {
	ids := map[string]bool{}
	for _, p := range inputs {
		for off := 0; off+p.hashLen <= len(p.ids); off += p.hashLen {
			ids[hex.EncodeToString(p.ids[off:off+p.hashLen])] = true
		}
	}
	return ids
}

// mergeOutranks reports whether a merge holds more objects than every input.
func mergeOutranks(inputs []pack) bool {
	seen := map[string]bool{}
	maxCount := 0
	for _, p := range inputs {
		maxCount = max(maxCount, p.count())
		for off := 0; off+p.hashLen <= len(p.ids); off += p.hashLen {
			seen[string(p.ids[off:off+p.hashLen])] = true
		}
	}
	return len(seen) > maxCount
}

// readyAt returns when a later run without confirmation can delete p: per kept
// object, a cover not older than p by raw mtime, at q.mtime+packExpire.
func (c *combiner) readyAt(p pack) (time.Time, bool) {
	var at time.Time
	ok := c.eachKept(p, func(id []byte) bool {
		var earliest time.Time
		for i := c.index[p.name] - 1; i >= 0; i-- {
			q := c.order[i]
			if !c.cover(q, id, p.mtime, q.mtime) {
				continue
			}
			if t := q.mtime.Add(packExpire); earliest.IsZero() || t.Before(earliest) {
				earliest = t
			}
		}
		if earliest.IsZero() {
			return false
		}
		if earliest.After(at) {
			at = earliest
		}
		return true
	})
	return at, ok
}

// writeMergePack merges all objects of inputs, staged like a push, and dates it
// at at.
func (f Folder) writeMergePack(id string, inputs []pack, at time.Time) error {
	stage := filepath.Join(f.Path(id+".git"), "syncfolder")
	if err := os.MkdirAll(stage, 0o777); err != nil {
		return err
	}
	var in strings.Builder
	for _, p := range inputs {
		in.WriteString(p.name + "\n")
	}
	g := f.Repo(id).With("GIT_OBJECT_DIRECTORY=" + f.Path("objects"))
	hash, err := g.Pipe(in.String(), "-c", "pack.writeReverseIndex=true",
		"pack-objects", "--stdin-packs", "-q", filepath.Join(stage, "pack"))
	if err != nil {
		return err
	}
	if err := f.storePack(stage, hash); err != nil {
		return err
	}
	f.setPackTime(hash, at)
	return nil
}

// writeGeneratedPack writes ids and markers 1..generation, staged like a push,
// and dates it at at.
func (f Folder) writeGeneratedPack(id, format string, ids map[string]bool, generation int, at time.Time) error {
	tmp, err := os.MkdirTemp("", "git-remote-syncfolder-combine-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	markerDir := filepath.Join(tmp, "objects")
	repoDir := filepath.Join(tmp, "repo.git")
	if err := os.MkdirAll(markerDir, 0o777); err != nil {
		return err
	}
	if _, err := git.Bare("").Run("init", "-q", "--bare", "--object-format="+format, repoDir); err != nil {
		return err
	}
	g := git.Bare(repoDir).With("GIT_OBJECT_DIRECTORY=" + markerDir)
	for n := 1; n <= generation; n++ {
		oid, err := g.Pipe(markerContent(n), "hash-object", "-w", "--stdin")
		if err != nil {
			return err
		}
		ids[oid] = true
	}
	sorted := make([]string, 0, len(ids))
	for id := range ids {
		sorted = append(sorted, id)
	}
	slices.Sort(sorted)
	stage := filepath.Join(f.Path(id+".git"), "syncfolder")
	if err := os.MkdirAll(stage, 0o777); err != nil {
		return err
	}
	packRepo := git.Bare(repoDir).With("GIT_OBJECT_DIRECTORY="+f.Path("objects"),
		"GIT_ALTERNATE_OBJECT_DIRECTORIES="+markerDir)
	hash, err := packRepo.Pipe(strings.Join(sorted, "\n")+"\n", "-c", "pack.writeReverseIndex=true",
		"pack-objects", "-q", filepath.Join(stage, "pack"))
	if err != nil {
		return err
	}
	if err := f.storePack(stage, hash); err != nil {
		return err
	}
	f.setPackTime(hash, at)
	return nil
}

// setPackTime raises a stored pack's time to at; a mount may refuse it.
func (f Folder) setPackTime(hash string, at time.Time) {
	name := f.Path("objects", "pack", "pack-"+hash+".pack")
	info, err := os.Stat(name)
	if err == nil && info.ModTime().Before(at) {
		_ = os.Chtimes(name, at, at)
	}
}

// CombineResult reports what a run deleted, what a later run can delete, and
// whether it wrote a new pack.
type CombineResult struct {
	DeletedPacks int
	DeletedBytes int64
	PendingPacks int
	PendingBytes int64
	DeleteAfter  time.Time
	WrotePack    bool
}

// Compact combines the store without dropping any garbage.
func (f Folder) Compact(id, format string) error {
	_, err := f.combine(id, format, nil, time.Time{}, false)
	return err
}

// DropGarbage lets packs older than cutoff drop their garbage.
func (f Folder) DropGarbage(id, format string, garbage []string, cutoff time.Time, confirm bool) (CombineResult, error) {
	res, err := f.combine(id, format, garbage, cutoff, confirm)
	if err != nil {
		return res, err
	}
	after, err := f.newCombiner(format, garbage, cutoff, confirm)
	if err != nil {
		return res, err
	}
	for _, p := range after.order {
		if !after.isCovered(p) || !after.v.verify(p) {
			continue
		}
		t, ok := after.readyAt(p)
		if !ok {
			continue
		}
		res.PendingPacks++
		res.PendingBytes += p.size
		if t.After(res.DeleteAfter) {
			res.DeleteAfter = t
		}
	}
	return res, nil
}
