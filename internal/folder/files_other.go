//go:build !windows

package folder

import "os"

// rename and remove differ on Windows, where open files block them.
var rename, remove = os.Rename, os.Remove
