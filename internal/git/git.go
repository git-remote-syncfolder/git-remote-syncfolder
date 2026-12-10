// Package git runs the installed Git on the working repo, or on a bare repo
// in a clean environment.
package git

import (
	"bytes"
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/eventlog"
)

// Repo runs Git on one repo; dir, when set, is passed as --git-dir, and a nil
// env inherits the helper's environment, which Git set up for the working repo.
type Repo struct {
	dir string
	env []string
}

// Working runs Git on the working repo.
var Working Repo

// Bare returns a Repo for the bare repo at dir in a clean environment: no user
// or system config, and bare repos only via --git-dir, as Git 3.0 defaults to.
func Bare(dir string) Repo {
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(localEnvVars(), name)
	})
	return Repo{dir, append(env, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_NO_REPLACE_OBJECTS=1", "GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=safe.bareRepository", "GIT_CONFIG_VALUE_0=explicit",
		"GIT_CONFIG_KEY_1=core.hooksPath", "GIT_CONFIG_VALUE_1=/dev/null")}
}

// localEnvVars lists the variables that tie Git to a repo, as Git itself reports them.
var localEnvVars = sync.OnceValue(func() []string {
	out, err := exec.Command("git", "rev-parse", "--local-env-vars").Output()
	if err != nil {
		fmt.Fprintln(os.Stderr, "git-remote-syncfolder: git not found:", err)
		os.Exit(1)
	}
	return strings.Fields(string(out))
})

// Command returns a git command on r.
func (r Repo) Command(args ...string) *exec.Cmd {
	cmd := exec.Command("git", args...)
	if r.dir != "" {
		cmd.Args = slices.Insert(cmd.Args, 1, "--git-dir="+r.dir)
	}
	cmd.Env = r.env
	return cmd
}

// Run runs a git command and returns its trimmed output.
func (r Repo) Run(args ...string) (string, error) { return r.Pipe("", args...) }

// Pipe runs a git command with stdin and returns its trimmed output.
func (r Repo) Pipe(stdin string, args ...string) (string, error) {
	cmd := r.Command(args...)
	cmd.Stdin = strings.NewReader(stdin)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %s", args[0], cmp.Or(strings.TrimSpace(stderr.String()), err.Error()))
	}
	return strings.TrimSpace(out.String()), nil
}

// With returns r with extra environment variables; a repo without an explicit
// env inherits the process environment, so start from it.
func (r Repo) With(extra ...string) Repo {
	env := r.env
	if env == nil {
		env = os.Environ()
	}
	return Repo{r.dir, append(slices.Clip(env), extra...)}
}

// AtLeast reports whether the installed Git is at least major.minor.
func AtLeast(major, minor int) bool {
	_, gotMajor, gotMinor, err := Version()
	return err == nil && (gotMajor > major || gotMajor == major && gotMinor >= minor)
}

// Version returns the installed Git's version and its major and minor parts.
func Version() (version string, major, minor int, err error) {
	v := gitVersion()
	return v.version, v.major, v.minor, v.err
}

type versionInfo struct {
	version string
	major   int
	minor   int
	err     error
}

var gitVersion = sync.OnceValue(func() versionInfo {
	out, err := exec.Command("git", "version").Output()
	if err != nil {
		return versionInfo{err: err}
	}
	version, major, minor, err := parseVersion(string(out))
	return versionInfo{version, major, minor, err}
})

// parseVersion parses "git version 2.39.5 (Apple Git-154)" or
// "2.32.0.windows.1" and returns the version and its major and minor parts.
func parseVersion(out string) (version string, major, minor int, err error) {
	fields := strings.Fields(out)
	if len(fields) < 3 || fields[0] != "git" || fields[1] != "version" {
		return "", 0, 0, fmt.Errorf("malformed git version %q", strings.TrimSpace(out))
	}
	version = fields[2]
	parts := strings.SplitN(version, ".", 3)
	if len(parts) < 2 {
		return "", 0, 0, fmt.Errorf("malformed git version %q", version)
	}
	if major, err = strconv.Atoi(parts[0]); err != nil {
		return "", 0, 0, fmt.Errorf("malformed git version %q", version)
	}
	digits := 0
	for digits < len(parts[1]) && parts[1][digits] >= '0' && parts[1][digits] <= '9' {
		digits++
	}
	if digits == 0 {
		return "", 0, 0, fmt.Errorf("malformed git version %q", version)
	}
	if minor, err = strconv.Atoi(parts[1][:digits]); err != nil {
		return "", 0, 0, fmt.Errorf("malformed git version %q", version)
	}
	return version, major, minor, nil
}

// Ancestry answers ancestry queries in a repo, memoized.
type Ancestry struct {
	r       Repo
	memo    map[[2]eventlog.OID]bool
	commits map[eventlog.OID]bool
}

func NewAncestry(r Repo) Ancestry {
	return Ancestry{r, map[[2]eventlog.OID]bool{}, map[eventlog.OID]bool{}}
}

// IsAncestor reports whether commit a is an ancestor of or equal to commit b, peeling tags.
func (o Ancestry) IsAncestor(a, b eventlog.OID) bool {
	k := [2]eventlog.OID{a, b}
	r, ok := o.memo[k]
	if !ok {
		_, err := o.r.Run("merge-base", "--is-ancestor", a.String(), b.String())
		r = err == nil
		o.memo[k] = r
	}
	return r
}

// Commits reports which ids are raw commits, querying the unseen ones in one
// cat-file call.
func (o Ancestry) Commits(ids []eventlog.OID) (map[eventlog.OID]bool, error) {
	res := make(map[eventlog.OID]bool, len(ids))
	var miss []eventlog.OID
	for _, id := range ids {
		if ok, seen := o.commits[id]; seen {
			res[id] = ok
		} else {
			miss = append(miss, id)
		}
	}
	if len(miss) == 0 {
		return res, nil
	}
	var in strings.Builder
	for _, id := range miss {
		in.WriteString(id.String() + "\n")
	}
	out, err := o.r.Pipe(in.String(), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		id, err := eventlog.ParseOID(f[0], "")
		if err != nil {
			continue
		}
		o.commits[id] = f[1] == "commit"
	}
	for _, id := range miss {
		if _, seen := o.commits[id]; !seen {
			o.commits[id] = false
		}
		res[id] = o.commits[id]
	}
	return res, nil
}

// Independent returns the values not reachable from another value, peeling
// tags; values that are not commits are independent, as IsAncestor reports.
func (o Ancestry) Independent(values []eventlog.OID) []eventlog.OID {
	unique := make([]eventlog.OID, 0, len(values))
	seen := map[eventlog.OID]bool{}
	for _, v := range values {
		if !seen[v] {
			seen[v] = true
			unique = append(unique, v)
		}
	}
	if len(unique) == 0 {
		return nil
	}
	if len(unique) == 1 {
		return unique
	}
	var in strings.Builder
	for _, v := range unique {
		in.WriteString(v.String() + "^{}\n")
	}
	out, err := o.r.Pipe(in.String(), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return unique
	}
	lines := strings.Split(out, "\n")
	commits := map[eventlog.OID]string{}
	seenCommit := map[string]bool{}
	var commitIDs []string
	for i, v := range unique {
		if i >= len(lines) {
			return unique
		}
		f := strings.Fields(lines[i])
		if len(f) != 2 || f[1] != "commit" {
			continue
		}
		commits[v] = f[0]
		if !seenCommit[f[0]] {
			seenCommit[f[0]] = true
			commitIDs = append(commitIDs, f[0])
		}
	}
	maximal := map[string]bool{}
	if len(commitIDs) > 0 {
		out, err := o.r.Run(append([]string{"merge-base", "--independent"}, commitIDs...)...)
		if err != nil {
			return unique
		}
		for _, id := range strings.Fields(out) {
			maximal[id] = true
		}
	}
	var res []eventlog.OID
	for _, v := range unique {
		if id, ok := commits[v]; !ok || maximal[id] {
			res = append(res, v)
		}
	}
	return res
}
