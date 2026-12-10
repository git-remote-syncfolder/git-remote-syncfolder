// Package object is Git's object IDs.
package object

import "fmt"

// ID is a validated, full lowercase object ID. Its zero value is invalid.
type ID struct{ id string }

// Parse validates an object ID of format, or of either known format when
// format is empty.
func Parse(id, format string) (ID, error) {
	n := len(id)
	if n != 40 && n != 64 || format == "sha1" && n != 40 || format == "sha256" && n != 64 {
		return ID{}, fmt.Errorf("invalid object ID %q", id)
	}
	for i := 0; i < n; i++ {
		if c := id[i]; !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return ID{}, fmt.Errorf("invalid object ID %q", id)
		}
	}
	return ID{id}, nil
}

// String returns the object ID.
func (o ID) String() string { return o.id }
