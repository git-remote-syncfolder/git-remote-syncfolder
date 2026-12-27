package folder

import (
	"io/fs"
	"syscall"
)

// recallOnDataAccess is FILE_ATTRIBUTE_RECALL_ON_DATA_ACCESS, which sync tools
// such as OneDrive set on online-only files.
const recallOnDataAccess = 0x400000

// isDataless reports whether info is a file with that attribute; checking does
// not download. A directory may keep it after its download.
func isDataless(_ string, info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return ok && !info.IsDir() && st.FileAttributes&recallOnDataAccess != 0
}
