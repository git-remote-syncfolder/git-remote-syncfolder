// Package folder is the synced folder's layout: format markers, README.txt, the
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
	"strings"
	"time"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
)

// Folder is the path of a synced folder.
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

// Path joins elem to the folder's path.
func (f Folder) Path(elem ...string) string {
	return filepath.Join(append([]string{string(f)}, elem...)...)
}

// Repo returns the checkout repo of id.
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

// MarkerPrefix starts the name of the folder's format marker.
const MarkerPrefix = "git-remote-syncfolder-marker-"

// markerName is the exact name of a format marker this version writes.
func markerName(format string) string { return MarkerPrefix + "v3-" + format }

// Format returns the object format named by the folder's
// git-remote-syncfolder-marker-v3-<format> marker, or "" for a missing marker.
func (f Folder) Format() (string, error) {
	var markers, unknown []string
	entries, err := f.entries(func(de fs.DirEntry) bool { return strings.HasPrefix(de.Name(), MarkerPrefix) })
	if err != nil {
		return "", err
	}
	for _, name := range entries {
		switch name {
		case markerName("sha1"), markerName("sha256"):
			markers = append(markers, name)
		default:
			unknown = append(unknown, name)
		}
	}
	if len(markers) == 0 {
		if len(unknown) == 0 {
			return "", nil
		}
		return "", fmt.Errorf("%s has marker %q; this version of git-remote-syncfolder only reads %q or %q; it was created by another version: push to a new folder to migrate", f, unknown[0], markerName("sha1"), markerName("sha256"))
	}
	if len(markers) > 1 {
		return "", fmt.Errorf("%s has several markers (%s): two machines initialized it with different object formats; delete the folder and push again", f, strings.Join(markers, ", "))
	}
	return strings.TrimPrefix(markers[0], MarkerPrefix+"v3-"), nil
}

// Usable returns an error unless f is a syncfolder folder or does not exist yet.
func (f Folder) Usable() error {
	switch _, err := os.Stat(string(f)); {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	}
	format, err := f.Format()
	if err != nil {
		return err
	}
	if format != "" {
		return nil
	}
	// Its README.txt or checkout repos make it a folder whose marker has not synced yet.
	ids, err := f.IDs()
	if err != nil {
		return err
	}
	if b, _ := os.ReadFile(f.Path("README.txt")); string(b) == readme || len(ids) > 0 {
		return fmt.Errorf("%s has git-remote-syncfolder files but no marker; the sync may be incomplete", f)
	}
	return fmt.Errorf("%s exists but is not a git-remote-syncfolder folder; choose a new path", f)
}

// Create sets up a new folder for the object format; it never rewrites existing
// files. The marker comes first, so a create that is interrupted later leaves a
// folder Usable accepts, and the next push finishes it.
func (f Folder) Create(format string) error {
	if err := f.Usable(); err != nil {
		return err
	}
	if err := os.MkdirAll(string(f), 0o777); err != nil {
		return err
	}
	if err := createFile(f.Path(markerName(format)), ""); err != nil {
		return err
	}
	if err := mkdirAll(f.Path("objects", "pack"), 0o777); err != nil {
		return err
	}
	return createFile(f.Path("README.txt"), readme)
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
func (f Folder) InitCheckout(id, format string) error {
	if !ValidID(id) {
		return fmt.Errorf("invalid checkout ID %q", id)
	}
	dir := f.Path(id + ".git")
	alternates := filepath.Join(dir, "objects", "info", "alternates")
	if b, err := os.ReadFile(alternates); err == nil && string(b) == "../../objects\n" {
		return nil
	}
	args := []string{"init", "-q", "--bare", "--template=", "--object-format=" + format}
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

// RepackCheckout rolls the checkout repo's loose objects and packs into a
// geometric series, using only its own objects and no bitmaps.
func (f Folder) RepackCheckout(id string) error {
	_, err := git.Bare(f.Path(id+".git")).Run("repack", "--geometric=2", "-d", "-l", "-q", "--no-write-bitmap-index")
	return err
}

// RemoveLocks deletes stale *.lock files left by a crash in a repo.
func RemoveLocks(dir string) error {
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(path, ".lock") {
			err = os.Remove(path)
		}
		return err
	})
}

// WritePack packs the objects of revs (rev-list input) into the store,
// staging the files in dir; g must reach all objects. An empty pack, as a
// delete push has, is dropped.
func (f Folder) WritePack(g git.Repo, dir, revs string) error {
	return f.writePack(g, dir, revs, "--revs")
}

// WriteObjects packs the listed object IDs, one per line, like WritePack.
func (f Folder) WriteObjects(g git.Repo, dir, ids string) error {
	return f.writePack(g, dir, ids)
}

// writePack runs pack-objects with input and extra options, then stores the pack.
func (f Folder) writePack(g git.Repo, dir, input string, options ...string) error {
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return err
	}
	args := append([]string{"-c", "pack.writeReverseIndex=true", "pack-objects", "-q"}, options...)
	hash, err := g.Pipe(input, append(args, filepath.Join(dir, "pack"))...)
	if err != nil {
		return err
	}
	return f.storePack(dir, hash)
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
			hashLen := len(hash) / 2
			if newHash := hashFor(hashLen); newHash != nil {
				if _, complete := f.readPack(name, hashLen, newHash); complete {
					keep = f.verifyPack(name, hashLen, newHash)
				}
			}
		}
	}
	for _, ext := range []string{".pack", ".rev", ".idx"} {
		name := "pack-" + hash + ext
		src, dst := filepath.Join(dir, name), f.Path("objects", "pack", name)
		drop := empty
		if keep {
			_, err := os.Stat(dst)
			drop = err == nil
		}
		if drop {
			if err := os.Remove(src); err != nil {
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
		if err := os.Rename(src, dst); err != nil {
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
