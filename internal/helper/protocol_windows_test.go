package helper

import (
	"os"
	"path/filepath"
	"testing"
)

// TestFolderPathOnWindows: both slashes work, and a path that depends on the
// current drive or its directory, as Git Bash's /c/Users, is refused.
func TestFolderPathOnWindows(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	for url, want := range map[string]string{
		`~\sync\x`:         filepath.Join(home, "sync", "x"),
		`~/sync/x`:         filepath.Join(home, "sync", "x"),
		`C:/sync/x`:        `C:\sync\x`,
		`C:\sync\x`:        `C:\sync\x`,
		`\\server\share\x`: `\\server\share\x`,
		`//server/share/x`: `\\server\share\x`,
		`..\x`:             `D:\x`,
		`/c/Users/me/sync`: "",
		`\Users\me\sync`:   "",
		`C:sync`:           "",
	} {
		got, err := folderPath(`D:\work`, url)
		if got != want || (err != nil) != (want == "") {
			t.Errorf("folderPath(%q) = %q, %v; want %q", url, got, err, want)
		}
	}
}
