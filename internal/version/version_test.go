package version

import "testing"

func TestFormat(t *testing.T) {
	for in, want := range map[string]string{
		"v0.0.0-20261203121500-abcdef123456":       "2026-12-03_abcdef12",
		"v0.0.0-20261203121500-abcdef123456+dirty": "2026-12-03_dirty",
		"v0.0.1-0.20261203121500-abcdef123456":     "2026-12-03_abcdef12",
		"v1.2.3-pre.0.20261203121500-abcdef123456": "2026-12-03_abcdef12",
		"(devel)": "1970-01-01_dirty",
		"":        "1970-01-01_dirty",
	} {
		if got := Format(in); got != want {
			t.Errorf("Format(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDisplayStamp(t *testing.T) {
	Stamp = "2026-12-04_abcdef12"
	t.Cleanup(func() { Stamp = "" })
	if got := Display(); got != Stamp {
		t.Errorf("Display() = %q, want %q", got, Stamp)
	}
}
