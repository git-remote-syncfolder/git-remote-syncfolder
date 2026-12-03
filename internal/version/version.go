// Package version formats the version Go stamps into the binary.
package version

import "regexp"

// pseudoVersion matches the commit time and hash Go stamps into a binary built from a commit.
var pseudoVersion = regexp.MustCompile(`(\d{4})(\d{2})(\d{2})\d{6}-([0-9a-f]{8})[0-9a-f]{4}(\+dirty)?$`)

// Format turns Go's module version into yyyy-MM-dd_hash, or yyyy-MM-dd_dirty for uncommitted changes.
func Format(v string) string {
	m := pseudoVersion.FindStringSubmatch(v)
	if m == nil {
		return "1970-01-01_dirty"
	}
	hash := m[4]
	if m[5] != "" {
		hash = "dirty"
	}
	return m[1] + "-" + m[2] + "-" + m[3] + "_" + hash
}
