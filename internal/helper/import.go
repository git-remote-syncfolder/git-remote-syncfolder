package helper

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/git"
)

// importObjects copies the objects reachable from oids that the working repo
// lacks into its object store, so Git's own push checks can use them.
func (h *helper) importObjects(oids []string) error {
	if len(oids) == 0 || h.gitDir == "" {
		return nil
	}
	// A push across object formats is rejected by apply; importing would corrupt.
	working, err := git.Working.Run("rev-parse", "--show-object-format")
	if err != nil {
		return err
	}
	if f := h.format(); f != "" && f != working {
		return nil
	}
	dirs, err := h.importAlternates()
	if err != nil {
		return err
	}
	base := git.Working.With("GIT_ALTERNATE_OBJECT_DIRECTORIES="+strings.Join(dirs, string(os.PathListSeparator)),
		"GIT_NO_LAZY_FETCH=1")

	args := append([]string{"rev-list", "--objects", "--no-object-names"}, oids...)
	args = append(args, "--not", "--all")
	var revs, stderr bytes.Buffer
	cmd := base.Command(args...)
	cmd.Stdout, cmd.Stderr = &revs, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git %s: %s", args[0], cmp.Or(strings.TrimSpace(stderr.String()), err.Error()))
	}
	if revs.Len() == 0 {
		return nil
	}

	// Stream the pack into index-pack instead of buffering it whole.
	pr, pw := io.Pipe()
	var packErr bytes.Buffer
	pack := base.Command("pack-objects", "--stdout")
	pack.Stdin, pack.Stdout, pack.Stderr = &revs, pw, &packErr
	done := make(chan error, 1)
	go func() {
		err := pack.Run()
		pw.CloseWithError(err)
		done <- err
	}()
	var out, idxErr bytes.Buffer
	idx := base.Command("index-pack", "--stdin")
	idx.Stdin, idx.Stdout, idx.Stderr = pr, &out, &idxErr
	idxRunErr := idx.Run()
	pr.CloseWithError(idxRunErr)
	packRunErr := <-done

	idxMsg := strings.TrimSpace(idxErr.String())
	packMsg := strings.TrimSpace(packErr.String())
	switch {
	case idxRunErr != nil && idxMsg != "" && !strings.Contains(idxMsg, "early EOF"):
		return fmt.Errorf("git index-pack: %s", idxMsg)
	case packRunErr != nil && packMsg != "":
		return fmt.Errorf("git pack-objects: %s", packMsg)
	case idxRunErr != nil:
		return fmt.Errorf("git index-pack: %s", cmp.Or(idxMsg, idxRunErr.Error()))
	case packRunErr != nil:
		return fmt.Errorf("git pack-objects: %s", cmp.Or(packMsg, packRunErr.Error()))
	}
	return nil
}

// importAlternates lists the object dirs importObjects must see: inherited
// alternates, the cache, and the folder's store when it exists.
func (h *helper) importAlternates() ([]string, error) {
	var dirs []string
	if inherited := os.Getenv("GIT_ALTERNATE_OBJECT_DIRECTORIES"); inherited != "" {
		for _, dir := range filepath.SplitList(inherited) {
			if dir != "" {
				dirs = append(dirs, dir)
			}
		}
	}
	dirs = append(dirs, filepath.Join(h.c.dir, "objects"))
	folderObjects := h.f.Path("objects")
	switch _, err := os.Stat(folderObjects); {
	case err == nil:
		dirs = append(dirs, folderObjects)
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	return dirs, nil
}
