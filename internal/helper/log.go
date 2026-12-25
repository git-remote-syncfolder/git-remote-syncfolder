package helper

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/folder"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
)

// ErrUsage reports invalid arguments to a direct command.
var ErrUsage = errors.New("invalid arguments")

// Log runs git log with args on the push logs of all checkouts, as this
// checkout's last fetch or push cached them; it changes nothing.
func Log(args []string) error {
	r, args, err := findRemote(args)
	if err != nil {
		return err
	}
	if err := r.requireCache(); err != nil {
		return err
	}
	// The cache borrows objects from the folder's store.
	if _, _, err := r.resolve(); err != nil {
		return err
	}
	// With the user's config, unlike the cache's own repo.
	c := &cache{Repo: git.Working, dir: r.cache}
	cmd := c.withMerges().Command(append([]string{"--git-dir=" + r.cache, "log", "--glob=" + logsPrefix + "*"}, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// cachedRemote is a syncfolder remote of the checkout repo and its cache; base
// is the directory its relative URL resolves against.
type cachedRemote struct {
	repo                       git.Repo
	name, url, id, cache, base string
}

// findRemote finds the checkout and picks the remote: a first argument
// without a leading "-" names it, else the checkout's only syncfolder remote.
// It returns the other arguments.
func findRemote(args []string) (cachedRemote, []string, error) {
	repo, base, err := findCheckout()
	if err != nil {
		return cachedRemote{}, nil, err
	}
	r := cachedRemote{repo: repo, base: base}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		r.name, args = args[0], args[1:]
	} else if r.name, err = onlySyncfolderRemote(repo); err != nil {
		return cachedRemote{}, nil, err
	}
	var gitDir string
	if r.url, r.id, gitDir, err = syncfolderRemote(repo, r.name); err != nil {
		return cachedRemote{}, nil, err
	}
	r.cache = filepath.Join(gitDir, "syncfolder", r.id)
	return r, args, nil
}

// resolve returns the remote's folder path and version folder, with its
// online-only files downloaded.
func (r cachedRemote) resolve() (string, folder.Folder, error) {
	path, err := folderPath(r.base, strings.TrimPrefix(r.url, "syncfolder::"))
	if err != nil {
		return "", "", err
	}
	f, err := folder.Resolve(path, waitingFor(nil, path))
	return path, f, err
}

// requireCache reports a cache that holds no log yet, which a fetch fills; it
// reads only refs, so it never waits for an online-only file.
func (r cachedRemote) requireCache() error {
	if out, err := git.Bare(r.cache).Run("for-each-ref", "--count=1", "--format=%(refname)", logsPrefix); err != nil || out == "" {
		return fmt.Errorf("no push log of remote %q cached yet; run git fetch %s first", r.name, r.name)
	}
	return nil
}

// onlySyncfolderRemote returns the checkout's one syncfolder remote.
func onlySyncfolderRemote(repo git.Repo) (string, error) {
	names, err := repo.Run("remote")
	if err != nil {
		return "", err
	}
	var found []string
	for _, name := range strings.Fields(names) {
		if url, err := repo.Run("remote", "get-url", name); err == nil && strings.HasPrefix(url, "syncfolder::") {
			found = append(found, name)
		}
	}
	switch len(found) {
	case 0:
		return "", errors.New("no syncfolder remote in this checkout")
	case 1:
		return found[0], nil
	default:
		return "", fmt.Errorf("several syncfolder remotes: %s; name one", strings.Join(found, ", "))
	}
}
