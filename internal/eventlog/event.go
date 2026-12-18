// Package eventlog is the format of the per-checkout event logs and the
// combined view of all logs.
package eventlog

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/object"
)

// RefName is a validated ref name: HEAD or a printable refs/... name outside
// the reserved namespaces. Its zero value is invalid.
type RefName struct{ name string }

// Head is the HEAD ref.
var Head = RefName{name: "HEAD"}

// ParseRef validates a ref name.
func ParseRef(ref string) (RefName, error) {
	if ref == "HEAD" {
		return RefName{ref}, nil
	}
	if err := checkRef(ref); err != nil {
		return RefName{}, err
	}
	return RefName{ref}, nil
}

// String returns the ref name.
func (r RefName) String() string { return r.name }

// IsHEAD reports whether r is HEAD.
func (r RefName) IsHEAD() bool { return r.name == "HEAD" }

// IsBranch reports whether r is under refs/heads/.
func (r RefName) IsBranch() bool { return strings.HasPrefix(r.name, "refs/heads/") }

// UnderRefs reports whether r is under refs/.
func (r RefName) UnderRefs() bool { return strings.HasPrefix(r.name, "refs/") }

// conflictPart is the path part that marks conflict branches.
const conflictPart = "sync-conflict"

// ShortID is how names and messages show a checkout ID: its first eight characters.
func ShortID(checkout string) string {
	if len(checkout) > 8 {
		return checkout[:8]
	}
	return checkout
}

// Conflict returns the conflict branch name of r for a checkout:
// sync-conflict/{short ID}/ inserted after the namespace, or after refs/
// without one, e.g. refs/heads/sync-conflict/{short ID}/main.
func (r RefName) Conflict(checkout string) (RefName, error) {
	parts := strings.Split(r.name, "/")
	parts = slices.Insert(parts, min(2, len(parts)-1), conflictPart, ShortID(checkout))
	return ParseRef(strings.Join(parts, "/"))
}

// IsConflict reports whether a part of r is sync-conflict, in any case; such
// names are reserved for conflict branches.
func (r RefName) IsConflict() bool {
	return slices.ContainsFunc(strings.Split(r.name, "/"), func(p string) bool { return strings.EqualFold(p, conflictPart) })
}

// IsReservedRef reports whether ref is in the helper's case-insensitive
// refs/syncfolder namespace.
func IsReservedRef(ref string) bool {
	ref = strings.ToLower(ref)
	return ref == "refs/syncfolder" || strings.HasPrefix(ref, "refs/syncfolder/")
}

// checkRef applies Git's check-ref-format rules; only printable UTF-8 is
// allowed so ref names cannot carry terminal control sequences.
func checkRef(ref string) error {
	switch {
	case !utf8.ValidString(ref):
		return fmt.Errorf("ref %q is not valid UTF-8", ref)
	case ref == "":
		return fmt.Errorf("invalid ref %q", ref)
	case ref[0] == '/' || ref[len(ref)-1] == '/':
		return fmt.Errorf("invalid ref %q", ref)
	case strings.HasSuffix(ref, "."), strings.Contains(ref, "//"),
		strings.Contains(ref, ".."), strings.Contains(ref, "@{"),
		strings.ContainsAny(ref, " ~^:?*[\\"):
		return fmt.Errorf("invalid ref %q", ref)
	case !strings.HasPrefix(ref, "refs/"), IsReservedRef(ref):
		return fmt.Errorf("reserved or invalid ref %q", ref)
	}
	for _, r := range ref {
		if !unicode.IsPrint(r) {
			return fmt.Errorf("invalid ref %q", ref)
		}
	}
	for _, part := range strings.Split(ref, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return fmt.Errorf("invalid ref %q", ref)
		}
	}
	return nil
}

type valueKind uint8

const (
	valueInvalid valueKind = iota
	valueDelete
	valueObject
	valueSymref
)

// Value is a change's value: a delete, an object, or a branch symref target.
// Its zero value is invalid.
type Value struct {
	kind valueKind
	oid  object.ID
	ref  RefName
}

// DeleteValue returns the delete value.
func DeleteValue() Value { return Value{kind: valueDelete} }

// ParseValue validates a delete, object ID, or refs/heads/ symref target.
func ParseValue(v, format string) (Value, error) {
	switch {
	case v == "-":
		return DeleteValue(), nil
	case strings.HasPrefix(v, "refs/"):
		ref, err := ParseRef(v)
		if err != nil || !ref.IsBranch() {
			return Value{}, fmt.Errorf("invalid symref target %q", v)
		}
		return Value{kind: valueSymref, ref: ref}, nil
	default:
		oid, err := object.Parse(v, format)
		if err != nil {
			return Value{}, err
		}
		return Value{kind: valueObject, oid: oid}, nil
	}
}

// String returns the object ID, the symref target, or "-" for a delete.
func (v Value) String() string {
	switch v.kind {
	case valueDelete:
		return "-"
	case valueObject:
		return v.oid.String()
	case valueSymref:
		return v.ref.name
	}
	return ""
}

// IsDelete reports whether v deletes the ref.
func (v Value) IsDelete() bool { return v.kind == valueDelete }

// IsObject reports whether v names an object.
func (v Value) IsObject() bool { return v.kind == valueObject }

// OID returns the object ID of an object value.
func (v Value) OID() (object.ID, bool) { return v.oid, v.kind == valueObject }

// Ref returns the target of a symref value.
func (v Value) Ref() (RefName, bool) { return v.ref, v.kind == valueSymref }

// Change is one line of an event: a ref's new value, whether it is a rewrite,
// and the events whose entry for this ref it replaces.
type Change struct {
	Ref      RefName
	Value    Value
	Rewrite  bool
	Replaces []string
}

// Event is one push: an event commit in a checkout's log. Name is the
// checkout's readable name, empty for events of older helper versions.
type Event struct {
	ID, Checkout, Name string
	Date               int64
	Changes            []Change
}

// Format renders an event commit message, one line per ref.
func Format(cs []Change) string {
	var b strings.Builder
	sorted := slices.SortedFunc(slices.Values(cs), func(x, y Change) int { return strings.Compare(x.Ref.name, y.Ref.name) })
	for _, c := range sorted {
		b.WriteString(c.Ref.name)
		if c.Value.IsDelete() {
			b.WriteString(" deleted")
		} else {
			b.WriteString(" updated to " + c.Value.String())
		}
		if c.Rewrite {
			b.WriteString(", force")
		}
		if ids := slices.Compact(slices.Sorted(slices.Values(c.Replaces))); len(ids) > 0 {
			b.WriteString(", replaces " + strings.Join(ids, " "))
		}
		b.WriteString("\n")
	}
	return b.String()
}

// Parse parses an event commit message for the given object format. A ref
// appears at most once, so an event's entries are totally ordered by ref.
func Parse(msg, format string) ([]Change, error) {
	var cs []Change
	seen := map[RefName]bool{}
	for line := range strings.Lines(msg) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		malformed := func() error { return fmt.Errorf("event line %q: malformed", line) }
		name, rest, _ := strings.Cut(line, " ")
		ref, err := ParseRef(name)
		if err != nil {
			return nil, fmt.Errorf("event line %q: %w", line, err)
		}
		if seen[ref] {
			return nil, fmt.Errorf("event line %q: %s appears twice", line, ref.name)
		}
		seen[ref] = true
		parts := strings.Split(rest, ", ")
		f := strings.Fields(parts[0])
		c := Change{Ref: ref}
		switch {
		case len(f) == 1 && f[0] == "deleted":
			c.Value = DeleteValue()
		case len(f) == 3 && f[0] == "updated" && f[1] == "to":
			if c.Value, err = ParseValue(f[2], format); err != nil {
				return nil, fmt.Errorf("event line %q: %w", line, err)
			}
			if c.Value.IsDelete() {
				return nil, malformed()
			}
		default:
			return nil, malformed()
		}
		i := 1
		if i < len(parts) && parts[i] == "force" {
			c.Rewrite = true
			i++
		}
		if i < len(parts) && strings.HasPrefix(parts[i], "replaces ") {
			if c.Replaces = strings.Fields(strings.TrimPrefix(parts[i], "replaces ")); len(c.Replaces) == 0 {
				return nil, malformed()
			}
			for _, id := range c.Replaces {
				if strings.ContainsRune(id, ',') {
					return nil, malformed()
				}
			}
			i++
		}
		if i != len(parts) {
			return nil, malformed()
		}
		cs = append(cs, c)
	}
	return cs, nil
}
