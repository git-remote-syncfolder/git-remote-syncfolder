// Package folder is the synced folder's layout: version folders, README.txt, the
// shared object store and one checkout repo per checkout.
package folder

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
)

// Folder is a version folder; the zero value means no version folder.
type Folder string

// readme is written once into a new folder.
const readme = `This folder is a Git remote managed by git-remote-syncfolder.
Do not edit, move or delete files in it; use Git with a syncfolder:: URL.
https://gitlab.com/git-remote-syncfolder/git-remote-syncfolder
`

var (
	checkoutRepoName = regexp.MustCompile(`^[0-9a-f]{32}\.git$`)
	checkoutID       = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// ValidID reports whether id is a checkout ID or seed.
func ValidID(id string) bool { return checkoutID.MatchString(id) }

// Path joins elem to the folder's path; the zero Folder's paths are "", which
// never exist.
func (f Folder) Path(elem ...string) string {
	if f == "" {
		return ""
	}
	return filepath.Join(append([]string{string(f)}, elem...)...)
}

// Repo returns the checkout repo of id. Never call it on the zero Folder: Git
// would use the current directory's repo.
func (f Folder) Repo(id string) git.Repo { return git.Bare(f.Path(id + ".git")) }

// entries lists the names in the folder matching keep; a missing folder is empty.
func (f Folder) entries(keep func(fs.DirEntry) bool) ([]string, error) {
	des, err := os.ReadDir(string(f))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var names []string
	for _, de := range des {
		if keep(de) {
			names = append(names, de.Name())
		}
	}
	return names, err
}

// IDs lists the checkout IDs with a repo in the folder; anything else is ignored.
func (f Folder) IDs() ([]string, error) {
	names, err := f.entries(func(de fs.DirEntry) bool { return de.IsDir() && checkoutRepoName.MatchString(de.Name()) })
	for i, name := range names {
		names[i] = strings.TrimSuffix(name, ".git")
	}
	return names, err
}

// legacyMarkerPrefix marks folders made before version folders.
const legacyMarkerPrefix = "git-remote-syncfolder-marker-"

// versionEntry matches a version folder name and captures its number.
var versionEntry = regexp.MustCompile(`^v([0-9]+)-`)

// versionName returns this version's folder name for format.
func versionName(format string) string { return "v1-" + format }

// Resolve returns this version's folder under root, with its online-only files
// and the online-only directories on the way to it downloaded; before the first
// download, it calls waiting, if not nil, once. It fails if one stays
// online-only. A missing root returns the zero Folder.
func Resolve(root string, waiting func(files int, size int64)) (Folder, error) {
	once := func(int, int64) {}
	if waiting != nil {
		announced := false
		once = func(files int, size int64) {
			if !announced {
				announced = true
				waiting(files, size)
			}
		}
	}
	stuck, err := downloadPath(root, once)
	if err != nil {
		return "", err
	}
	var f Folder
	if len(stuck) == 0 {
		if f, err = find(root); err != nil || f == "" {
			return f, err
		}
		if stuck, err = f.download(once); err != nil {
			return "", err
		}
	}
	if len(stuck) > 0 {
		return "", cannotDownload(root, stuck)
	}
	return f, nil
}

// cannotDownload reports the online-only files under root that the sync tool
// could not deliver: Git fails on a pack it cannot read, so nothing may run.
func cannotDownload(root string, stuck []string) error {
	noun := "folder"
	for _, path := range stuck {
		if info, err := os.Stat(path); err != nil || !info.IsDir() {
			noun = "file"
			break
		}
	}
	if len(stuck) > 1 {
		noun += "s"
	}
	example, err := filepath.Rel(root, stuck[0])
	if err != nil || example == "." || !filepath.IsLocal(example) {
		example = stuck[0]
	}
	return fmt.Errorf("cannot download %d online-only %s (listed by the sync tool, but not on this machine) in %s, e.g. %s; "+
		"this machine may be offline, or another machine may not have finished uploading; "+
		"try again later, or make the folder available offline", len(stuck), noun, root, example)
}

// find returns this version's folder under root, or the zero Folder if root is
// missing.
func find(root string) (Folder, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		// Windows reports a file as not existing here.
		if info, statErr := os.Stat(root); statErr == nil && !info.IsDir() {
			return "", fmt.Errorf("%s exists but is not a git-remote-syncfolder folder; choose a new path", root)
		}
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	var own, other, legacy []string
	readme := false
	for _, e := range entries {
		name := e.Name()
		if m := versionEntry.FindStringSubmatch(name); m != nil {
			n := m[1]
			if n[0] != '0' && n != "1" {
				return "", fmt.Errorf("%s has version folder %q, created by a newer version of git-remote-syncfolder; upgrade git-remote-syncfolder", root, name)
			}
			if name == versionName("sha1") || name == versionName("sha256") {
				own = append(own, name)
			} else {
				other = append(other, name)
			}
		} else if strings.HasPrefix(name, legacyMarkerPrefix) {
			legacy = append(legacy, name)
		} else if name == "README.txt" {
			readme = true
		}
	}
	if len(legacy) > 0 {
		return "", fmt.Errorf("%s has marker %q, created by a release before version folders; push to a new folder to migrate", root, legacy[0])
	}
	if len(own) == 2 {
		return "", fmt.Errorf("%s has several version folders (%s): two machines initialized it with different object formats", root, strings.Join(own, ", "))
	}
	if len(other) > 0 {
		return "", fmt.Errorf("%s has unsupported version folder(s) %s; this version of git-remote-syncfolder only reads %q or %q", root, strings.Join(other, ", "), versionName("sha1"), versionName("sha256"))
	}
	if len(own) == 1 {
		return Folder(filepath.Join(root, own[0])), nil
	}
	if readme {
		return "", fmt.Errorf("%s has git-remote-syncfolder files but no version folder; the sync may be incomplete; wait, or choose another path if this is not yours", root)
	}
	return "", fmt.Errorf("%s exists but is not a git-remote-syncfolder folder; choose a new path", root)
}

// Format returns the object format from this version folder's name, or "".
func (f Folder) Format() string {
	switch filepath.Base(string(f)) {
	case versionName("sha1"):
		return "sha1"
	case versionName("sha256"):
		return "sha256"
	}
	return ""
}

// Create sets up root for format if needed, then returns its version folder;
// unlike Resolve, it downloads nothing. The version folder comes before
// README.txt, so an interrupted create still works.
func Create(root, format string) (Folder, error) {
	f, err := find(root)
	if err != nil {
		return "", err
	}
	if f != "" && f.Format() != format {
		return "", fmt.Errorf("the folder holds %s objects, this repository %s", f.Format(), format)
	}
	if f == "" {
		f = Folder(filepath.Join(root, versionName(format)))
	}
	if err := mkdirAll(f.Path("objects", "pack"), 0o777); err != nil {
		return "", err
	}
	if err := createFile(filepath.Join(root, "README.txt"), readme); err != nil {
		return "", err
	}
	return f, nil
}

// mkdirAll is os.MkdirAll; a test replaces it to fail a step of Create.
var mkdirAll = os.MkdirAll

// createFile writes a file unless it exists.
func createFile(path, content string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = file.WriteString(content)
	return errors.Join(err, file.Close())
}

// InitCheckout creates the checkout repo of id unless it is complete: the
// empty tree for events is written before the alternates, so it never
// freshens a shared pack.
func (f Folder) InitCheckout(id string) error {
	if !ValidID(id) {
		return fmt.Errorf("invalid checkout ID %q", id)
	}
	dir := f.Path(id + ".git")
	alternates := filepath.Join(dir, "objects", "info", "alternates")
	if b, err := os.ReadFile(alternates); err == nil && string(b) == "../../objects\n" {
		return nil
	}
	args := []string{"init", "-q", "--bare", "--template=", "--object-format=" + f.Format()}
	if git.AtLeast(2, 45) {
		args = append(args, "--ref-format=files")
	}
	g := git.Bare(dir)
	if _, err := g.Run(args...); err != nil {
		return err
	}
	if _, err := g.Run("config", "gc.auto", "0"); err != nil {
		return err
	}
	if _, err := g.Run("mktree"); err != nil {
		return err
	}
	return os.WriteFile(alternates, []byte("../../objects\n"), 0o666)
}

// Git can rebuild reverse indexes in memory instead of syncing a third file per pack.
const noReverseIndex = "pack.writeReverseIndex=false"

// Repack rolls g's loose objects and packs into a geometric series, using only
// its own objects, with no bitmaps or server info.
func Repack(g git.Repo) error {
	_, err := g.Run("-c", noReverseIndex,
		"repack", "--geometric=2", "-d", "-l", "-n", "-q", "--no-write-bitmap-index")
	return err
}

// packRefsAt is how many loose refs PackRefs packs: each pack rewrites the whole
// packed-refs file, which then syncs again.
const packRefsAt = 16

// PackRefs packs the snapshot refs of g, the repo at dir, once packRefsAt are
// loose, to sync fewer files. The log ref stays loose, so that files synced out
// of order never hide it; Git itself never packs per-worktree refs.
func PackRefs(g git.Repo, dir string) error {
	loose := 0
	err := fs.WalkDir(os.DirFS(dir), "refs", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			loose++
			return nil
		}
		switch path {
		case "refs/syncfolder", "refs/bisect", "refs/worktree", "refs/rewritten":
			return fs.SkipDir
		}
		return nil
	})
	if err != nil || loose < packRefsAt {
		return err
	}
	_, err = g.Run("pack-refs", "--all", "--exclude=refs/syncfolder/*")
	return err
}

// RemoveLocks deletes stale *.lock files and the packed-refs.new left by a
// crash in a repo; Git fails while they exist.
func RemoveLocks(dir string) error {
	packedNew := filepath.Join(dir, "packed-refs.new")
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && (strings.HasSuffix(path, ".lock") || path == packedNew) {
			err = remove(path)
		}
		return err
	})
}

// WritePack packs the objects of revs (rev-list input) into the store,
// staging the files in dir; g must reach all objects. An empty pack, as a
// delete push has, is dropped.
func (f Folder) WritePack(g git.Repo, dir, revs string) error {
	_, err := f.writePack(g, dir, revs, nil, "--revs")
	return err
}

// WriteObjects packs the listed object IDs, one per line, like WritePack.
func (f Folder) WriteObjects(g git.Repo, dir, ids string) error {
	_, err := f.writePack(g, dir, ids, nil)
	return err
}

// writePack runs pack-objects with input and extra options, then stores the
// pack; it returns the pack's hash. If the pack replaces others, input lists
// object IDs. A pack with a name that another one already replaces, as of a
// repeated push after --gc, gets a new one by replacing that name itself.
func (f Folder) writePack(g git.Repo, dir, input string, replaces []string, options ...string) (string, error) {
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return "", err
	}
	packs, err := f.completePacks()
	if err != nil {
		return "", err
	}
	hashLen, newHash, err := hashFormat(f.Format())
	if err != nil {
		return "", err
	}
	for {
		hash, err := packObjects(g, dir, input, replaces, options)
		if err != nil {
			return "", err
		}
		marker := markerID("pack-"+hash, newHash)
		if !slices.ContainsFunc(packs, func(p pack) bool { return p.hasID(marker) }) {
			return hash, f.storePack(dir, hash)
		}
		staged := filepath.Join(dir, "pack-"+hash)
		data, err := os.ReadFile(staged + ".idx")
		if err != nil {
			return "", err
		}
		index, err := parsePackIndex(data, hashLen, newHash)
		if err != nil {
			return "", err
		}
		var ids strings.Builder
		for id := range (pack{ids: index.ids, hashLen: hashLen}).each() {
			fmt.Fprintf(&ids, "%x\n", id)
		}
		if err := errors.Join(remove(staged+".pack"), remove(staged+".idx")); err != nil {
			return "", err
		}
		input, options, replaces = ids.String(), nil, append(slices.Clone(replaces), "pack-"+hash)
	}
}

// packObjects writes a pack of input to dir, with a marker for each name in
// replaces, and returns its hash. The markers reach no repo's own objects.
func packObjects(g git.Repo, dir, input string, replaces, options []string) (string, error) {
	if len(replaces) > 0 {
		tmp, err := os.MkdirTemp("", "git-remote-syncfolder-markers-")
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(tmp)
		for _, name := range replaces {
			id, err := g.With("GIT_OBJECT_DIRECTORY="+tmp).Pipe(markerContent(name), "hash-object", "-w", "--stdin")
			if err != nil {
				return "", err
			}
			input += id + "\n"
		}
		alternates := tmp
		if old := g.Getenv("GIT_ALTERNATE_OBJECT_DIRECTORIES"); old != "" {
			alternates += string(os.PathListSeparator) + old
		}
		g = g.With("GIT_ALTERNATE_OBJECT_DIRECTORIES=" + alternates)
	}
	args := append([]string{"-c", noReverseIndex, "pack-objects", "-q"}, options...)
	return g.Pipe(input, append(args, filepath.Join(dir, "pack"))...)
}

// setPackTime raises a stored pack's time to at; a mount may refuse it.
func (f Folder) setPackTime(hash string, at time.Time) {
	name := f.Path("objects", "pack", "pack-"+hash+".pack")
	info, err := os.Stat(name)
	if err == nil && info.ModTime().Before(at) {
		_ = os.Chtimes(name, at, at)
	}
}

// storePack moves a staged pack into the store, the index last. An existing
// copy is kept only if it is complete and content-verified; a staged file it
// lacks is still moved in. A moved pack file is dated now, as its age is the
// time it had to upload, even if a failed store left it staged long ago.
func (f Folder) storePack(dir, hash string) error {
	empty, err := packEmpty(filepath.Join(dir, "pack-"+hash+".pack"))
	if err != nil {
		return err
	}
	name := "pack-" + hash + ".pack"
	keep := false
	if !empty {
		if _, err := os.Stat(f.Path("objects", "pack", name)); err == nil {
			hashLen, newHash, err := hashFormat(f.Format())
			if err != nil {
				return err
			}
			if _, complete := f.readPack(name, hashLen, newHash); complete {
				keep = f.verifyPack(name, hashLen, newHash)
			}
		}
	}
	for _, ext := range []string{".pack", ".idx"} {
		name := "pack-" + hash + ext
		src, dst := filepath.Join(dir, name), f.Path("objects", "pack", name)
		drop := empty
		if keep {
			_, err := os.Stat(dst)
			drop = err == nil
		}
		if drop {
			if err := remove(src); err != nil {
				return err
			}
			continue
		}
		if ext == ".pack" {
			// Best effort: some mounts refuse; only a long-staged pack then
			// enters with its old time.
			now := time.Now()
			_ = os.Chtimes(src, now, now)
		}
		if err := rename(src, dst); err != nil {
			return err
		}
	}
	return nil
}

// packEmpty reports whether the pack file holds no objects.
func packEmpty(path string) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	var header [12]byte
	if _, err := io.ReadFull(file, header[:]); err != nil {
		return false, err
	}
	return binary.BigEndian.Uint32(header[8:]) == 0, nil
}
