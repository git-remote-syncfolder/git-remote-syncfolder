package helper

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/eventlog"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/folder"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
)

// Status prints the refs of a syncfolder remote as this checkout's last fetch
// or push cached them: who pushed each one and why conflict and renamed names
// exist. It changes nothing.
func Status(args []string) error {
	r, rest, err := findRemote(args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return errors.New("usage: git-remote-syncfolder --status [{remote}]")
	}
	path, err := folderPath(r.base, strings.TrimPrefix(r.url, "syncfolder::"))
	if err != nil {
		return err
	}
	f := folder.Folder(path)
	if err := f.Usable(); err != nil {
		return err
	}
	format, err := f.Format()
	if err != nil {
		return err
	}
	// Without the folder, the cached values may be gone too; a fetch shows it empty.
	var v eventlog.View
	if format != "" {
		if err := r.requireCache(); err != nil {
			return err
		}
		if v, err = readView(r.cache, nil); err != nil {
			return err
		}
	}
	fmt.Printf("%s  %s  (this checkout: %s..)\nas of the last fetch or push; git fetch %s updates it\n\n",
		Sanitize(r.name), Sanitize(r.url), abbrev(r.id), Sanitize(r.name))
	if format == "" {
		warnTo(nil, "%s does not exist yet; the first push creates it", path)
		return nil
	}
	printStatus(os.Stdout, v, r.id)
	return nil
}

// readView combines the logs in the cache at dir, as its last refresh did,
// without changing it; it warns on stderr, or os.Stderr if nil.
func readView(dir string, stderr io.Writer) (eventlog.View, error) {
	c := &cache{Repo: git.Bare(dir), stderr: stderr}
	var err error
	if c.format, err = c.Run("rev-parse", "--show-object-format"); err != nil {
		return eventlog.View{}, err
	}
	logs, _, err := c.cachedLogs()
	if err != nil {
		return eventlog.View{}, err
	}
	v := c.combine(logs)
	missing, err := c.missing(v)
	for _, line := range slices.Sorted(maps.Values(missing)) {
		c.warn("%s", line)
	}
	if len(missing) > 0 {
		c.warn("%s", lostHint)
	}
	return v, err
}

// printStatus writes HEAD, then each shown name with its value, push date and
// pusher, and below it why it exists unless it is a plain push; then the refs
// not shown and why.
func printStatus(out io.Writer, v eventlog.View, self string) {
	type row struct {
		name, orig eventlog.RefName
		e          eventlog.Entry
	}
	renamed := map[eventlog.RefName]eventlog.Rename{}
	for _, r := range v.Renamed {
		renamed[r.Shown] = r
	}
	var rows []row
	for ref, rv := range v.Refs {
		if !ref.IsHEAD() {
			rows = append(rows, row{ref, ref, rv.Live()[0]})
		}
	}
	for name, e := range v.Names {
		orig := name
		if r, ok := renamed[name]; ok {
			orig = r.Name
		}
		rows = append(rows, row{name, orig, e})
	}
	slices.SortFunc(rows, func(x, y row) int { return strings.Compare(x.name.String(), y.name.String()) })

	// A row is a conflict name when it was not pushed under its original name.
	winner := map[eventlog.RefName]string{}
	losers := map[eventlog.RefName][]string{}
	width := 0
	for _, r := range rows {
		if r.orig == r.e.Ref {
			winner[r.e.Ref] = shortRef(r.name.String())
		} else {
			losers[r.e.Ref] = append(losers[r.e.Ref], shortRef(r.name.String()))
		}
		width = max(width, utf8.RuneCountInString(Sanitize(shortRef(r.name.String()))))
	}

	if head, ok := v.Refs[eventlog.Head]; ok {
		if target, ok := head.Live()[0].Value.Ref(); ok {
			fmt.Fprintf(out, "HEAD -> %s\n", Sanitize(shortRef(target.String())))
		}
	}
	for _, r := range rows {
		value := r.e.Value.String()
		if r.e.Value.IsObject() {
			value = abbrev(value)
		} else {
			value = "-> " + shortRef(value)
		}
		by := cmp.Or(r.e.Name, r.e.Checkout)
		if r.e.Checkout == self {
			by += " (this checkout)"
		}
		fmt.Fprintf(out, "%-*s  %s  %s  %s\n", width, Sanitize(shortRef(r.name.String())), Sanitize(value),
			time.Unix(r.e.Date, 0).Format("2006-01-02 15:04"), Sanitize(by))
		var why []string
		if base := shortRef(r.e.Ref.String()); r.orig != r.e.Ref {
			// Only a winner under its own name accepts the merge.
			switch shown, ok := winner[r.e.Ref]; {
			case shown == base:
				why = append(why, fmt.Sprintf("diverged from %s: merge it into %s, then delete it", base, base))
			case ok:
				why = append(why, fmt.Sprintf("diverged from %s, which is shown as %s", base, shown))
			default:
				why = append(why, fmt.Sprintf("diverged from %s, which is not shown", base))
			}
		} else if l := losers[r.e.Ref]; len(l) > 0 {
			why = append(why, "diverged: this push wins over "+strings.Join(l, ", "))
		}
		if rn, ok := renamed[r.name]; ok {
			why = append(why, renamedWhy(rn))
		}
		for _, w := range why {
			fmt.Fprintf(out, "    %s\n", Sanitize(w))
		}
	}

	var hidden []string
	for _, d := range v.Dropped {
		hidden = append(hidden, droppedWhy(d))
	}
	for _, ig := range v.Ignored {
		hidden = append(hidden, ig.Ref.String()+": "+ig.Reason)
	}
	if len(hidden) > 0 {
		slices.Sort(hidden)
		fmt.Fprint(out, "\nnot shown:\n")
		for _, h := range hidden {
			fmt.Fprintf(out, "  %s\n", Sanitize(h))
		}
	}
}

// syncfolderRemote returns the URL, effective checkout ID and Git common dir
// of a syncfolder remote of the checkout, or why it has none.
func syncfolderRemote(repo git.Repo, remote string) (url, id, gitDir string, err error) {
	url, err = repo.Run("remote", "get-url", remote)
	if err != nil {
		return "", "", "", fmt.Errorf("remote %q is not a syncfolder remote", remote)
	}
	if !strings.HasPrefix(url, "syncfolder::") {
		return "", "", "", fmt.Errorf("remote %q has URL %q, not a syncfolder:: URL", remote, url)
	}
	seed, err := repo.Run("config", "remote."+remote+".syncfolderid")
	if err != nil || seed == "" {
		return "", "", "", fmt.Errorf("remote %q has no checkout ID; fetch or push from this checkout first", remote)
	}
	if !folder.ValidID(seed) {
		return "", "", "", fmt.Errorf("remote %q has an invalid syncfolderid; fetch or push from this checkout to replace it", remote)
	}
	if gitDir, err = repo.Run("rev-parse", "--path-format=absolute", "--git-common-dir"); err != nil {
		return "", "", "", err
	}
	return url, CheckoutID(seed, gitDir), gitDir, nil
}

// findCheckout finds the checkout as Git sets it up for a helper, without
// changing the process: its repo, and the directory relative URLs resolve
// against, which is the worktree root or, without a worktree, the cwd.
func findCheckout() (git.Repo, string, error) {
	gitDir, err := git.Working.Run("rev-parse", "--absolute-git-dir")
	if err != nil {
		// Git requires GIT_DIR to use a bare repository from inside it.
		gitDir, err = git.Working.With("GIT_DIR=.").Run("rev-parse", "--absolute-git-dir")
	}
	if err != nil {
		return git.Repo{}, "", fmt.Errorf("not in a Git checkout: %w", err)
	}
	base, err := git.Working.Run("rev-parse", "--show-toplevel")
	if err != nil {
		if base, err = os.Getwd(); err != nil {
			return git.Repo{}, "", err
		}
	}
	return git.Working.With("GIT_DIR=" + gitDir), base, nil
}
