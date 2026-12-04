// Package eventlog is the format of the per-checkout event logs and the
// combined view of all logs.
package eventlog

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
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

// Conflict returns the conflict name of r for a checkout.
func (r RefName) Conflict(checkout string) (RefName, error) {
	return ParseRef(r.name + "-" + checkout)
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

// OID is a validated, full lowercase object ID. Its zero value is invalid.
type OID struct{ id string }

// ParseOID validates an object ID of format, or of either known format when
// format is empty.
func ParseOID(id, format string) (OID, error) {
	n := len(id)
	if n != 40 && n != 64 || format == "sha1" && n != 40 || format == "sha256" && n != 64 {
		return OID{}, fmt.Errorf("invalid object ID %q", id)
	}
	for i := 0; i < n; i++ {
		if c := id[i]; !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return OID{}, fmt.Errorf("invalid object ID %q", id)
		}
	}
	return OID{id}, nil
}

// String returns the object ID.
func (o OID) String() string { return o.id }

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
	oid  OID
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
		oid, err := ParseOID(v, format)
		if err != nil {
			return Value{}, err
		}
		return Value{kind: valueObject, oid: oid}, nil
	}
}

// String renders the value as an event line does.
func (v Value) String() string {
	switch v.kind {
	case valueDelete:
		return "-"
	case valueObject:
		return v.oid.id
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
func (v Value) OID() (OID, bool) { return v.oid, v.kind == valueObject }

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
		b.WriteString(c.Ref.name + " " + c.Value.String())
		if c.Rewrite {
			b.WriteString(" rewrite")
		}
		b.WriteString(" replaces")
		for _, id := range slices.Compact(slices.Sorted(slices.Values(c.Replaces))) {
			b.WriteString(" " + id)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// Parse parses an event commit message for the given object format.
func Parse(msg, format string) ([]Change, error) {
	var cs []Change
	for line := range strings.Lines(msg) {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		ref, err := ParseRef(f[0])
		if err != nil {
			return nil, fmt.Errorf("event line %q: %w", strings.TrimSpace(line), err)
		}
		if len(f) < 2 {
			return nil, fmt.Errorf("malformed event line %q", strings.TrimSpace(line))
		}
		value, err := ParseValue(f[1], format)
		if err != nil {
			return nil, fmt.Errorf("event line %q: %w", strings.TrimSpace(line), err)
		}
		f = f[2:]
		c := Change{Ref: ref, Value: value}
		if len(f) > 0 && f[0] == "rewrite" {
			c.Rewrite, f = true, f[1:]
		}
		if len(f) == 0 || f[0] != "replaces" {
			return nil, fmt.Errorf("malformed event line %q", strings.TrimSpace(line))
		}
		c.Replaces = f[1:]
		cs = append(cs, c)
	}
	return cs, nil
}
