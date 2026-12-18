//go:build !darwin

package folder

import "io/fs"

// isDataless reports false: only macOS marks online-only files.
func isDataless(string, fs.FileInfo) bool { return false }
