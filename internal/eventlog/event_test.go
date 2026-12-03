package eventlog

import "testing"

func TestChangesRoundTrip(t *testing.T) {
	msg := "HEAD refs/heads/main replaces e5\n" +
		"refs/heads/dev c2 rewrite replaces e3\n" +
		"refs/heads/main c1 replaces e1 e2\n" +
		"refs/heads/old - replaces e4\n" +
		"refs/tags/v1 t1 replaces\n"
	cs, err := Parse(msg)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 5 || !cs[1].Rewrite || cs[2].Value != "c1" || len(cs[2].Replaces) != 2 || len(cs[4].Replaces) != 0 {
		t.Fatalf("parsed %+v", cs)
	}
	if got := Format(cs); got != msg {
		t.Fatalf("formatted %q, want %q", got, msg)
	}
}

func TestFormatChangesSortsAndDedups(t *testing.T) {
	got := Format([]Change{
		{Ref: "refs/heads/b", Value: "-", Replaces: []string{"e2", "e1", "e2"}},
		{Ref: "refs/heads/a", Value: "c1", Rewrite: true},
	})
	if want := "refs/heads/a c1 rewrite replaces\nrefs/heads/b - replaces e1 e2\n"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestParseChangesToleratesSpacing(t *testing.T) {
	cs, err := Parse("refs/heads/main   c1   replaces  e1\n\n")
	if err != nil || len(cs) != 1 || cs[0].Replaces[0] != "e1" {
		t.Fatalf("got %+v, %v", cs, err)
	}
}

func TestParseChangesRejectsMalformed(t *testing.T) {
	for _, msg := range []string{"refs/heads/main\n", "refs/heads/main c1\n", "refs/heads/main c1 e1\n", "refs/heads/main c1 rewrite\n"} {
		if _, err := Parse(msg); err == nil {
			t.Errorf("Parse(%q) succeeded", msg)
		}
	}
}

func TestIsObject(t *testing.T) {
	for v, want := range map[string]bool{"c1": true, "-": false, "refs/heads/main": false} {
		if IsObject(v) != want {
			t.Errorf("IsObject(%q) = %v", v, !want)
		}
	}
}
