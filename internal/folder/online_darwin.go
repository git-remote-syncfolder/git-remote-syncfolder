package folder

import (
	"io/fs"
	"syscall"
)

// sfDataless is macOS's SF_DATALESS flag (sys/stat.h), which File Provider
// sync tools such as Dropbox and iCloud Drive set on online-only files.
const sfDataless = 0x40000000

// isDataless reports whether info has SF_DATALESS; checking does not download.
func isDataless(_ string, info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Flags&sfDataless != 0
}
