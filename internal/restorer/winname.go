package restorer

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"runtime"
	"strings"

	"github.com/max-zit/backupzit/internal/repo"
)

// checkWinNames: names are checked against what Windows allows (#180). A
// variable for tests, which check the rules on every system.
var checkWinNames = runtime.GOOS == "windows"

// winNameProblem says why Windows cannot hold the file name n (a name of a
// Linux or macOS backup; windowsSnapshot), or "" if it can. Separators and empty names are
// validName's.
func winNameProblem(n string) string {
	for _, c := range n {
		switch {
		case c < 32:
			return "holds a control character"
		case strings.ContainsRune(`:*?"<>|`, c):
			return fmt.Sprintf("holds %q", c)
		}
	}
	if strings.HasSuffix(n, ".") || strings.HasSuffix(n, " ") {
		return "ends in a dot or space"
	}
	// A device name stays one with any extension (nul.txt) and with
	// spaces before the extension.
	base, _, _ := strings.Cut(n, ".")
	switch base = strings.ToUpper(strings.TrimRight(base, " ")); base {
	case "CON", "PRN", "AUX", "NUL":
		return "reserved device name " + base
	}
	if len(base) == 4 || len(base) == 5 { // COM1, LPT9, COM¹ (2 bytes)
		if p := base[:3]; p == "COM" || p == "LPT" {
			switch base[3:] {
			case "1", "2", "3", "4", "5", "6", "7", "8", "9", "¹", "²", "³":
				return "reserved device name " + base
			}
		}
	}
	return ""
}

// safeName is the name a restore test writes an entry under whose own name
// the system cannot hold: unique per name, allowed everywhere.
func safeName(n string) string {
	h := sha256.Sum256([]byte(n))
	return "bz-renamed-" + hex.EncodeToString(h[:12])
}

// windowsSnapshot reports whether sn is a backup of a Windows computer: its
// source paths are Windows paths (C:\..., \\server\share) or it was read
// from a shadow copy.
func windowsSnapshot(sn *repo.Snapshot) bool {
	if sn == nil {
		return false
	}
	if len(sn.VSSVolumes) > 0 {
		return true
	}
	for _, p := range sn.Paths {
		if strings.HasPrefix(p, `\\`) {
			return true
		}
		if len(p) >= 2 && p[1] == ':' && (p[0] >= 'A' && p[0] <= 'Z' || p[0] >= 'a' && p[0] <= 'z') {
			return true
		}
	}
	return false
}
