package e2e_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// gitCalls runs git in dir and returns the Git commands the helper started for
// it, without those that Git started itself.
func (w *world) gitCalls(dir string, args ...string) []string {
	w.t.Helper()
	traces := w.t.TempDir()
	traced := *w
	traced.env = append(w.env[:len(w.env):len(w.env)], "GIT_TRACE2_EVENT="+traces)
	traced.git(dir, args...)
	files, err := os.ReadDir(traces)
	if err != nil {
		w.t.Fatal(err)
	}
	var calls []string
	for _, file := range files {
		data, err := os.ReadFile(filepath.Join(traces, file.Name()))
		if err != nil {
			w.t.Fatal(err)
		}
		for line := range bytes.Lines(data) {
			var ev struct {
				Event, SID string
				Argv       []string
			}
			if err := json.Unmarshal(line, &ev); err != nil {
				w.t.Fatal(err)
			}
			// The parents are git and its git remote-syncfolder.
			if ev.Event == "start" && strings.Count(ev.SID, "/") == 2 {
				calls = append(calls, strings.Join(ev.Argv[1:], " "))
			}
		}
	}
	return calls
}

// TestGitCalls limits how many Git commands a fetch and a push start, as each
// one takes long on Windows. With eight packs, a push would also merge them.
func TestGitCalls(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.machine("a")
	a.init(w, sha1)
	w.pushCommit(a, "x")
	var peers []*machine
	for _, name := range []string{"b", "c"} {
		m := w.machine(name)
		m.folder = a.folder
		m.clone(w)
		w.git(m.work, "checkout", "-q", "-b", name)
		peers = append(peers, m)
	}
	push := func(msg string, ms ...*machine) {
		for _, m := range ms {
			w.commit(m, msg)
			w.git(m.work, "push", "-q", "origin", m.name)
		}
	}
	push("y", peers...)
	w.git(a.work, "fetch", "-q", "origin")

	check := func(what string, limit int, args ...string) {
		t.Helper()
		calls := w.gitCalls(a.work, args...)
		t.Logf("%s: %d Git calls", what, len(calls))
		if len(calls) == 0 || len(calls) > limit {
			t.Errorf("%s: %d Git calls, want at most %d:\n%s", what, len(calls), limit, strings.Join(calls, "\n"))
		}
	}
	check("fetch without changes", 10, "fetch", "origin")
	push("z", peers[0])
	check("fetch of one changed log", 16, "fetch", "origin")
	push("zz", peers...)
	check("fetch of two changed logs", 18, "fetch", "origin")
	w.commit(a, "x2")
	check("push of one branch", 31, "push", "origin", "main")
	for _, name := range []string{"n1", "n2", "n3"} {
		w.git(a.work, "branch", name)
	}
	check("push of three new branches", 30, "push", "origin", "n1", "n2", "n3")
}
