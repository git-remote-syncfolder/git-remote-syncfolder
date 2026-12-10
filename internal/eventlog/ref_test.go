package eventlog

import (
	"math/rand/v2"
	"os/exec"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// TestParseRefMatchesGit: ParseRef accepts exactly the names git
// check-ref-format accepts, except that it also requires printable UTF-8, the
// refs/ prefix and a name outside refs/syncfolder/; and it accepts HEAD.
func TestParseRefMatchesGit(t *testing.T) {
	t.Parallel()
	refs := []string{
		"refs/heads/main", "refs/heads/a.b", "refs/heads/a..b", "refs/heads/.a", "refs/heads/a.",
		"refs/heads/a.lock", "refs/heads/a.lock/b", "refs/heads/a@{b", "refs/heads/@", "refs/@",
		"refs/heads/a//b", "refs/heads/a/", "refs/heads/-a", "refs/heads/a b", "refs/heads/a\tb",
		"refs/heads/a\x7fb", "refs/heads/ü", "refs/heads/a b", "refs/heads/a​b",
		"refs/heads/HEAD", "refs/x", "refs", "refs/", "heads/main", "refs/heads/@{", "refs/heads/a@b",
		"refs/heads/{a}", "refs/heads/a%b", "refs/heads/a#b", "refs/heads/a'b", "refs/heads/a\"b",
		"refs/heads/a|b", "refs/heads/a<b>", "refs/heads/a!b", "refs/heads/a,b", "refs/heads/a;b",
		"refs/heads/.lock", "refs/heads/a..", "refs/heads/a/.b", "refs/syncfolder/x", "refs/SyncFolder/x",
		"HEAD", "refs/heads/\xff", "refs/heads/a\xc3",
	}
	rng := rand.New(rand.NewPCG(1, 2))
	parts := []string{"a", "b", ".", "/", "@", "{", "}", "-", "_", "lock", ".lock", "..", "é", " ", "~",
		"^", ":", "?", "*", "[", "]", "\\", "\x01", " ", "\U0001F600", "%", "+", "="}
	for range 300 {
		var b strings.Builder
		b.WriteString("refs/heads/")
		for range 1 + rng.IntN(5) {
			b.WriteString(parts[rng.IntN(len(parts))])
		}
		refs = append(refs, b.String())
	}
	for _, ref := range refs {
		gitOK := exec.Command("git", "check-ref-format", ref).Run() == nil
		_, err := ParseRef(ref)
		want := ref == "HEAD" ||
			gitOK && strings.HasPrefix(ref, "refs/") && !IsReservedRef(ref) && utf8.ValidString(ref) && printable(ref)
		if (err == nil) != want {
			t.Errorf("ParseRef(%q) = %v, git check-ref-format ok = %v", ref, err, gitOK)
		}
	}
}

// printable reports whether every rune of s is printable.
func printable(s string) bool {
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}
