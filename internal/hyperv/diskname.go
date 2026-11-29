package hyperv

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Limits of the names a restored disk keeps (#97): longer or deeper paths
// keep only the file name.
const (
	maxDiskFolders = 3   // folders between the VM's folder and the disk
	maxDiskName    = 100 // characters of one folder or file name
	maxDiskRel     = 160 // characters of the whole path below the VM's folder
)

// checkpointDiskSuffix ends the name Hyper-V gives the differencing disk of
// a checkpoint: Win-VM1_6C7B3F8A-1D2E-4F5A-8B9C-0123456789AB.avhdx.
var checkpointDiskSuffix = regexp.MustCompile(`_[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)

// restoredDiskPath returns where a restored disk goes below the restored
// VM's folder (#97): the file name and the folders the disk had below the
// original VM's folder, so that ...\VMs\Win-VM1\Virtual Hard Disks\Win-VM1.vhdx
// comes back as "Virtual Hard Disks", "Win-VM1.vhdx". The original VM's
// folder is vmPath, where Hyper-V kept the VM's configuration (backups of
// agents 0.64 and newer record it), else the nearest folder of the disk that
// is named like the VM. A disk outside it keeps only its file name.
//
// A restored disk is always a VHDX file: a .vhd disk comes back as .vhdx,
// and the differencing disk of a checkpoint (Win-VM1_<GUID>.avhdx) under the
// name of its parent (Win-VM1.vhdx).
//
// The path comes from the backup's metadata, which must not choose where a
// file goes: only plain names are kept (no "..", drive, stream, device name,
// wildcard or control character), folders only within the limits above.
// nil means the file name is not usable: the caller names the disk as
// before (after its controller location).
func restoredDiskPath(vmPath, vmName, diskPath string) []string {
	vol, names, abs := splitWinPath(diskPath)
	if len(names) == 0 {
		return nil
	}
	file, ok := restoredFileName(names[len(names)-1])
	if !ok {
		return nil
	}
	var rel []string
	if abs {
		rel = belowVMFolder(vmPath, vmName, vol, names[:len(names)-1])
	}
	n := utf8.RuneCountInString(file)
	for _, d := range rel {
		n += utf8.RuneCountInString(d) + 1
		if !safeWinName(d) {
			rel = nil
			break
		}
	}
	if len(rel) > maxDiskFolders || n > maxDiskRel {
		rel = nil
	}
	return append(append([]string(nil), rel...), file)
}

// belowVMFolder returns the folders of a disk (dirs, on volume vol) below
// the original VM's folder, or nil when it was not inside it.
func belowVMFolder(vmPath, vmName, vol string, dirs []string) []string {
	// The VM's own folder: not a whole volume, where every disk would be
	// "inside".
	if v, names, abs := splitWinPath(vmPath); abs && len(names) > 0 && strings.EqualFold(v, vol) && len(names) <= len(dirs) {
		under := true
		for i := range names {
			if !strings.EqualFold(names[i], dirs[i]) {
				under = false
				break
			}
		}
		if under {
			return dirs[len(names):]
		}
	}
	if vmName != "" {
		for i := len(dirs) - 1; i >= 0; i-- {
			if strings.EqualFold(dirs[i], vmName) {
				return dirs[i+1:]
			}
		}
	}
	return nil
}

// splitWinPath splits a Windows path into its volume (C: or \\server\share)
// and the names after it. abs is false for a path that is not a plain
// absolute one (relative, drive-relative, a device path, or with . or ..):
// only its last name is of use then.
func splitWinPath(p string) (vol string, names []string, abs bool) {
	p = strings.ReplaceAll(p, "/", `\`)
	switch {
	case strings.HasPrefix(p, `\\?\UNC\`):
		p = `\\` + p[len(`\\?\UNC\`):]
	case strings.HasPrefix(p, `\\?\`), strings.HasPrefix(p, `\??\`):
		p = p[4:]
	}
	rest := p
	switch {
	case strings.HasPrefix(p, `\\.\`):
		// A device, not a file path.
	case strings.HasPrefix(p, `\\`):
		parts := strings.SplitN(p[2:], `\`, 3)
		if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
			vol, abs = `\\`+parts[0]+`\`+parts[1], true
			rest = ""
			if len(parts) == 3 {
				rest = parts[2]
			}
		}
	case len(p) >= 3 && p[1] == ':' && p[2] == '\\' && ('A' <= p[0] && p[0] <= 'Z' || 'a' <= p[0] && p[0] <= 'z'):
		vol, rest, abs = strings.ToUpper(p[:2]), p[3:], true
	}
	for _, n := range strings.Split(rest, `\`) {
		switch n {
		case "":
		case ".", "..":
			abs = false
			names = append(names, n)
		default:
			names = append(names, n)
		}
	}
	return vol, names, abs
}

// restoredFileName is the name of the restored VHDX file for a disk file
// name, if that is a safe one.
func restoredFileName(name string) (string, bool) {
	var stem string
	for _, ext := range []string{".vhdx", ".vhd", ".avhdx", ".avhd"} {
		if len(name) > len(ext) && strings.EqualFold(name[len(name)-len(ext):], ext) {
			stem = name[:len(name)-len(ext)]
			if strings.HasPrefix(ext, ".a") {
				stem = checkpointDiskSuffix.ReplaceAllString(stem, "")
			}
			break
		}
	}
	if stem == "" {
		return "", false
	}
	file := stem + ".vhdx"
	return file, safeWinName(stem) && safeWinName(file)
}

// safeWinName reports whether s is a plain Windows file or folder name that
// means the same to the file system, the Virtual Disk API and PowerShell's
// path parameters: printable, none of the characters Windows forbids, no
// wildcard ([ ] ` too) or short-name (~) characters, no leading or trailing
// space or trailing dot, and no device name such as CON or COM1.
func safeWinName(s string) bool {
	if s == "" || !utf8.ValidString(s) || utf8.RuneCountInString(s) > maxDiskName {
		return false
	}
	if strings.HasPrefix(s, " ") || strings.HasSuffix(s, " ") || strings.HasSuffix(s, ".") {
		return false
	}
	for _, r := range s {
		if !unicode.IsPrint(r) || strings.ContainsRune(`<>:"/\|?*[]`+"`~", r) {
			return false
		}
	}
	dev, _, _ := strings.Cut(s, ".")
	dev = strings.ToUpper(strings.TrimRight(dev, " "))
	switch dev {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$", "CLOCK$":
		return false
	}
	if strings.HasPrefix(dev, "COM") || strings.HasPrefix(dev, "LPT") {
		switch dev[3:] {
		case "0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "¹", "²", "³":
			return false
		}
	}
	return true
}
