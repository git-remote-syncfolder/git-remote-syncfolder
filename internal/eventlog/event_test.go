package eventlog

import (
	"strings"
	"testing"
)

var (
	o1 = strings.Repeat("1", 40)
	o2 = strings.Repeat("2", 40)
	o3 = strings.Repeat("3", 40)
)

func mustRef(t *testing.T, ref string) RefName {
	t.Helper()
	r, err := ParseRef(ref)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func mustValue(t *testing.T, v, format string) Value {
	t.Helper()
	value, err := ParseValue(v, format)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func TestChangesRoundTrip(t *testing.T) {
	msg := "HEAD updated to refs/heads/main\n" +
		"refs/heads/a, updated to " + o3 + ", force\n" +
		"refs/heads/b, deleted, replaces e5\n" +
		"refs/heads/dev updated to " + o2 + ", force, replaces e3\n" +
		"refs/heads/main updated to " + o1 + ", replaces e1 e2\n" +
		"refs/heads/old deleted, replaces e4\n" +
		"refs/tags/v1 updated to " + o3 + "\n"
	cs, err := Parse(msg, "sha1")
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 7 || cs[1].Ref.String() != "refs/heads/a," || !cs[1].Rewrite ||
		cs[2].Ref.String() != "refs/heads/b," || !cs[2].Value.IsDelete() ||
		!cs[3].Rewrite || cs[4].Value.String() != o1 || len(cs[4].Replaces) != 2 || len(cs[6].Replaces) != 0 {
		t.Fatalf("parsed %+v", cs)
	}
	if got := Format(cs); got != msg {
		t.Fatalf("formatted %q, want %q", got, msg)
	}
}

func TestFormatChangesSortsAndDedups(t *testing.T) {
	got := Format([]Change{
		{Ref: mustRef(t, "refs/heads/b"), Value: DeleteValue(), Replaces: []string{"e2", "e1", "e2"}},
		{Ref: mustRef(t, "refs/heads/a"), Value: mustValue(t, o1, "sha1"), Rewrite: true},
	})
	if want := "refs/heads/a updated to " + o1 + ", force\nrefs/heads/b deleted, replaces e1 e2\n"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestParseChangesToleratesSpacing(t *testing.T) {
	cs, err := Parse("refs/heads/main   updated   to   "+o1+", replaces  e1\n\n", "sha1")
	if err != nil || len(cs) != 1 || cs[0].Replaces[0] != "e1" {
		t.Fatalf("got %+v, %v", cs, err)
	}
}

func TestParseChangesRejectsMalformed(t *testing.T) {
	for _, msg := range []string{
		"refs/heads/main\n",
		"refs/heads/main " + o1 + " replaces\n",
		"refs/heads/main - replaces e1\n",
		"refs/heads/main updated\n",
		"refs/heads/main updated to\n",
		"refs/heads/main updated to " + o1 + " extra\n",
		"refs/heads/main updated to " + o1 + " (replaces e1)\n",
		"refs/heads/main updated to " + o1 + " (force)\n",
		"refs/heads/main points to refs/heads/main\n",
		"refs/heads/main updated to " + o1 + ", replaces\n",
		"refs/heads/main updated to " + o1 + ", bogus\n",
		"refs/heads/main updated to " + o1 + ", replaces e1, force\n",
		"refs/heads/main updated to " + o1 + ", force, force\n",
		"refs/heads/main updated to " + o1 + ", replaces e1, replaces e2\n",
		"refs/heads/main updated to " + o1 + ", replaces e1,\n",
		"refs/heads/main updated to " + o1 + ", replaces e,1\n",
		"refs/heads/main updated to -\n",
		"refs/heads/main updated to " + o1 + ", \n",
		"refs/heads/main deleted extra\n",
		"refs/heads/main updated to -\n",
		"refs/heads/main updated to refs/tags/v\n",
		"refs/heads/main points to " + o1 + "\n",
		"HEAD points to HEAD\n",
		"packed-refs updated to " + o1 + "\n",
		"refs/heads/main updated to deadbeef\n",
		"refs/heads/main updated to " + strings.ToUpper(strings.Repeat("a", 40)) + "\n",
		// One value per ref, so the order of an event's entries is total.
		"refs/heads/main updated to " + o1 + "\nrefs/heads/main updated to " + o2 + "\n",
		"refs/heads/main updated to " + o1 + "\nrefs/heads/main deleted\n",
	} {
		if _, err := Parse(msg, "sha1"); err == nil {
			t.Errorf("Parse(%q) succeeded", msg)
		}
	}
}

func TestValue(t *testing.T) {
	if !mustValue(t, o1, "sha1").IsObject() {
		t.Error("ParseValue(object) is not an object")
	}
	if ref, ok := mustValue(t, "refs/heads/main", "sha1").Ref(); !ok || ref.String() != "refs/heads/main" {
		t.Error("ParseValue(symref) is not a branch symref")
	}
	if !mustValue(t, "-", "sha1").IsDelete() {
		t.Error("ParseValue(\"-\") is not a delete")
	}
	for _, v := range []string{"--", "-h", "deadbeef", strings.Repeat("A", 40), "refs/tags/v", "HEAD"} {
		if _, err := ParseValue(v, "sha1"); err == nil {
			t.Errorf("ParseValue(%q) succeeded", v)
		}
	}
}

func TestParseRef(t *testing.T) {
	for _, ref := range []string{"HEAD", "refs/heads/main", "refs/heads/ü", "refs/tags/v1", "refs/heads/a-b.c", "refs/replace/abc"} {
		if _, err := ParseRef(ref); err != nil {
			t.Errorf("ParseRef(%q) = %v", ref, err)
		}
	}
	for _, ref := range []string{
		"", "main", "packed-refs", "-h", "refs/syncfolder", "refs/syncfolder/log",
		"refs/heads/../x", "refs/heads/a..b", "refs/heads/a b", "refs/heads/a\tb",
		"refs/heads/.hidden", "refs/heads/main.lock", "refs/heads/main.", "refs/heads//x",
		"refs/heads/a@{b", "refs/heads/a?b", "refs/heads/a[b",
		"refs/heads/a\u202eb", "refs/heads/a\u009bb", "refs/heads/a\u2028b", "refs/heads/a\u2029b",
		string([]byte{'r', 'e', 'f', 's', '/', 'h', 'e', 'a', 'd', 's', '/', 0xff}),
		"refs/SyncFolder/log",
	} {
		if _, err := ParseRef(ref); err == nil {
			t.Errorf("ParseRef(%q) succeeded", ref)
		}
	}
}

func TestParseReplaceRef(t *testing.T) {
	cs, err := Parse("refs/replace/"+o1+" updated to "+o2+"\n", "sha1")
	if err != nil || len(cs) != 1 || cs[0].Ref.String() != "refs/replace/"+o1 {
		t.Fatalf("replace event = %+v, %v", cs, err)
	}
}

func TestParseOID(t *testing.T) {
	a64 := strings.Repeat("a", 64)
	for _, tc := range []struct{ v, format string }{
		{o1, "sha1"}, {a64, "sha256"}, {o1, ""}, {a64, ""},
	} {
		if _, err := ParseOID(tc.v, tc.format); err != nil {
			t.Errorf("ParseOID(%q, %q) = %v", tc.v, tc.format, err)
		}
	}
	for _, tc := range []struct{ v, format string }{
		{"deadbeef", "sha1"}, {a64, "sha1"}, {o1, "sha256"}, {strings.Repeat("A", 40), "sha1"},
	} {
		if _, err := ParseOID(tc.v, tc.format); err == nil {
			t.Errorf("ParseOID(%q, %q) succeeded", tc.v, tc.format)
		}
	}
}
