// Package helper is the Git remote helper for syncfolder:: URLs: the protocol,
// the private cache that fetches peer logs, and push.
package helper

import (
	"bufio"
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/eventlog"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/folder"
	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
)

// helper serves one remote-helper session for a remote and its folder.
type helper struct {
	work       git.Repo  // the working repo, as Git set it up for the session
	stderr     io.Writer // where warnings and the conflict block go; nil is os.Stderr
	root       string    // synced folder root, as named by the remote URL
	f          folder.Folder
	remote     string
	self       string // checkout ID; empty without a named remote
	gitDir     string // working repo's common dir; empty outside a repo, as the next two
	objects    string // working repo's object directory
	workFormat string // working repo's object format
	temp       string // temporary cache dir without a checkout ID
	c          *cache
	st         *state
	merge      bool // syncfolder.automerge is set
	dryRun     bool
	quiet      bool // verbosity 0: no informational conflict block
	verbose    bool // verbosity 2 or more: report the merge and cleanup after a push
}

// Run serves one remote-helper session on stdin and stdout, as Git starts it.
func Run(remote, url string) error {
	h, err := newHelper(git.Working, nil, remote, url)
	if err != nil {
		return err
	}
	defer h.close()
	return h.serve(bufio.NewReader(os.Stdin), bufio.NewWriter(os.Stdout))
}

// Sanitize replaces control and format characters with '?' so untrusted
// names cannot inject terminal escapes; ordinary Unicode is kept.
func Sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			return '?'
		}
		return r
	}, s)
}

// warnTo prints a warning on w, or on stderr if w is nil, after sanitizing its
// arguments.
func warnTo(w io.Writer, format string, a ...any) {
	for i, v := range a {
		switch v := v.(type) {
		case string:
			a[i] = Sanitize(v)
		case error:
			a[i] = Sanitize(v.Error())
		case fmt.Stringer:
			a[i] = Sanitize(v.String())
		}
	}
	fmt.Fprintf(orStderr(w), "git-remote-syncfolder: "+format+"\n", a...)
}

// onceWriter writes each distinct message once, so a session that refreshes
// twice or warns from helper and cache alike repeats nothing.
type onceWriter struct {
	w    io.Writer
	seen map[string]bool
}

func (o *onceWriter) Write(p []byte) (int, error) {
	if o.seen[string(p)] {
		return len(p), nil
	}
	if o.seen == nil {
		o.seen = map[string]bool{}
	}
	o.seen[string(p)] = true
	return o.w.Write(p)
}

// orStderr returns w, or os.Stderr if w is nil.
func orStderr(w io.Writer) io.Writer {
	if w == nil {
		return os.Stderr
	}
	return w
}

// sizeText returns size in kB or MB.
func sizeText(size int64) string {
	if size < 999_950 {
		return fmt.Sprintf("%.1f kB", float64(size)/1e3)
	}
	return fmt.Sprintf("%.1f MB", float64(size)/1e6)
}

// waitingFor announces on w, or on stderr if w is nil, that Resolve waits for
// the sync tool to download online-only files under root.
func waitingFor(w io.Writer, root string) func(files int, size int64) {
	return func(files int, size int64) {
		what := "online-only folders"
		if files > 0 {
			noun := "files"
			if files == 1 {
				noun = "file"
			}
			what = fmt.Sprintf("%d online-only %s (%s)", files, noun, sizeText(size))
		}
		warnTo(w, "waiting for the sync tool to download %s in %s; if you are offline, press Ctrl-C; making the folder available offline avoids this wait",
			what, root)
	}
}

// warn prints a warning of the session.
func (h *helper) warn(format string, a ...any) { warnTo(h.stderr, format, a...) }

// newHelper prepares a session on the working repo work that warns on stderr;
// a named remote gets a checkout ID on first use.
func newHelper(work git.Repo, stderr io.Writer, remote, url string) (*helper, error) {
	path, err := folderPath("", url)
	if err != nil {
		return nil, err
	}
	f, err := folder.Resolve(path, waitingFor(stderr, path))
	if err != nil {
		return nil, err
	}
	h := &helper{work: work, stderr: &onceWriter{w: orStderr(stderr)}, root: path, f: f, remote: remote}
	inRepo := work.Getenv("GIT_DIR") != ""
	var config map[string]string
	var configErr, layoutErr error
	// At the same time, as each one waits for a new process.
	var wg sync.WaitGroup
	for _, query := range []func(){
		git.PrepareBare,
		func() { config, configErr = work.Config() },
		func() {
			if inRepo {
				h.gitDir, h.objects, h.workFormat, layoutErr = work.Layout()
			}
		},
	} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			query()
		}()
	}
	wg.Wait()
	if configErr != nil {
		return nil, configErr
	}
	if _, ok := config["syncfolder.automerge"]; ok {
		merge, err := work.Run("config", "--type=bool", "syncfolder.automerge")
		if err != nil {
			return nil, err
		}
		h.merge = merge == "true"
	}
	if layoutErr != nil {
		return nil, layoutErr
	}
	if !inRepo {
		return h, nil
	}
	if _, ok := config["remote."+remote+".url"]; !ok {
		return h, nil
	}
	if seed := strings.TrimSpace(config["remote."+remote+".syncfolderid"]); seed != "" {
		if folder.ValidID(seed) {
			h.self = CheckoutID(seed, h.gitDir)
			return h, nil
		}
		h.warn("remote.%s has an invalid syncfolderid %q; assigning a new one", remote, seed)
	}
	if _, err := work.Run("config", "remote."+remote+".prune", "true"); err != nil {
		return nil, err
	}
	return h, h.newID()
}

// folderPath expands a leading ~ and makes a syncfolder:: URL's path absolute,
// resolving a relative one against base, or the cwd if base is "". It refuses
// Windows paths without a drive, or relative to a drive's current directory.
func folderPath(base, url string) (string, error) {
	if rest, ok := strings.CutPrefix(url, "~"); ok && (rest == "" || os.IsPathSeparator(rest[0])) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		url = home + rest
	}
	if !filepath.IsAbs(url) {
		if filepath.VolumeName(url) != "" || url != "" && os.IsPathSeparator(url[0]) {
			return "", fmt.Errorf("%s is not a full path; start it with ~/ or a drive, such as C:/", url)
		}
		url = filepath.Join(base, url)
	}
	return filepath.Abs(url)
}

// newID gives the checkout a new random seed and the ID derived from it.
func (h *helper) newID() error {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	seed := hex.EncodeToString(b)
	if _, err := h.work.Run("config", "remote."+h.remote+".syncfolderid", seed); err != nil {
		return err
	}
	h.self = CheckoutID(seed, h.gitDir)
	return nil
}

// refresh locks and refreshes the cache, which is temporary without a checkout
// ID. A copied checkout takes a new ID and stops.
func (h *helper) refresh() (err error) {
	if h.c == nil {
		dir := filepath.Join(h.gitDir, "syncfolder", h.self)
		if h.self == "" {
			if h.temp, err = os.MkdirTemp("", "git-remote-syncfolder-"); err != nil {
				return err
			}
			dir = filepath.Join(h.temp, "cache")
		}
		if h.c, err = openCache(dir, h.f, h.self, h.format()); err != nil {
			return err
		}
		h.c.stderr = h.stderr
		// A copied checkout changes its ID under this lock.
		if h.self != "" {
			seed, err := h.work.Run("config", "remote."+h.remote+".syncfolderid")
			if err != nil || CheckoutID(seed, h.gitDir) != h.self {
				return errors.New("the checkout ID has changed; run the command again")
			}
		}
	}
	h.c.quiet, h.c.merge = h.quiet, h.merge
	st, err := h.c.refresh()
	if errors.Is(err, errCopied) {
		// Said first, as no later session knows once the ID has changed.
		h.warn("the last pushes of this checkout may be missing from the folder: push them again")
		if idErr := h.newID(); idErr != nil {
			return fmt.Errorf("%w; it needs a new checkout ID: %w", err, idErr)
		}
		return fmt.Errorf("%w; it has a new checkout ID now, so run the command again", err)
	}
	if err != nil {
		return err
	}
	h.st = st
	return nil
}

// refreshComplete refreshes the cache and fails while an object a fetch, or
// with forPush a push, needs has not synced yet, since Git could neither fetch
// it nor check a push against it. A push first repairs lost objects.
func (h *helper) refreshComplete(forPush bool) error {
	if err := h.refresh(); err != nil {
		return err
	}
	if forPush {
		if err := h.repair(); err != nil {
			return fmt.Errorf("restoring lost objects failed: %w", err)
		}
	}
	return h.st.incomplete(forPush)
}

// name returns the readable checkout name: hostname and the working tree's
// absolute path, or the git dir for a bare repository.
func (h *helper) name() string {
	dir := h.gitDir
	if top, err := h.work.Run("rev-parse", "--show-toplevel"); err == nil {
		dir = top
	}
	host, _ := os.Hostname()
	return checkoutName(host, dir)
}

// checkoutName joins the hostname and path; without a hostname it is just the path.
func checkoutName(host, dir string) string {
	if host == "" {
		return dir
	}
	return host + ":" + dir
}

// format returns the folder's object format, else the working repo's.
func (h *helper) format() string { return cmp.Or(h.f.Format(), h.workFormat) }

// close releases the cache and removes a temporary one.
func (h *helper) close() {
	if h.c != nil {
		h.c.lock.Close()
	}
	if h.temp != "" {
		os.RemoveAll(h.temp)
	}
}

// serve runs the remote-helper protocol on in and out.
func (h *helper) serve(in *bufio.Reader, out *bufio.Writer) error {
	for {
		line, err := in.ReadString('\n')
		line = strings.TrimSuffix(line, "\n")
		if line == "" {
			return nil
		}
		switch cmd, arg, _ := strings.Cut(line, " "); cmd {
		case "capabilities":
			fmt.Fprint(out, "connect\npush\noption\nobject-format\n\n")
		case "option":
			fmt.Fprintln(out, h.option(arg))
		case "connect":
			if arg == "git-upload-pack" {
				return h.uploadPack(out)
			}
			fmt.Fprintln(out, "fallback")
		case "list":
			err = h.list(arg, out)
		case "push":
			err = h.push(arg, in, out)
		default:
			err = fmt.Errorf("unknown command %q", line)
		}
		if err != nil {
			return err
		}
		if err := out.Flush(); err != nil {
			return err
		}
	}
}

// option handles "option <name> <value>"; pushes are always atomic.
func (h *helper) option(arg string) string {
	switch name, value, _ := strings.Cut(arg, " "); name {
	case "dry-run":
		h.dryRun = value == "true"
		return "ok"
	case "atomic":
		return "ok"
	case "object-format":
		return "ok"
	case "force-if-includes":
		// Git checks the local reflog itself; the helper only accepts the option.
		return "ok"
	case "verbosity":
		if n, err := strconv.Atoi(value); err == nil {
			h.quiet, h.verbose = n == 0, n > 1
			return "ok"
		}
	}
	return "unsupported"
}

// uploadPack refreshes the cache and serves it with git upload-pack. A root
// without a version folder reads as an empty remote, with a warning, so a missing
// folder can be cloned or added as a remote before its first push. The cache stays
// locked while upload-pack runs, so no refresh resets it under the transfer.
// Missing values of accepted entries that no push replaced, which a transfer
// may need, are warned with the hint first: Git ends the helper as soon as a
// transfer fails.
func (h *helper) uploadPack(out *bufio.Writer) error {
	if err := h.refreshComplete(false); err != nil {
		return err
	}
	if h.f == "" {
		h.warn("%s does not exist yet; the first push creates it", h.root)
	}
	if len(h.st.gone) > 0 {
		h.warn("objects of earlier pushes have not synced yet")
		h.warn("%s", lostHint)
	}
	fmt.Fprintln(out)
	if err := out.Flush(); err != nil {
		return err
	}
	// Nobody may hold a computed merge later, so a partial clone gets all its
	// objects now.
	g := h.c.withMerges()
	cmd := g.Command("-c", "uploadpack.hideRefs=refs/syncfolder", "-c", fmt.Sprintf("uploadpack.allowFilter=%t", !h.c.hasMerges()),
		"-c", "uploadpack.allowAnySHA1InWant=true", "upload-pack", h.c.dir)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// list answers "list" or "list for-push" from a refreshed cache, which stays
// locked until the push ends. HEAD is not advertised for push: only the helper
// sets it, on the first push.
func (h *helper) list(arg string, out io.Writer) error {
	if err := h.refreshComplete(arg == "for-push"); err != nil {
		return err
	}
	if format := h.format(); format != "" {
		fmt.Fprintf(out, ":object-format %s\n", format)
	}
	forPush := arg == "for-push"
	values := h.st.view.Values()
	if forPush {
		values = h.st.view.PushTargets()
	}
	names := slices.Collect(maps.Keys(values))
	slices.SortFunc(names, func(x, y eventlog.RefName) int { return strings.Compare(x.String(), y.String()) })
	var shown []eventlog.RefName
	var oids []string
	for _, ref := range names {
		v := values[ref]
		if eventlog.IsReservedRef(ref.String()) || forPush && ref.IsHEAD() {
			continue
		}
		shown = append(shown, ref)
		if v.IsObject() {
			oids = append(oids, v.String())
		}
	}
	// Git checks the push client-side against these values, so it must have them.
	if forPush {
		if err := h.importObjects(oids); err != nil {
			return fmt.Errorf("importing objects for push: %w", err)
		}
	}
	for _, ref := range shown {
		v := values[ref]
		if v.IsObject() {
			fmt.Fprintln(out, v.String(), ref.String())
		} else {
			fmt.Fprintf(out, "@%s %s\n", v.String(), ref.String())
		}
	}
	fmt.Fprintln(out)
	return nil
}
