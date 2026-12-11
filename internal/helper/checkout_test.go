package helper

import (
	"os"
	"path/filepath"
	"testing"

	"gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/folder"
)

func TestParseIOPlatformUUID(t *testing.T) {
	t.Parallel()
	const uuid = "1234ABCD-5678-90AB-CDEF-1234567890AB"
	out := "+-o Root  <class IORegistryEntry, id 0x100000100>\n" +
		"  {\n" +
		"    \"IOPlatformSerialNumber\" = \"SERIAL\"\n" +
		"    \"IOPlatformUUID\" = \"" + uuid + "\"\n" +
		"  }\n"
	if got := parseIOPlatformUUID(out); got != uuid {
		t.Fatalf("UUID = %q, want %q", got, uuid)
	}
	for _, bad := range []string{
		"",
		"{\n  \"IOPlatformSerialNumber\" = \"SERIAL\"\n}\n",
		"{\n  \"IOPlatformUUID\" = \"\"\n}\n",
		"{\n  \"IOPlatformUUID\" = unquoted\n}\n",
	} {
		if got := parseIOPlatformUUID(bad); got != "" {
			t.Errorf("parseIOPlatformUUID(%q) = %q, want empty", bad, got)
		}
	}
}

func TestLinuxMachineID(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	missing := filepath.Join(dir, "missing")
	full := write("full", "0123456789abcdef0123456789abcdef\n")
	empty := write("empty", "\n")
	uninitialized := write("uninitialized", "uninitialized\n")
	unreadable := filepath.Join(dir, "unreadable")
	if err := os.Mkdir(unreadable, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		paths []string
		want  string
	}{
		{"no file", []string{missing}, ""},
		{"content", []string{full}, "0123456789abcdef0123456789abcdef"},
		{"empty", []string{empty}, ""},
		{"uninitialized", []string{uninitialized}, ""},
		{"fallback", []string{missing, full}, "0123456789abcdef0123456789abcdef"},
		{"empty is final", []string{empty, full}, ""},
		{"read error", []string{unreadable}, ""},
		{"read error is not a fallback", []string{unreadable, full}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := linuxMachineID(tc.paths); got != tc.want {
				t.Fatalf("linuxMachineID(%v) = %q, want %q", tc.paths, got, tc.want)
			}
		})
	}
}

func TestMachineName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ id, host, want string }{
		{"machine", "host", "machine"},
		{"", "host", "host"},
		{"", "", ""},
		{"machine", "", "machine"},
	} {
		if got := machineName(tc.id, tc.host); got != tc.want {
			t.Errorf("machineName(%q, %q) = %q, want %q", tc.id, tc.host, got, tc.want)
		}
	}
}

func TestDeriveID(t *testing.T) {
	t.Parallel()
	seed, dir := "0123456789abcdef0123456789abcdef", "/home/a/repo/.git"
	id := deriveID(seed, "machine", dir)
	if !folder.ValidID(id) {
		t.Fatalf("ID %q is not 32 lowercase hex", id)
	}
	if got := deriveID(seed, "machine", dir); got != id {
		t.Fatalf("same inputs derived %q and %q", id, got)
	}
	for _, other := range []string{
		deriveID("fedcba9876543210fedcba9876543210", "machine", dir),
		deriveID(seed, "other", dir),
		deriveID(seed, "machine", "/home/b/repo/.git"),
	} {
		if other == id {
			t.Fatalf("different input derived the same ID %q", id)
		}
	}
}
