package folder

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

// onlineOnly reports whether the file or directory at path is online-only:
// listed by the sync tool, but its content not yet downloaded.
var onlineOnly = isDataless

// parallelDownloads is how many online-only files and folders are downloaded at once.
const parallelDownloads = 8

// materialize downloads the online-only file at path by reading it, or lists
// the online-only directory; offline, this waits until the sync tool can download.
// Errors are ignored: a file the sync tool cannot deliver yet, as iCloud's
// "operation timed out" before the other machine uploaded it, stays online-only,
// and the reads after Resolve count it as not synced yet.
var materialize = func(path string) {
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		_, _ = os.ReadDir(path)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = io.Copy(io.Discard, f)
}

// downloadPath makes the sync tool download the online-only directories on the
// way to root, and root itself, top down: a directory is looked into only
// after its download, and waiting is called before each. A symlink, such as
// ~/Dropbox, counts as the directory it points to. It stops at a directory
// that stays online-only and returns it.
func downloadPath(root string, waiting func(files int, size int64)) (stuck []string, err error) {
	root = filepath.Clean(root)
	var dirs []string
	for dir := root; ; dir = filepath.Dir(dir) {
		dirs = append(dirs, dir)
		if filepath.Dir(dir) == dir {
			break
		}
	}
	for _, dir := range slices.Backward(dirs) {
		info, err := os.Stat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if !info.IsDir() || !onlineOnly(dir, info) {
			continue
		}
		waiting(0, 0)
		materialize(dir)
		if stillOnlineOnly(dir) {
			return []string{dir}, nil
		}
	}
	return nil, nil
}

// stillOnlineOnly reports whether path is online-only after its download, or
// cannot be checked; one that is gone is not.
func stillOnlineOnly(path string) bool {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	return err != nil || onlineOnly(path, info)
}

// download makes the sync tool download f's online-only files, so that neither
// the helper nor Git waits on one unannounced. Before each round of downloads,
// waiting gets the count and size of the files in it; files in
// online-only directories come in a later round. Each is downloaded once; it
// returns those still online-only after their download, sorted.
func (f Folder) download(waiting func(files int, size int64)) (stuck []string, err error) {
	done := map[string]bool{}
	for {
		var paths []string
		files, size := 0, int64(0)
		err := filepath.WalkDir(string(f), func(path string, de fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if done[path] {
				if de.IsDir() && stillOnlineOnly(path) {
					// Listing it would fail or wait again.
					return fs.SkipDir
				}
				return nil
			}
			info, err := de.Info()
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil || !onlineOnly(path, info) {
				return err
			}
			paths = append(paths, path)
			if de.IsDir() {
				// Listing it would wait for its download.
				return fs.SkipDir
			}
			files++
			size += info.Size()
			return nil
		})
		if err != nil {
			return nil, err
		}
		if len(paths) == 0 {
			for path := range done {
				if stillOnlineOnly(path) {
					stuck = append(stuck, path)
				}
			}
			slices.Sort(stuck)
			return stuck, nil
		}
		waiting(files, size)
		var wg sync.WaitGroup
		slots := make(chan struct{}, parallelDownloads)
		for _, path := range paths {
			done[path] = true
			slots <- struct{}{}
			wg.Add(1)
			go func() {
				defer wg.Done()
				materialize(path)
				<-slots
			}()
		}
		wg.Wait()
	}
}
