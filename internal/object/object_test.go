package object

import (
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	t.Parallel()
	a40, a64 := strings.Repeat("a", 40), strings.Repeat("a", 64)
	for _, tc := range []struct{ v, format string }{
		{a40, "sha1"}, {a64, "sha256"}, {a40, ""}, {a64, ""},
	} {
		if id, err := Parse(tc.v, tc.format); err != nil || id.String() != tc.v {
			t.Errorf("Parse(%q, %q) = %v, %v", tc.v, tc.format, id, err)
		}
	}
	for _, tc := range []struct{ v, format string }{
		{"deadbeef", "sha1"}, {a64, "sha1"}, {a40, "sha256"}, {strings.Repeat("A", 40), "sha1"}, {"", ""},
	} {
		if _, err := Parse(tc.v, tc.format); err == nil {
			t.Errorf("Parse(%q, %q) succeeded", tc.v, tc.format)
		}
	}
}
