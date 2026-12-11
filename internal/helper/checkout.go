package helper

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
)

// idPrefix namespaces the checkout ID hash.
const idPrefix = "git-remote-syncfolder checkout ID"

// machineIDPaths are the Linux machine ID files, most specific first.
var machineIDPaths = []string{"/etc/machine-id", "/var/lib/dbus/machine-id"}

// CheckoutID returns the effective checkout ID for seed: the first 32 hex
// characters of a hash over the seed, the machine and dir.
func CheckoutID(seed, dir string) string {
	return deriveID(seed, machinePart(), dir)
}

// deriveID hashes the seed, the machine part and the Git common dir.
func deriveID(seed, machine, dir string) string {
	sum := sha256.Sum256([]byte(idPrefix + "\x00" + seed + "\x00" + machine + "\x00" + dir))
	return hex.EncodeToString(sum[:])[:32]
}

// machinePart returns the machine ID, else the hostname, else "".
func machinePart() string {
	host, _ := os.Hostname()
	return machineName(machineID(), host)
}

// machineName prefers a machine ID over the hostname.
func machineName(id, host string) string {
	if id != "" {
		return id
	}
	return host
}

// machineID returns the machine's ID, or "" if it has none or cannot be read.
var machineID = sync.OnceValue(func() string {
	switch runtime.GOOS {
	case "linux":
		return linuxMachineID(machineIDPaths)
	case "darwin":
		return darwinMachineID()
	}
	return ""
})

// linuxMachineID returns the first machine ID file's content, or "" if no file
// holds an ID or one cannot be read.
func linuxMachineID(paths []string) string {
	for _, path := range paths {
		b, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return ""
		}
		id := strings.TrimSpace(string(b))
		if id == "" || id == "uninitialized" {
			return ""
		}
		return id
	}
	return ""
}

// darwinMachineID returns the platform UUID that ioreg reports, or "".
func darwinMachineID() string {
	out, err := exec.Command("/usr/sbin/ioreg", "-rd1", "-c", "IOPlatformExpertDevice").Output()
	if err != nil {
		return ""
	}
	return parseIOPlatformUUID(string(out))
}

// parseIOPlatformUUID returns the IOPlatformUUID in ioreg output, or "".
func parseIOPlatformUUID(out string) string {
	for line := range strings.Lines(out) {
		_, rest, ok := strings.Cut(strings.TrimSpace(line), `"IOPlatformUUID" = `)
		if !ok {
			continue
		}
		if uuid, ok := strings.CutPrefix(rest, `"`); ok {
			if uuid, _, ok = strings.Cut(uuid, `"`); ok {
				return uuid
			}
		}
		return ""
	}
	return ""
}
