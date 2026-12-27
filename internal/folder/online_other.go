//go:build !darwin && !windows

package folder

import "io/fs"

// isDataless reports false: only macOS and Windows mark online-only files.
func isDataless(string, fs.FileInfo) bool { return false }
