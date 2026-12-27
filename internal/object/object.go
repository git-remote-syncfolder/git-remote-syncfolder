// Package object is Git's object IDs.
package object

import (
	"crypto/sha1"
	"crypto/sha256"
	"fmt"
	"strings"
)

// ID is a validated, full lowercase object ID. Its zero value is invalid.
type ID struct{ id string }

// Parse validates an object ID of format, or of either known format when
// format is empty.
func Parse(id, format string) (ID, error) {
	n := len(id)
	if own := Format(id); own == "" || format != "" && format != own {
		return ID{}, fmt.Errorf("invalid object ID %q", id)
	}
	for i := 0; i < n; i++ {
		if c := id[i]; !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return ID{}, fmt.Errorf("invalid object ID %q", id)
		}
	}
	return ID{id}, nil
}

// Format returns the object format whose IDs are as long as id, or "".
func Format(id string) string {
	switch len(id) {
	case 40:
		return "sha1"
	case 64:
		return "sha256"
	}
	return ""
}

// IsNull reports whether o is the all-zero ID, which names no object.
func (o ID) IsNull() bool { return strings.Trim(o.id, "0") == "" }

// String returns the object ID.
func (o ID) String() string { return o.id }

// EmptyTree returns the ID of the tree without entries in format, or "" for an
// unknown one.
func EmptyTree(format string) string {
	content := []byte("tree 0\x00")
	switch format {
	case "sha1":
		return fmt.Sprintf("%x", sha1.Sum(content))
	case "sha256":
		return fmt.Sprintf("%x", sha256.Sum256(content))
	}
	return ""
}
