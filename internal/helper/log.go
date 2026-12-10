package helper

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
)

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
	cmd := git.Working.Command(append([]string{"--git-dir=" + r.cache, "log", "--glob=" + logsPrefix + "*"}, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// cachedRemote is a syncfolder remote of the checkout and its cache.
type cachedRemote struct{ name, url, id, cache string }

// findRemote enters the checkout and picks the remote: a first argument
// without a leading "-" names it, else the checkout's only syncfolder remote.
// It returns the other arguments.
func findRemote(args []string) (cachedRemote, []string, error) {
	if err := enterCheckout(); err != nil {
		return cachedRemote{}, nil, err
	}
	var r cachedRemote
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		r.name, args = args[0], args[1:]
	} else {
		var err error
		if r.name, err = onlySyncfolderRemote(); err != nil {
			return cachedRemote{}, nil, err
		}
	}
	var err error
	if r.url, r.id, err = syncfolderRemote(r.name); err != nil {
		return cachedRemote{}, nil, err
	}
	gitDir, err := git.Working.Run("rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return cachedRemote{}, nil, err
	}
	r.cache = filepath.Join(gitDir, "syncfolder", r.id)
	return r, args, nil
}

// requireCache reports a cache that holds no log yet, which a fetch fills.
func (r cachedRemote) requireCache() error {
	if out, err := git.Bare(r.cache).Run("for-each-ref", "--count=1", logsPrefix); err != nil || out == "" {
		return fmt.Errorf("no push log of remote %q cached yet; run git fetch %s first", r.name, r.name)
	}
	return nil
}

// onlySyncfolderRemote returns the checkout's one syncfolder remote.
func onlySyncfolderRemote() (string, error) {
	names, err := git.Working.Run("remote")
	if err != nil {
		return "", err
	}
	var found []string
	for _, name := range strings.Fields(names) {
		if url, err := git.Working.Run("remote", "get-url", name); err == nil && strings.HasPrefix(url, "syncfolder::") {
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
