package helper

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
)

// repair puts objects of accepted push records that the store lost back from
// the working repo, as one new pack. The cache accepts a record only once its
// objects are present, so a missing one was deleted, not delayed; a store
// that has not synced at all is left alone.
func (h *helper) repair() error {
	if h.self == "" || h.gitDir == "" || h.st.split {
		return nil
	}
	if _, err := os.Stat(h.f.Path("objects", "pack")); err != nil {
		return nil
	}
	format, err := h.f.Format()
	if err != nil || format == "" {
		return err
	}
	if working, err := h.work.Run("rev-parse", "--show-object-format"); err != nil || working != format {
		return err
	}
	values := kept(h.st.events)
	if lost, err := h.lost(values); err != nil || !lost {
		return err
	}

	objects, err := h.work.Run("rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return err
	}
	// The working repo's objects bridge the gaps; the pack gets only what the
	// store lacks. Objects neither has are skipped (Git 2.43 or newer).
	g := h.c.With("GIT_ALTERNATE_OBJECT_DIRECTORIES="+objects, "GIT_NO_LAZY_FETCH=1")
	have, err := present(g, values)
	if err != nil {
		return err
	}
	out, err := g.Pipe(asLines(have), "rev-list", "--objects", "--no-object-names", "--missing=print", "--stdin")
	if err != nil {
		return err
	}
	reachable := slices.DeleteFunc(strings.Fields(out), func(id string) bool { return strings.HasPrefix(id, "?") })
	missing, err := absent(h.c.Repo, reachable)
	if err != nil || len(missing) == 0 {
		return err
	}
	if err := h.f.InitCheckout(h.self, format); err != nil {
		return err
	}
	if err := h.f.WriteObjects(g, filepath.Join(h.f.Path(h.self+".git"), "syncfolder"), asLines(missing)); err != nil {
		return err
	}
	h.warn("restored %d lost object(s) to the folder", len(missing))
	return h.refresh()
}

// lost reports whether the store lacks one of values or a commit below one.
func (h *helper) lost(values []string) (bool, error) {
	gone, err := absent(h.c.Repo, values)
	if err != nil || len(gone) > 0 {
		return len(gone) > 0, err
	}
	_, err = h.c.Pipe(asLines(values), "rev-list", "--quiet", "--stdin")
	return err != nil, nil
}

// present returns the IDs among ids that g has; excluding only these keeps a
// value lost for good from failing every walk that excludes it.
func present(g git.Repo, ids []string) ([]string, error) {
	gone, err := absent(g, ids)
	return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return slices.Contains(gone, id) }), err
}

// absent returns the IDs among ids that g lacks.
func absent(g git.Repo, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	out, err := g.Pipe(asLines(ids), "cat-file", "--batch-check=%(objectname)")
	if err != nil {
		return nil, err
	}
	var gone []string
	for line := range strings.Lines(out) {
		if id, ok := strings.CutSuffix(strings.TrimSpace(line), " missing"); ok {
			gone = append(gone, id)
		}
	}
	return gone, nil
}

// asLines joins ids as input lines for Git.
func asLines(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	return strings.Join(ids, "\n") + "\n"
}
