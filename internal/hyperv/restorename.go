package hyperv

import (
	"regexp"
	"strings"
)

// checkpointSuffix is what Hyper-V appends to the name of a checkpoint's
// differencing disk: Win-VM1_8C2D6E3F-1A2B-4C5D-9E8F-0123456789AB.avhdx.
var checkpointSuffix = regexp.MustCompile(`(?i)_[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// diskFileName is the file name a restored disk gets: the name of the disk
// file it was backed up from (#97), always as .vhdx (the restore writes
// VHDX). A checkpoint's differencing disk gives the name of its base disk.
// Without a usable name the disk is named after its controller location
// (scsi0-0.vhdx), as before.
func diskFileName(key, original string) string {
	name := original
	if i := strings.LastIndexAny(name, `\/`); i >= 0 {
		name = name[i+1:]
	}
	if i := strings.LastIndexByte(name, '.'); i > 0 {
		switch strings.ToLower(name[i:]) {
		case ".vhdx", ".vhd", ".avhdx", ".avhd":
			name = name[:i]
		}
	}
	name = checkpointSuffix.ReplaceAllString(name, "")
	name = strings.TrimRight(strings.TrimSpace(name), ". ")
	if name == "" || strings.ContainsAny(name, `<>:"/\|?*`) || strings.IndexFunc(name, func(r rune) bool { return r < 0x20 }) >= 0 || reservedName(name) {
		return strings.ReplaceAll(key, ":", "-") + ".vhdx"
	}
	return name + ".vhdx"
}

// reservedName reports device names Windows does not allow as file names.
func reservedName(name string) bool {
	switch strings.ToUpper(name) {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	u := strings.ToUpper(name)
	return len(u) == 4 && (strings.HasPrefix(u, "COM") || strings.HasPrefix(u, "LPT")) && u[3] >= '1' && u[3] <= '9'
}
