// Package eventlog is the format of the per-checkout event logs and the
// combined view of all logs.
package eventlog

import (
	"fmt"
	"slices"
	"strings"
)

// Change is one line of an event: a ref's new value ("-" for a delete), whether
// it is a rewrite, and the events whose entry for this ref it replaces.
type Change struct {
	Ref, Value string
	Rewrite    bool
	Replaces   []string
}

// Event is one push: an event commit in a checkout's log. Name is the
// checkout's readable name, empty for events of older helper versions.
type Event struct {
	ID, Checkout, Name string
	Date               int64
	Changes            []Change
}

// IsObject reports whether a value names an object, not a delete or a symbolic ref target.
func IsObject(v string) bool { return v != "-" && !strings.HasPrefix(v, "refs/") }

// Format renders an event commit message, one line per ref.
func Format(cs []Change) string {
	var b strings.Builder
	for _, c := range slices.SortedFunc(slices.Values(cs), func(x, y Change) int { return strings.Compare(x.Ref, y.Ref) }) {
		b.WriteString(c.Ref + " " + c.Value)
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

// Parse parses an event commit message.
func Parse(msg string) ([]Change, error) {
	var cs []Change
	for line := range strings.Lines(msg) {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		c := Change{Ref: f[0]}
		if len(f) > 1 {
			c.Value, f = f[1], f[2:]
		}
		if len(f) > 0 && f[0] == "rewrite" {
			c.Rewrite, f = true, f[1:]
		}
		if c.Value == "" || len(f) == 0 || f[0] != "replaces" {
			return nil, fmt.Errorf("malformed event line %q", strings.TrimSpace(line))
		}
		c.Replaces = f[1:]
		cs = append(cs, c)
	}
	return cs, nil
}
